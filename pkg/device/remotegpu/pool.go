/*
Copyright 2025 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package remotegpu

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

const (
	// LupineServerLabel marks a GPU node as serving its GPUs through lupine.
	// The NVIDIA device plugin applies it when the per-node ConfigMap sets
	// operatingmode to remote (peer to hami-core / mig). The label value is the
	// node's own port; an empty value means RemoteGPUConfig.DefaultPort.
	// Client pods' servers listen above it.
	LupineServerLabel = "hami.io/lupine-server"

	// nvidiaRegisterAnnos is where the stock HAMi NVIDIA device plugin already
	// publishes a node's GPUs. A lupine node runs that plugin unchanged, so the
	// pool needs no node-side component of its own.
	nvidiaRegisterAnnos = "hami.io/node-nvidia-register"

	// deviceIDSeparator joins the lupine node name to the physical GPU UUID.
	// It must stay out of the "," ":" ";" set that the pod annotation codec in
	// pkg/device uses as field and record separators. Node names are DNS-1123
	// subdomains, so they can never contain it either.
	deviceIDSeparator = "/"

	poolTTL = 15 * time.Second

	// heldTTL bounds how long a booking survives without the pod that caused
	// it showing up in the pod list. Two refresh cycles is enough for a bind
	// that worked; anything older means the bind did not.
	heldTTL = 2 * poolTTL

	// forceInterval rate limits the pod list a failing Fit may ask for. One
	// scheduling attempt calls Fit once per candidate node, and they all fail
	// for the same reason, so without this a single unschedulable pod would
	// list every pod in the cluster once per node.
	forceInterval = time.Second

	// poolFetchTimeout caps the API and server calls one refresh makes. The
	// client they go through carries no timeout by default, and both entry
	// points run under a scheduler lock: Fit under allocLock, GetNodeDevices
	// under the register lock. An apiserver that stops answering would
	// otherwise hold either for as long as it stays quiet.
	poolFetchTimeout = 10 * time.Second

	// RetryAnno is stamped on a pod that Fit turned away once the fleet
	// changes. kube-scheduler learns nothing about the fleet from an extender:
	// a lupine server that appears or returns is no event it requeues on, so
	// the pod would sit in the unschedulable queue until the next flush,
	// minutes away. Any update to the pod requeues it at once.
	RetryAnno = "hami.io/remote-gpu-retry"

	// waitingTTL drops a refused pod that never got a fleet change to retry
	// on, such as one deleted while it waited.
	waitingTTL = 10 * time.Minute
)

// Swappable for tests, mirroring how plugin/server.go injects getPendingPod.
var (
	listLupineNodes = apiListLupineNodes
	listPods        = apiListPods
	nudgePods       = apiNudgePods
)

// waiter is a pod Fit refused, remembered so it can be nudged on a fleet change.
type waiter struct {
	uid             types.UID
	namespace, name string
	at              time.Time
	// retry is set when a nudge failed, so the next refresh sends it again.
	retry bool
}

// apiNudgePods returns pods whose patch may succeed later, so they are kept
// for the next refresh. Missing pods and stale UID patches are terminal.
func apiNudgePods(pods []waiter, rev uint64) []waiter {
	c := client.GetClient()
	if c == nil {
		return pods
	}
	var failed []waiter
	for _, w := range pods {
		payload, _ := json.Marshal(map[string]any{
			"metadata": map[string]any{
				"uid":         w.uid,
				"annotations": map[string]string{RetryAnno: strconv.FormatUint(rev, 10)},
			},
		})
		ctx, cancel := context.WithTimeout(context.Background(), poolFetchTimeout)
		_, err := c.CoreV1().Pods(w.namespace).Patch(ctx, w.name, types.MergePatchType, payload, metav1.PatchOptions{})
		cancel()
		if err != nil && !apierrors.IsNotFound(err) && !invalidPodUID(err) {
			klog.V(4).InfoS("remotegpu: failed to requeue waiting pod", "pod", w.namespace+"/"+w.name, "error", err)
			failed = append(failed, w)
		}
	}
	return failed
}

// invalidPodUID identifies the API server's immutable UID validation error.
func invalidPodUID(err error) bool {
	if !apierrors.IsInvalid(err) {
		return false
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	for _, cause := range status.Status().Details.Causes {
		if cause.Field == "metadata.uid" && cause.Type == metav1.CauseTypeFieldValueInvalid {
			return true
		}
	}
	return false
}

func apiListLupineNodes(ctx context.Context) ([]corev1.Node, error) {
	c := client.GetClient()
	if c == nil {
		return nil, errNoClient
	}
	// ResourceVersion "0" serves the read from the apiserver's watch cache. A
	// pool refresh runs on the scheduling hot path, under a scheduler lock, and
	// a card that changed hands microseconds ago is already covered by held.
	list, err := c.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: LupineServerLabel, ResourceVersion: "0",
	})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func apiListPods(ctx context.Context) ([]corev1.Pod, error) {
	c := client.GetClient()
	if c == nil {
		return nil, errNoClient
	}
	// Full pod list, filtered client side, served from the watch cache.
	// Annotations are not selectable server side. With setPodLister it only
	// runs to confirm bookings that are due to expire.
	list, err := c.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{ResourceVersion: "0"})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// pool is the cluster-wide view of the lupine GPU fleet.
//
// It exists because the Devices interface is node scoped: GetNodeDevices is
// handed the *client* node, which owns none of these GPUs. Every client node
// therefore gets the same snapshot, and the scheduler's per-node usage
// accounting in getNodesUsage cannot see a reservation made on behalf of a pod
// that landed on a different client node. usage() closes that gap by reading
// the allocation back from pod annotations cluster wide.
type pool struct {
	mu          sync.Mutex
	defaultPort int

	fetchedAt    time.Time
	podsListed   bool                    // an actual successful Pod list established the reservation baseline
	podLister    listerscorev1.PodLister // the scheduler's Pod informer cache; nil lists from the API server
	podSynced    cache.InformerSynced
	forcedAt     time.Time
	refreshing   bool                  // a refresh is already fetching; do not start a second one
	refreshed    chan struct{}         // closed when the in-flight refresh installs its result
	fleetRev     uint64                // see revision
	endpoints    map[string]string     // lupine node name -> "host:port"
	serverLabels map[string]labels.Set // lupine node name -> labels from the same pool snapshot
	devices      []*device.DeviceInfo
	inUse        map[string]map[string]share   // device ID -> pod key -> what a live pod holds
	held         map[string]map[string]booking // device ID -> pod key -> booked since the last refresh
	busy         map[string][]string           // device ID -> client IDs the server reports on it
	scrapes      map[string]scrape             // lupine node name -> outcome of reading its /metrics
	waiting      map[types.UID]waiter          // pods Fit refused since fleetRev last changed
	// taken holds the endpoints a placed client pod or a Lupine server pod
	// holds, and heldEndpoints the ones booked since the last refresh, by pod
	// key. Together they keep two server pods off one port.
	taken         map[string]bool
	heldEndpoints map[string]heldEndpoint
	// binding holds the pod keys whose Bind is running. Their bookings do not
	// age out, since Bind can wait on node locks for longer than heldTTL.
	binding map[string]bool
	// placements holds, by pod key, the annotations Filter wrote for the
	// pod's server, so Bind starts the server from those and not from
	// whatever the pod carries by then.
	placements map[string]placement
	// leaving holds the keys of the pods a preemption trial counts as gone, by
	// the trial's own copy of the pod it places. See AssumeGone.
	leaving map[*corev1.Pod][]string
	// promised holds the shares a Fit for a pod, by its key, counts as taken
	// though nobody holds them yet, by card. See HoldFrom.
	promised map[string]map[string][]share
}

// heldEndpoint is an endpoint booked for a pod's server.
type heldEndpoint struct {
	endpoint string
	at       time.Time
}

// share is what one pod holds of one card: how many of its containers use it,
// how much memory they were given, in MiB, and whether one of them took the
// card whole. Partial grants that add up to the card's memory are not a whole
// grant. A negative mem stands for the whole card, for a booking made without
// knowing the card's size.
type share struct {
	users int
	mem   int64
	whole bool
	// host is the pod's hostname, which is how a Lupine server that does not
	// report LUPINE_WORKLOAD_ID names the pod's client.
	host string
}

func (s share) add(o share) share {
	sum := share{users: s.users + o.users, mem: s.mem + o.mem, whole: s.whole || o.whole, host: cmp.Or(s.host, o.host)}
	if s.mem < 0 || o.mem < 0 {
		sum.mem = -1
	}
	return sum
}

// maxShare is the larger of two shares in every respect, for a pod whose
// containers hold a card at different times.
func maxShare(a, b share) share {
	m := share{users: max(a.users, b.users), mem: max(a.mem, b.mem), whole: a.whole || b.whole, host: cmp.Or(a.host, b.host)}
	if a.mem < 0 || b.mem < 0 {
		m.mem = -1
	}
	return m
}

// grantShare is what one allocated container adds to a pod's share of a card.
// A whole card is granted with its cores, a memory share with none, and that
// is how the annotation tells the two apart.
func grantShare(d device.ContainerDevice) share {
	return share{users: 1, mem: d.Usedmem, whole: d.Usedmem < 0 || d.Usedcores > 0}
}

// scrape is what the last attempt to read one server's /metrics found.
type scrape struct {
	up          bool
	lastSuccess time.Time
}

func newPool(defaultPort int) *pool {
	return &pool{
		defaultPort:   defaultPort,
		endpoints:     map[string]string{},
		serverLabels:  map[string]labels.Set{},
		inUse:         map[string]map[string]share{},
		held:          map[string]map[string]booking{},
		busy:          map[string][]string{},
		scrapes:       map[string]scrape{},
		waiting:       map[types.UID]waiter{},
		taken:         map[string]bool{},
		heldEndpoints: map[string]heldEndpoint{},
		binding:       map[string]bool{},
		placements:    map[string]placement{},
		leaving:       map[*corev1.Pod][]string{},
		promised:      map[string]map[string][]share{},
	}
}

// setPodLister makes refresh read pods from the scheduler's Pod informer
// instead of listing them from the API server.
func (p *pool) setPodLister(lister listerscorev1.PodLister, synced cache.InformerSynced) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.podLister, p.podSynced = lister, synced
}

// wait remembers a pod Fit refused, so a fleet change can requeue it.
// A pod refused on an older fleet than rev missed that change's nudge, so it is
// nudged now.
func (p *pool) wait(pod *corev1.Pod, rev uint64) {
	if pod == nil || pod.UID == "" {
		return
	}
	w := waiter{uid: pod.UID, namespace: pod.Namespace, name: pod.Name, at: time.Now()}
	p.mu.Lock()
	defer p.mu.Unlock()
	if rev != p.fleetRev {
		go func(rev uint64) {
			if failed := nudgePods([]waiter{w}, rev); len(failed) > 0 {
				p.requeue(failed)
			}
		}(p.fleetRev)
		return
	}
	p.waiting[pod.UID] = w
}

// pruneWaiting forgets pods refused longer ago than waitingTTL. Callers hold p.mu.
func (p *pool) pruneWaiting() {
	for uid, w := range p.waiting {
		if time.Since(w.at) >= waitingTTL {
			delete(p.waiting, uid)
		}
	}
}

// takeWaiting hands over the pods worth nudging and forgets them: every pod after
// a fleet change, else those an earlier nudge failed for. Callers hold p.mu.
func (p *pool) takeWaiting(fleetChanged bool) []waiter {
	p.pruneWaiting()
	out := make([]waiter, 0, len(p.waiting))
	for uid, w := range p.waiting {
		if fleetChanged || w.retry {
			out = append(out, w)
			delete(p.waiting, uid)
		}
	}
	return out
}

// requeue puts back pods a nudge could not reach, for the next refresh.
func (p *pool) requeue(pods []waiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, w := range pods {
		w.retry = true
		p.waiting[w.uid] = w
	}
}

// booking records what a pod was given of a card, so a scheduling attempt that
// falls through can hand it straight back instead of waiting out heldTTL.
type booking struct {
	at    time.Time
	share share
}

// deviceID names a GPU by the lupine node serving it, so that Fit can group
// candidates by server and PatchAnnotations can resolve the endpoint.
func deviceID(nodeName, uuid string) string {
	return nodeName + deviceIDSeparator + uuid
}

// ServerOf returns the lupine node name encoded in a device ID.
func ServerOf(id string) string { return serverOf(id) }

// serverOf returns the lupine node name encoded in a device ID.
func serverOf(id string) string {
	name, _, found := strings.Cut(id, deviceIDSeparator)
	if !found {
		return ""
	}
	return name
}

// refresh rebuilds the pool from the API server and the lupine fleet.
//
// The fetch itself (the node list, the pod list, and one call per lupine
// server) runs with the lock released: it is the slow, network-bound part,
// and holding the lock across it would stall every other pool operation
// (hold, reserved, endpoint, snapshot) for as long as the slowest or least
// reachable server takes to time out. Only the decision to fetch (the TTL and
// in-flight checks) and the swap of the new state in run under the lock.
func (p *pool) refresh(ctx context.Context) {
	p.mu.Lock()
	p.pruneWaiting()
	if !p.fetchedAt.IsZero() && time.Since(p.fetchedAt) < poolTTL {
		p.mu.Unlock()
		return
	}
	if p.refreshing {
		// Another goroutine is already fetching; its result will be at least
		// as fresh as anything a second concurrent fetch could produce.
		inFlight, coldStart := p.refreshed, p.fetchedAt.IsZero()
		p.mu.Unlock()
		if coldStart && inFlight != nil {
			// The pool has never held anything, so returning now would report
			// an empty fleet rather than one not read yet, and every caller
			// would see "no devices" instead of waiting a moment.
			select {
			case <-inFlight:
			case <-ctx.Done():
			}
		}
		return
	}
	p.refreshing = true
	done := make(chan struct{})
	p.refreshed = done
	previousInUse, previousTaken := p.inUse, p.taken
	previousBusy := p.busy
	previousDevices, previousEndpoints, podsListed := p.devices, p.endpoints, p.podsListed
	previousScrapes := p.scrapes
	podLister, podSynced := p.podLister, p.podSynced
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.refreshing = false
		p.refreshed = nil
		p.mu.Unlock()
		close(done)
	}()

	ctx, cancel := context.WithTimeout(ctx, poolFetchTimeout)
	defer cancel()

	nodes, err := listLupineNodes(ctx)
	if err != nil {
		// Keep the last good snapshot: a transient API error must not empty the
		// pool and make every remote-gpu pod unschedulable.
		//
		// Stamp the attempt all the same. register calls GetNodeDevices once
		// per node, and without this a failing or hanging apiserver would cost
		// one full poolFetchTimeout per node, all of it under the register
		// lock, instead of one attempt per poolTTL.
		p.mu.Lock()
		p.fetchedAt = time.Now()
		p.mu.Unlock()
		klog.ErrorS(err, "remotegpu: failed to list lupine server nodes, keeping previous pool")
		return
	}

	endpoints := make(map[string]string, len(nodes))
	serverLabels := make(map[string]labels.Set, len(nodes))
	listedServers := make(map[string]struct{}, len(nodes))
	var devices []*device.DeviceInfo
	for i := range nodes {
		n := &nodes[i]
		listedServers[n.Name] = struct{}{}
		if !isReadyLupineNode(n) {
			klog.V(4).InfoS("remotegpu: skipping unavailable lupine server", "node", n.Name)
			continue
		}
		endpoint, ok := p.endpointOf(n)
		if !ok {
			continue
		}
		gpus, err := decodeNodeGPUs(n)
		if err != nil {
			klog.V(4).InfoS("remotegpu: skipping lupine node with undecodable GPU registration",
				"node", n.Name, "error", err)
			continue
		}
		endpoints[n.Name] = endpoint
		serverLabels[n.Name] = copyLabels(n.Labels)
		devices = append(devices, gpus...)
	}

	// Keep reconstructing reservations while server Nodes still exist, even if
	// none is currently eligible for new allocations. A NotReady server must
	// not make the allocations of its running Pods appear released.
	var inUse map[string]map[string]share
	var taken map[string]bool
	// claims maps each listed pod to the endpoint it holds.
	var claims map[string]string
	// listed says the pod list actually ran. A booking is only expired against
	// a list that happened; expiring it against one that failed would hand a
	// bound pod's card to a second pod.
	listed := true
	if len(nodes) == 0 && podLister == nil {
		inUse, taken = map[string]map[string]share{}, map[string]bool{}
	} else {
		inUse, taken, claims, listed = reservations(ctx, podLister, podSynced, previousInUse, previousTaken)
	}
	if !listed {
		// Only unchanged servers covered by a successful Pod list can keep
		// serving. inUse retains that list's owners and held covers allocations
		// made by this scheduler since then; failed lists never expire holds.
		// This relies on the same single allocating scheduler as hold(): another
		// writer's unlisted bindings cannot be inferred from idle metrics.
		previous := map[string][]*device.DeviceInfo{}
		current := map[string][]*device.DeviceInfo{}
		uncertain := map[string]bool{}
		for _, d := range previousDevices {
			previous[serverOf(d.ID)] = append(previous[serverOf(d.ID)], d)
		}
		for _, d := range devices {
			current[serverOf(d.ID)] = append(current[serverOf(d.ID)], d)
		}
		// A previously busy server may have an unlisted bound owner even if
		// its metrics now say idle. Require a Pod list before reopening it.
		for id := range previousBusy {
			uncertain[serverOf(id)] = true
		}
		for id := range previousInUse {
			uncertain[serverOf(id)] = true
		}
		for server, cards := range current {
			uncertain[server] = uncertain[server] || !podsListed ||
				previousEndpoints[server] != endpoints[server] || !sameFleet(previous[server], cards)
		}
		for _, d := range devices {
			if uncertain[serverOf(d.ID)] {
				d.Health = false
			}
		}
	}
	// Ask every server concurrently: one unreachable server pays its own
	// metricsTimeout instead of adding it to everyone else's.
	busy, scrapes := askServers(ctx, endpoints, previousBusy, previousScrapes, listedServers)

	// A cache that once synced can stop receiving events, so what it does not
	// show is not proof that a booking is unused.
	var unplaced map[string]bool
	if listed && podLister != nil {
		unplaced = p.confirmExpired(ctx, inUse, claims)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	changed := !sameFleet(p.devices, devices)
	var foreign []string
	for id := range p.busy {
		if p.usageLocked(id, "").foreign {
			foreign = append(foreign, id)
		}
	}
	p.endpoints = endpoints
	p.serverLabels = serverLabels
	p.devices = devices
	p.inUse = inUse
	p.taken = taken
	// An empty Node list establishes no baseline for the servers added later.
	if listed && len(nodes) > 0 {
		p.podsListed = true
	}
	p.busy = busy
	p.scrapes = scrapes
	p.fetchedAt = time.Now()
	// A hold is only needed until the pod list catches up with it. Drop the
	// ones it has, and the ones so old that the pod they were taken for is
	// never going to appear, so a failed bind cannot leak a card forever.
	//
	// Only against a list that ran, though: a pod list that failed has seen
	// nothing, so ageing a booking out on its word would free the card of a
	// pod that did bind and let a second pod onto it.
	if listed {
		for id, pods := range p.held {
			for pod, b := range pods {
				expired := time.Since(b.at) > heldTTL && !p.binding[pod] && (podLister == nil || unplaced[pod])
				if _, seen := p.inUse[id][pod]; seen || expired {
					delete(pods, pod)
				}
			}
			if len(pods) == 0 {
				delete(p.held, id)
			}
		}
		// Like a card, an endpoint stays booked until its own pod is listed
		// holding it. Its server is created before the pod binds and can be
		// listed first, then fail or be removed before the pod is listed.
		for pod, h := range p.heldEndpoints {
			expired := time.Since(h.at) > heldTTL && !p.binding[pod] && (podLister == nil || unplaced[pod])
			if claims[pod] == h.endpoint || expired {
				delete(p.heldEndpoints, pod)
			}
		}
	}
	// A foreign client is no pod, so nothing else tells the refused pods that it
	// is gone. A failed scrape keeps the last report and frees nothing.
	freed := slices.ContainsFunc(foreign, func(id string) bool { return !p.usageLocked(id, "").foreign })
	if changed || freed {
		p.fleetRev++
	}
	if waiting := p.takeWaiting(changed || freed); len(waiting) > 0 {
		go func(rev uint64) {
			if failed := nudgePods(waiting, rev); len(failed) > 0 {
				p.requeue(failed)
			}
		}(p.fleetRev)
	}
	klog.V(4).InfoS("remotegpu: pool refreshed",
		"servers", len(endpoints), "devices", len(devices),
		"reserved", len(p.inUse), "busyOnServer", len(p.busy))
}

func copyLabels(in map[string]string) labels.Set {
	out := make(labels.Set, len(in))
	maps.Copy(out, in)
	return out
}

func (p *pool) endpointOf(n *corev1.Node) (string, bool) {
	host := ""
	for _, addr := range n.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP && addr.Address != "" {
			host = addr.Address
			break
		}
	}
	if host == "" {
		klog.V(4).InfoS("remotegpu: lupine node has no InternalIP", "node", n.Name)
		return "", false
	}
	port := p.defaultPort
	if raw := n.Labels[LupineServerLabel]; raw != "" {
		parsed, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			klog.ErrorS(err, "remotegpu: unreadable lupine port label, falling back to default",
				"node", n.Name, "value", raw, "default", p.defaultPort)
		case parsed <= 0 || parsed > 65535:
			// No error to report here: the label parsed, it just names no port.
			klog.InfoS("remotegpu: lupine port label out of range, falling back to default",
				"node", n.Name, "value", raw, "default", p.defaultPort)
		default:
			port = parsed
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), true
}

// isReadyLupineNode reports whether Kubernetes considers a Lupine server
// available for new allocations. A missing Ready condition is treated the
// same as Unknown: it does not establish that the server can accept work.
func isReadyLupineNode(n *corev1.Node) bool {
	for _, condition := range n.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func decodeNodeGPUs(n *corev1.Node) ([]*device.DeviceInfo, error) {
	raw, ok := n.Annotations[nvidiaRegisterAnnos]
	if !ok {
		return nil, errNoRegistration
	}
	gpus, err := device.UnMarshalNodeDevices(raw)
	if err != nil {
		return nil, err
	}
	out := make([]*device.DeviceInfo, 0, len(gpus))
	for _, gpu := range gpus {
		// The plugin publishes one registration annotation whatever mode it
		// runs in. A node part way through switching, or running a plugin
		// still in a local mode, lists cards it has not handed to lupine;
		// taking those into the pool would offer the same card here and to
		// the node's own kubelet.
		if gpu == nil || gpu.Mode != nvidia.RemoteMode {
			continue
		}
		dup := *gpu
		dup.ID = deviceID(n.Name, gpu.ID)
		dup.DeviceVendor = RemoteGPUCommonWord
		dup.Type = RemoteGPUCommonWord
		// kube-scheduler checks a pod's client node only, so a cordon on the
		// server is applied here. Its running clients keep their cards.
		if n.Spec.Unschedulable {
			dup.Health = false
		}
		// Count is the plugin's deviceSplitCount: how many containers may
		// share the card when each asks for part of its memory.
		if dup.Count < 1 {
			dup.Count = 1
		}
		out = append(out, &dup)
	}
	if len(out) == 0 {
		return nil, errNoRegistration
	}
	return out, nil
}

// reservations reads back every allocation the scheduler has already written
// into a pod annotation, so a device booked for a pod on one client node is not
// handed out again to a pod landing on another. It also collects the endpoints
// that client pods and their Lupine servers hold, and by pod key the endpoint
// each listed pod holds. previous and previousTaken are returned unchanged on a
// list error, so a transient API error does not free every reservation, and the
// last return says whether the list ran at all.
func reservations(ctx context.Context, lister listerscorev1.PodLister, synced cache.InformerSynced, previous map[string]map[string]share, previousTaken map[string]bool) (map[string]map[string]share, map[string]bool, map[string]string, bool) {
	held := map[string]map[string]share{}
	taken := map[string]bool{}
	claims := map[string]string{}
	count := func(pod *corev1.Pod) {
		if finished(pod) {
			return
		}
		// Only pods that landed somewhere. Filter writes the allocation
		// annotation before Bind runs and nothing clears it when Bind fails,
		// so counting an unplaced pod would have it reserve its own cards
		// against its next attempt and never become schedulable again. The gap
		// between the annotation and the binding is what held covers.
		if pod.Spec.NodeName == "" {
			return
		}
		// A server pod carries its endpoint too, and holds the port for as
		// long as it runs, even after its client is gone.
		if ep := pod.Annotations[LupineServerAnno]; ep != "" {
			taken[ep] = true
			claims[podKey(pod)] = ep
		}
		for id, g := range podShares(pod) {
			if held[id] == nil {
				held[id] = map[string]share{}
			}
			g.host = podHostname(pod)
			held[id][podKey(pod)] = g
		}
	}

	if lister == nil {
		pods, err := listPods(ctx)
		if err != nil {
			klog.ErrorS(err, "remotegpu: failed to list pods, keeping previous reservations")
			return previous, previousTaken, nil, false
		}
		for i := range pods {
			count(&pods[i])
		}
		return held, taken, claims, true
	}
	// An unsynced cache is a failed list, never an empty cluster.
	if !synced() {
		klog.InfoS("remotegpu: pod informer has not synced, keeping previous reservations")
		return previous, previousTaken, nil, false
	}
	pods, err := lister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "remotegpu: failed to list pods from the informer, keeping previous reservations")
		return previous, previousTaken, nil, false
	}
	for _, pod := range pods {
		count(pod)
	}
	return held, taken, claims, true
}

func finished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// confirmExpired takes the pods whose bookings are due to expire because the
// informer cache does not show them placed, and checks them against a Pod list
// from the API server, the same read the pool expires against without an
// informer. It returns those holding nothing: gone, finished, or not on a node.
// A placed pod keeps its booking for another heldTTL, so a stalled watch costs
// at most one list per heldTTL for it. A failed list returns none.
func (p *pool) confirmExpired(ctx context.Context, inUse map[string]map[string]share, claims map[string]string) map[string]bool {
	due := map[string]bool{}
	p.mu.Lock()
	for id, pods := range p.held {
		for pod, b := range pods {
			if _, seen := inUse[id][pod]; !seen && !p.binding[pod] && time.Since(b.at) > heldTTL {
				due[pod] = true
			}
		}
	}
	for pod, h := range p.heldEndpoints {
		if claims[pod] != h.endpoint && !p.binding[pod] && time.Since(h.at) > heldTTL {
			due[pod] = true
		}
	}
	p.mu.Unlock()
	if len(due) == 0 {
		return nil
	}

	pods, err := listPods(ctx)
	if err != nil {
		klog.ErrorS(err, "remotegpu: failed to list pods, keeping expired bookings")
		return nil
	}
	var placed []string
	for i := range pods {
		if key := podKey(&pods[i]); due[key] && pods[i].Spec.NodeName != "" && !finished(&pods[i]) {
			placed = append(placed, key)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, key := range placed {
		delete(due, key)
		for _, held := range p.held {
			if b, ok := held[key]; ok {
				b.at = now
				held[key] = b
			}
		}
		if h, ok := p.heldEndpoints[key]; ok {
			h.at = now
			p.heldEndpoints[key] = h
		}
	}
	return due
}

// podShares reads what a pod holds of each card from its allocation annotation.
func podShares(pod *corev1.Pod) map[string]share {
	raw := pod.Annotations[AllocatedAnnos]
	if raw == "" {
		return nil
	}
	containers := strings.Split(raw, device.OnePodMultiContainerSplitSymbol)
	allocation := make(device.PodSingleDevice, len(containers))
	for i, ctr := range containers {
		devs, err := device.DecodeContainerDevices(ctr)
		if err != nil {
			klog.V(4).InfoS("remotegpu: skipping undecodable allocation annotation",
				"pod", klog.KObj(pod), "error", err)
			continue
		}
		allocation[i] = devs
	}
	return allocationShares(pod, allocation)
}

func containerShares(devs device.ContainerDevices) map[string]share {
	shares := map[string]share{}
	for _, d := range devs {
		shares[d.UUID] = shares[d.UUID].add(grantShare(d))
	}
	return shares
}

// Both pending and bound pods hold each card at its peak. An ordinary init
// container runs beside earlier sidecars but not the app. Kubelet may run it
// again when it recreates the sandbox, so its share stays reserved.
func allocationShares(pod *corev1.Pod, allocation device.PodSingleDevice) map[string]share {
	running, sidecars, initPeak := map[string]share{}, map[string]share{}, map[string]share{}
	for i, devs := range allocation {
		for id, g := range containerShares(devs) {
			switch {
			case ordinaryInit(pod, i):
				initPeak[id] = maxShare(initPeak[id], sidecars[id].add(g))
			case pod != nil && i < len(pod.Spec.InitContainers):
				sidecars[id] = sidecars[id].add(g)
				running[id] = running[id].add(g)
			default:
				running[id] = running[id].add(g)
			}
		}
	}
	for id, peak := range initPeak {
		running[id] = maxShare(running[id], peak)
	}
	return running
}

// podKey names the pod a share belongs to. The UID is what identifies a pod;
// the name only stands in for pods that carry none, as built in tests.
func podKey(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	if pod.UID != "" {
		return string(pod.UID)
	}
	if pod.Name == "" {
		return ""
	}
	return pod.Namespace + "/" + pod.Name
}

// podHostname is the hostname the pod's containers see, as kubelet sets it:
// hostnameOverride, else spec.hostname or the pod name, cut to 63 characters.
// A host-network pod sees the node's hostname instead, which no pod is matched
// by. Without an override, setHostnameAsFQDN and a subdomain make it the pod's
// FQDN, whose cluster domain the scheduler does not know, so only the prefix
// up to it is returned, ending in a dot.
func podHostname(pod *corev1.Pod) string {
	if pod == nil || pod.Spec.HostNetwork {
		return ""
	}
	host := cmp.Or(pod.Spec.Hostname, pod.Name)
	if pod.Spec.HostnameOverride != nil {
		host = *pod.Spec.HostnameOverride
	}
	if len(host) > 63 {
		host = strings.TrimRight(host[:63], "-.")
	}
	if fqdn := pod.Spec.SetHostnameAsFQDN; pod.Spec.HostnameOverride == nil && fqdn != nil && *fqdn && pod.Spec.Subdomain != "" {
		host += "." + pod.Spec.Subdomain + "." + pod.Namespace + ".svc."
	}
	return host
}

// snapshot returns the pool as DeviceInfo for GetNodeDevices.
func (p *pool) snapshot(ctx context.Context) []*device.DeviceInfo {
	p.refresh(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*device.DeviceInfo, 0, len(p.devices))
	for _, d := range p.devices {
		dup := d.DeepCopy()
		out = append(out, &dup)
	}
	return out
}

// sameFleet reports whether two snapshots describe the same cards.
//
// Cards are compared on their whole scheduling contract rather than a chosen
// few fields. A card that only flipped to unhealthy is still a change, and
// missing it would leave CheckHealth reporting nothing to do while the
// scheduler went on allocating from the healthy copy it had cached.
func sameFleet(a, b []*device.DeviceInfo) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, d := range a {
		counts[device.MarshalNodeDevices([]*device.DeviceInfo{d})]++
	}
	for _, d := range b {
		key := device.MarshalNodeDevices([]*device.DeviceInfo{d})
		counts[key]--
		if counts[key] < 0 {
			return false
		}
	}
	return true
}

// revision changes whenever a refresh installs a different fleet or finds a card
// that a foreign client no longer blocks, which is how a caller tells "nothing
// moved" from "not looked at yet".
func (p *pool) revision() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fleetRev
}

// deviceHealth snapshots the current cards and their health, so callers with
// older usage can check both server identity and allocation eligibility.
func (p *pool) deviceHealth() map[string]bool {
	cards, _ := p.allocationSnapshot()
	health := make(map[string]bool, len(cards))
	for id, c := range cards {
		health[id] = c.Health
	}
	return health
}

// refreshNow re-reads the fleet without waiting for poolTTL to lapse, so a
// caller about to reject a pod over a booking can be sure the booking is real.
// It is rate limited to one read per forceInterval; a caller that hits the
// limit is already looking at data that fresh.
func (p *pool) refreshNow(ctx context.Context) {
	p.mu.Lock()
	if !p.forcedAt.IsZero() && time.Since(p.forcedAt) < forceInterval {
		p.mu.Unlock()
		return
	}
	if p.refreshing {
		// A refresh is already fetching, so this call makes no read of its
		// own. Stamping the force anyway would spend the allowance on nothing
		// and block the next caller from a read that would have been real.
		p.mu.Unlock()
		return
	}
	p.forcedAt = time.Now()
	p.fetchedAt = time.Time{}
	p.mu.Unlock()
	p.refresh(ctx)
}

// hold books whole cards for a pod. See book.
func (p *pool) hold(pod types.UID, ids ...string) {
	devs := make(device.ContainerDevices, 0, len(ids))
	for _, id := range ids {
		devs = append(devs, device.ContainerDevice{UUID: id, Usedmem: -1})
	}
	p.book(string(pod), "", devs)
}

func (p *pool) book(pod, host string, devs device.ContainerDevices) {
	p.bookShares(pod, host, containerShares(devs))
}

// bookShares records the pod's peak share of each card.
// reservations() only learns about an allocation once the
// pod carrying it turns up in a pod list, which is at most once per poolTTL;
// until then this is the only record that the card is spoken for. A booking
// replaces the pod's previous one, since every attempt allocates afresh.
// host is the pod's hostname, see share.
func (p *pool) bookShares(pod, host string, shares map[string]share) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropBookingLocked(pod)
	now := time.Now()
	for id, g := range shares {
		if p.held[id] == nil {
			p.held[id] = map[string]booking{}
		}
		g.host = host
		p.held[id][pod] = booking{at: now, share: g}
	}
}

// pin reports whether the pod still has a booking, which it keeps from Filter
// until the pod list shows it bound or heldTTL runs out, and if so keeps it
// from ageing out until unpin.
func (p *pool) pin(pod string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pods := range p.held {
		if _, ok := pods[pod]; ok {
			p.binding[pod] = true
			return true
		}
	}
	return false
}

// unpin ends what pin started. A pod that bound gets a fresh heldTTL on its
// booking, so it lasts until a pod list shows the pod on its node.
func (p *pool) unpin(pod string, bound bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.binding, pod)
	if !bound {
		return
	}
	now := time.Now()
	for _, pods := range p.held {
		if b, ok := pods[pod]; ok {
			b.at = now
			pods[pod] = b
		}
	}
	if h, ok := p.heldEndpoints[pod]; ok {
		h.at = now
		p.heldEndpoints[pod] = h
	}
}

// release gives back every card booked for a pod. The scheduler calls this
// when an attempt it had already allocated for falls through, which is sooner
// than heldTTL would notice.
func (p *pool) release(pod types.UID) {
	if pod == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropBookingLocked(string(pod))
}

func (p *pool) dropBookingLocked(pod string) {
	if pod == "" {
		return
	}
	delete(p.heldEndpoints, pod)
	delete(p.placements, pod)
	for id, pods := range p.held {
		delete(pods, pod)
		if len(pods) == 0 {
			delete(p.held, id)
		}
	}
}

// reserved reports whether anything holds a device: a live pod anywhere in the
// cluster, a booking this scheduler made since the last refresh, or a client
// the server reports that no allocation accounts for.
func (p *pool) reserved(id string) bool {
	u := p.usage(id, "")
	return u.users > 0 || u.foreign
}

// cardUsage is what other pods hold of a card, as far as the pool knows.
type cardUsage struct {
	users int
	// mem is in MiB; a whole-card booking counts as the card's full memory.
	mem int64
	// whole is set when another pod took the card whole.
	whole bool
	// foreign is set when the server reports a client on the card that no
	// allocation accounts for. Nothing else may be put on such a card.
	foreign bool
}

// usage adds up what every pod except exclude holds of a device.
func (p *pool) usage(id, exclude string) cardUsage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usageLocked(id, exclude)
}

func (p *pool) usageLocked(id string, exclude ...string) cardUsage {
	holders := map[string]share{}
	for pod, b := range p.held[id] {
		holders[pod] = b.share
	}
	// The annotation is what the pod was actually given; it wins over the
	// booking made for the same pod.
	maps.Copy(holders, p.inUse[id])
	var u cardUsage
	for pod, s := range holders {
		if pod != "" && slices.Contains(exclude, pod) {
			continue
		}
		p.addShareLocked(&u, id, s)
	}
	for _, client := range p.busy[id] {
		if !accountedFor(client, holders) {
			u.foreign = true
			break
		}
	}
	return u
}

func (p *pool) addShareLocked(u *cardUsage, id string, s share) {
	u.users += s.users
	u.whole = u.whole || s.whole
	if s.mem < 0 {
		u.mem += p.cardMemLocked(id)
	} else {
		u.mem += s.mem
	}
}

// accountedFor reports whether a client the server reports on a card is one of
// the pods holding it. A Lupine server that supports LUPINE_WORKLOAD_ID reports
// what admission sets it to, "<pod UID>/<container>". Released servers report
// "<address>:<hostname>:<pid namespace>:<pid>" instead, and the hostname is the
// pod's. A client whose hostname is no holder's is foreign, however many
// holders the card has: it could be anything run by hand.
func accountedFor(client string, holders map[string]share) bool {
	if uid, _, workload := strings.Cut(client, "/"); workload && !strings.Contains(uid, ":") {
		_, ok := holders[uid]
		return ok
	}
	// The address may be IPv6, so count the fields from the end.
	fields := strings.Split(client, ":")
	if len(fields) < 4 {
		return false
	}
	host := fields[len(fields)-3]
	for _, s := range holders {
		if s.host == "" {
			continue
		}
		if s.host == host || (strings.HasSuffix(s.host, ".") && strings.HasPrefix(host, s.host)) {
			return true
		}
	}
	return false
}

// cardMemLocked is a card's memory in MiB, or a value no request fits next to
// when the card is not in the fleet. Callers hold p.mu.
func (p *pool) cardMemLocked(id string) int64 {
	for _, d := range p.devices {
		if d.ID == id {
			return d.Devmem
		}
	}
	return 1 << 40
}

// snapshotFor is allocationSnapshot as a Fit for pod sees it: what the pod itself
// and the victims of its preemption trial hold is free, and what is promised to
// other pods is taken.
func (p *pool) snapshotFor(pod *corev1.Pod) (map[string]device.DeviceInfo, map[string]cardUsage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cards, usage := p.allocationSnapshotLocked(append([]string{podKey(pod)}, p.leaving[pod]...)...)
	for id, shares := range p.promised[podKey(pod)] {
		if u, ok := usage[id]; ok {
			for _, s := range shares {
				p.addShareLocked(&u, id, s)
			}
			usage[id] = u
		}
	}
	return cards, usage
}

// allocationSnapshot reads the current cards and what pods other than exclude
// hold of each under one lock. A refresh can clear a busy report while marking
// its cards unhealthy; mixing reads from either side of it would offer a card
// whose ownership is still unknown.
func (p *pool) allocationSnapshot(exclude ...string) (map[string]device.DeviceInfo, map[string]cardUsage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.allocationSnapshotLocked(exclude...)
}

func (p *pool) allocationSnapshotLocked(exclude ...string) (map[string]device.DeviceInfo, map[string]cardUsage) {
	cards := make(map[string]device.DeviceInfo, len(p.devices))
	usage := make(map[string]cardUsage, len(p.devices))
	for _, d := range p.devices {
		cards[d.ID] = *d
		usage[d.ID] = p.usageLocked(d.ID, exclude...)
	}
	return cards, usage
}

// askServers collects the cards each lupine server reports a client on. A
// server that cannot be reached keeps whatever it last reported rather than
// dropping to nothing, the same way an API error keeps the previous snapshot:
// a monitoring endpoint going quiet is not evidence that the cards behind it
// were freed, and forgetting them would hand a card an outside client is
// holding to a pod as well.
//
// Every server is asked concurrently: fetchBusyDevices carries its own
// metricsTimeout, and asking sequentially would make one unreachable server
// add its timeout to every other server's, one at a time.
//
// It also reports, per server asked, whether the read worked and when it last
// did, carrying the time of the last success over from previousScrapes.
func askServers(ctx context.Context, endpoints map[string]string, previous map[string][]string, previousScrapes map[string]scrape, listedServers map[string]struct{}) (map[string][]string, map[string]scrape) {
	busy := map[string][]string{}
	scrapes := make(map[string]scrape, len(endpoints))
	// A server can temporarily disappear from endpoints because it is NotReady.
	// Its old usage is still safer than assuming its direct clients went away.
	// Drop only records for Nodes no longer returned by Kubernetes at all.
	for id, clients := range previous {
		if _, stillListed := listedServers[serverOf(id)]; stillListed {
			busy[id] = clients
		}
	}
	// Such a server is not asked, but the time of its last good read must
	// outlive the gap, or a failed read after it returns would lose it.
	for node, s := range previousScrapes {
		if _, stillListed := listedServers[node]; stillListed {
			scrapes[node] = scrape{lastSuccess: s.lastSuccess}
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for node, endpoint := range endpoints {
		wg.Add(1)
		go func(node, endpoint string) {
			defer wg.Done()
			clients, err := fetchBusyDevices(ctx, endpoint)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				klog.V(4).InfoS("remotegpu: no usage from lupine server, keeping what it last reported",
					"node", node, "endpoint", endpoint, "error", err)
				scrapes[node] = scrape{lastSuccess: previousScrapes[node].lastSuccess}
				return
			}
			scrapes[node] = scrape{up: true, lastSuccess: time.Now()}
			// A successful response is authoritative, including an empty one.
			for id := range busy {
				if serverOf(id) == node {
					delete(busy, id)
				}
			}
			for uuid, ids := range clients {
				busy[deviceID(node, uuid)] = ids
			}
		}(node, endpoint)
	}
	wg.Wait()
	return busy, scrapes
}

// endpoint returns a server node's own "host:port", the one its label names.
func (p *pool) endpoint(nodeName string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ep, ok := p.endpoints[nodeName]
	return ep, ok
}

// assignEndpoint books the endpoint of a pod's own Lupine server on a server
// node: the lowest port above the node's own that no other server holds. The
// node's own port stays free for a server run outside the chart, which session
// relays forward to. A pod has one booking, so this replaces its last one.
func (p *pool) assignEndpoint(server, pod string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.heldEndpoints, pod)
	base, ok := p.endpoints[server]
	if !ok {
		return "", false
	}
	host, raw, err := net.SplitHostPort(base)
	if err != nil {
		return "", false
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		return "", false
	}
	held := make(map[string]bool, len(p.heldEndpoints))
	for _, h := range p.heldEndpoints {
		held[h.endpoint] = true
	}
	for port++; port <= 65535; port++ {
		ep := net.JoinHostPort(host, strconv.Itoa(port))
		if !p.taken[ep] && !held[ep] {
			p.heldEndpoints[pod] = heldEndpoint{endpoint: ep, at: time.Now()}
			return ep, true
		}
	}
	return "", false
}

// matchingServers returns only servers whose labels satisfy selector. Labels
// are captured with the same Node snapshot as the endpoints and devices, so a
// server that disappeared from the usable pool cannot match by stale metadata.
func (p *pool) matchingServers(selector labels.Selector, servers []string) []string {
	if selector == nil {
		return servers
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	matched := make([]string, 0, len(servers))
	for _, server := range servers {
		if selector.Matches(p.serverLabels[server]) {
			matched = append(matched, server)
		}
	}
	return matched
}

// isLupineNode reports whether the node serves the pool rather than consuming
// it. Such a node hosts lupine, not remote-gpu client pods.
func isLupineNode(n *corev1.Node) bool {
	_, ok := n.Labels[LupineServerLabel]
	return ok
}

// placement is what Filter wrote for a pod's server: its allocation, endpoint
// and card list.
type placement struct {
	allocation, endpoint, cards string
	at                          time.Time
}

// place records what Filter wrote for pod, and forgets placements whose Bind
// never came.
func (p *pool) place(pod string, pl placement) {
	if pod == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, old := range p.placements {
		if time.Since(old.at) > heldTTL && !p.binding[k] {
			delete(p.placements, k)
		}
	}
	pl.at = time.Now()
	p.placements[pod] = pl
}

// matchesPlacement reports an error unless pod carries the annotations Filter
// wrote for its server. A pod that skipped admission can rewrite them between
// Filter and Bind, so the scheduler's own record decides what a server gets.
func (p *pool) matchesPlacement(pod *corev1.Pod) error {
	p.mu.Lock()
	pl, ok := p.placements[podKey(pod)]
	p.mu.Unlock()
	if !ok {
		return errors.New("no RemoteGPU placement was recorded for the pod")
	}
	for _, a := range []struct{ anno, want string }{
		{AllocatedAnnos, pl.allocation},
		{LupineServerAnno, pl.endpoint},
		{ServerDevicesAnno, pl.cards},
	} {
		if pod.Annotations[a.anno] != a.want {
			return fmt.Errorf("%s no longer holds what the scheduler wrote", a.anno)
		}
	}
	return nil
}
