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

// Package remotegpu schedules pods onto GPUs that live on a different node,
// served over the network by a lupine server. A client pod runs on a node with
// no GPU of its own and reaches its cards through LUPINE_SERVER, which names a
// Lupine server pod the scheduler starts for it on the GPU node. That server
// sees only the pod's cards, and holds the pod to the memory it asked for.
//
// Unlike every other backend here, the devices this one reports do not belong
// to the node they are reported for. See pool for what that costs.
package remotegpu

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

const (
	RemoteGPUDevice     = "RemoteGPU"
	RemoteGPUCommonWord = "RemoteGPU"

	HandshakeAnnos = "hami.io/node-handshake-remote-gpu"
	InRequestAnnos = "hami.io/remote-gpu-devices-to-allocate"
	AllocatedAnnos = "hami.io/remote-gpu-devices-allocated"

	// RemoteGPUPodLabel marks a client Pod the remote GPU monitor should watch.
	RemoteGPUPodLabel = "hami.io/remote-gpu"

	// LupineServerAnno is the endpoint of the pod's own Lupine server. It
	// carries the scheduler's placement decision to the client container
	// through the downward API: there is no device plugin on a GPU-less client
	// node to inject it at Allocate time. The server pod carries it too.
	LupineServerAnno = "hami.io/lupine-endpoint"

	// ServerDevicesAnno lists the UUIDs of the cards the pod's server is
	// given, in the order the server numbers them.
	ServerDevicesAnno = "hami.io/lupine-server-devices"

	// VisibleDevicesAnnoPrefix, followed by a container name, lists the
	// indices of the cards the scheduler gave that container on its pod's
	// Lupine server. It reaches the client as CUDA_VISIBLE_DEVICES, so
	// containers of one pod do not see each other's cards in CUDA. The
	// container name is the key's name part, as in the AppArmor annotation,
	// because admission may reorder containers. Indices rather than UUIDs,
	// because the Lupine build the chart pins ignores GPU UUIDs there (fixed
	// upstream in lupinemachines/lupine#1135).
	VisibleDevicesAnnoPrefix = "remote-gpu-visible-devices.hami.io/"

	// LupineServerSelectorAnno optionally limits a RemoteGPU pod to Lupine
	// servers with one exact Node-label match, for example
	// "gpu-pool=inference". It selects the remote server, not the client node.
	LupineServerSelectorAnno = "hami.io/remote-server"

	lupineServerEnv     = "LUPINE_SERVER"
	visibleDevicesEnv   = "CUDA_VISIBLE_DEVICES"
	lupineWorkloadIDEnv = "LUPINE_WORKLOAD_ID"
	remotePodUIDEnv     = "HAMI_REMOTE_POD_UID"

	// DefaultLupinePort is a server node's own port when its
	// LupineServerLabel value does not name one.
	DefaultLupinePort = 14833
)

var (
	RemoteGPUResourceCount           string
	RemoteGPUResourceMemory          string
	RemoteGPUClientImage             string
	RemoteGPULibImage                string
	RemoteGPUSessionImage            string
	RemoteGPUSessionImagePullSecrets []string

	errNoClient               = errors.New("kubernetes client is not initialized")
	errNoRegistration         = errors.New("node has no decodable GPU registration")
	errNoPool                 = errors.New("no lupine server available in the cluster")
	errNoMatchingLupineServer = errors.New("no Lupine server matches " + LupineServerSelectorAnno)
)

type RemoteGPUDevices struct {
	pool   *pool
	server ServerConfig

	// seenRev is the pool revision each node last took a copy of, so a fleet
	// that has not moved is not re-registered for every node on every tick.
	seenMu  sync.Mutex
	seenRev map[string]uint64
}

func InitRemoteGPUDevice(config RemoteGPUConfig) *RemoteGPUDevices {
	RemoteGPUResourceCount = config.ResourceCountName
	RemoteGPUResourceMemory = config.ResourceMemoryName
	RemoteGPULibImage = config.LibImage
	RemoteGPUClientImage = config.ClientImage
	RemoteGPUSessionImage = config.SessionImage
	RemoteGPUSessionImagePullSecrets = append([]string(nil), config.SessionImagePullSecrets...)
	port := config.DefaultPort
	if port <= 0 || port > 65535 {
		port = DefaultLupinePort
	}
	if _, ok := device.InRequestDevices[RemoteGPUDevice]; !ok {
		device.InRequestDevices[RemoteGPUDevice] = InRequestAnnos
		device.SupportDevices[RemoteGPUDevice] = AllocatedAnnos
		util.HandshakeAnnos[RemoteGPUDevice] = HandshakeAnnos
	}
	return &RemoteGPUDevices{pool: newPool(port), server: config.Server, seenRev: map[string]uint64{}}
}

func (dev *RemoteGPUDevices) CommonWord() string {
	return RemoteGPUCommonWord
}

func (dev *RemoteGPUDevices) GetResourceNames() device.ResourceNames {
	return device.ResourceNames{
		ResourceCountName:  RemoteGPUResourceCount,
		ResourceMemoryName: RemoteGPUResourceMemory,
		ResourceCoreName:   "",
	}
}

// CheckHealth always reports healthy.
//
// The shared device.CheckHealth judges a node by the device resource in its
// Allocatable. A client node runs no device plugin and so advertises none, and
// the lupine fleet's own liveness is already covered by the pool refresh, so
// using the shared check here would evict the whole pool.
//
// It reports an update only once the fleet has moved since the node last took
// a copy. A lupine server node forgets its copy, so it registers again when it
// turns back into a client.
//
// Every client node is handed the same cluster-wide pool, so answering "yes"
// unconditionally made register deep copy every card for every node in the
// cluster on every tick, under both the register lock and the node manager's.
func (dev *RemoteGPUDevices) CheckHealth(_ string, n *corev1.Node) (bool, bool) {
	if n == nil {
		return true, true
	}
	rev := dev.pool.revision()
	dev.seenMu.Lock()
	defer dev.seenMu.Unlock()
	if isLupineNode(n) {
		delete(dev.seenRev, n.Name)
		return true, false
	}
	if last, seen := dev.seenRev[n.Name]; seen && last == rev {
		return true, false
	}
	dev.seenRev[n.Name] = rev
	return true, true
}

// NodeCleanUp forgets a node that has gone, so its entry does not outlive it.
func (dev *RemoteGPUDevices) NodeCleanUp(nodeName string) error {
	dev.seenMu.Lock()
	defer dev.seenMu.Unlock()
	delete(dev.seenRev, nodeName)
	return nil
}

// GetNodeDevices reports the cluster-wide lupine pool for every node that can
// host a client pod. n is the *client* node and owns none of these GPUs.
func (dev *RemoteGPUDevices) GetNodeDevices(n corev1.Node) ([]*device.DeviceInfo, error) {
	// Unconfigured resource name means the feature is off; do not poll the API.
	if RemoteGPUResourceCount == "" {
		return nil, errNoPool
	}
	// Serving the pool, and a fleet with no server left, both mean "no devices
	// here right now" rather than a failed lookup. Scheduler.register only
	// prunes a stale cache entry when this succeeds with zero devices, and
	// skips the pruning entirely on error, so reporting an error would leave
	// the node advertising GPUs it can no longer reach: a client node that has
	// just been relabelled as a lupine server, or every client node once the
	// last server goes away.
	if isLupineNode(&n) {
		return nil, nil
	}
	return dev.pool.snapshot(context.Background()), nil
}

// MutateAdmission wires LUPINE_SERVER and CUDA_VISIBLE_DEVICES to the
// annotations the scheduler writes in PatchAnnotations. A literal value in the
// pod spec is replaced: neither the endpoint nor the cards are known until
// placement.
func (dev *RemoteGPUDevices) MutateAdmission(ctr *corev1.Container, pod *corev1.Pod) (bool, error) {
	if _, found := resourceQuantity(ctr, RemoteGPUResourceCount); !found {
		return false, nil
	}
	// The API server checks these quantities only after mutating admission,
	// and accepts a whole number past int64 that the scheduler cannot read.
	count, _, err := requestedCards(ctr)
	if err != nil {
		return false, err
	}
	// An explicit zero still identifies the resource to the webhook, but
	// this container has no server and must keep its own CUDA environment.
	if count == 0 {
		return true, nil
	}
	if err := armClientLibraries(ctr, pod); err != nil {
		return false, err
	}
	for _, wire := range [][2]string{{lupineServerEnv, LupineServerAnno}, {visibleDevicesEnv, VisibleDevicesAnnoPrefix + ctr.Name}} {
		env, anno := wire[0], wire[1]
		setEnv(ctr, corev1.EnvVar{
			Name: env,
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					APIVersion: "v1",
					FieldPath:  fmt.Sprintf("metadata.annotations['%s']", anno),
				},
			},
		})
	}
	// Kubelet expands the UID before launching the container. Admission cannot
	// know the UID of a new Pod; container names are stable across restarts.
	// A value the user already set to something else would make Lupine report
	// an identity the monitor cannot match, so admission refuses it.
	if err := rejectForeignWorkloadIdentity(ctr); err != nil {
		return false, err
	}
	if pod != nil {
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}
		pod.Labels[RemoteGPUPodLabel] = "true"
	}
	filtered := ctr.Env[:0]
	for _, env := range ctr.Env {
		if env.Name != remotePodUIDEnv && env.Name != lupineWorkloadIDEnv {
			filtered = append(filtered, env)
		}
	}
	ctr.Env = append(filtered, corev1.EnvVar{
		Name: remotePodUIDEnv,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"},
		},
	}, corev1.EnvVar{Name: lupineWorkloadIDEnv, Value: "$(" + remotePodUIDEnv + ")/" + ctr.Name})
	// Last, because it appends to pod.Spec.InitContainers and ctr may point
	// into that slice: the webhook hands out &pod.Spec.InitContainers[i] for an
	// init container that asks for a card. Appending can move the backing
	// array, and every write above would then land in the abandoned one.
	if clientInjectionEnabled(pod) {
		addClientDelivery(pod)
	}
	return true, nil
}

func (dev *RemoteGPUDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	// Admission rejects an invalid request. A pod admitted without the webhook
	// is rejected here instead of being placed without a card.
	count, memreq, err := requestedCards(ctr)
	if err != nil {
		klog.ErrorS(err, "invalid remotegpu request")
		return device.ContainerDeviceRequest{}, err
	}
	if count == 0 {
		// No device requested (or an explicit zero) is device-less, not
		// invalid. See the nvidia backend.
		return device.ContainerDeviceRequest{}, nil
	}
	return device.ContainerDeviceRequest{
		Nums: count,
		Type: RemoteGPUCommonWord,
		// Memreq shares a card when HAMi-core can enforce it, and only filters
		// cards otherwise. Cores are never divided.
		Memreq:   memreq,
		Coresreq: 100,
	}, nil
}

// WaitForFleet remembers a pod the scheduler could not place, so that the
// pool requeues it once the fleet changes or a foreign client leaves. Fit is
// not enough for this: with no lupine server registered, no node offers a card
// and Fit never runs.
// rev is the FleetRevision the placement attempt ran against; a pod refused on
// an older fleet is requeued at once instead of waiting for the next change.
func (dev *RemoteGPUDevices) WaitForFleet(pod *corev1.Pod, rev uint64) {
	dev.pool.wait(pod, rev)
}

// FleetRevision changes whenever the lupine fleet does.
func (dev *RemoteGPUDevices) FleetRevision() uint64 {
	return dev.pool.revision()
}

// SetPodLister makes the pool read reservations from the scheduler's Pod
// informer instead of listing every pod from the API server.
func (dev *RemoteGPUDevices) SetPodLister(lister listerscorev1.PodLister, synced cache.InformerSynced) {
	dev.pool.setPodLister(lister, synced)
}

func (dev *RemoteGPUDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd device.PodDevices) map[string]string {
	devList, ok := pd[RemoteGPUCommonWord]
	if !ok || len(devList) == 0 {
		return *annoinput
	}
	deviceStr := device.EncodePodSingleDevice(devList)
	(*annoinput)[InRequestAnnos] = deviceStr
	(*annoinput)[AllocatedAnnos] = deviceStr

	// Book the cards straight away. The pool rebuilds its reservation set from
	// pod annotations at most once per poolTTL, so without this two pods
	// scheduled inside the same window both see this card as free.
	dev.pool.bookShares(podKey(pod), podHostname(pod), allocationShares(pod, devList))

	index := map[string]int{}
	for _, ctrDevs := range devList {
		for _, d := range ctrDevs {
			index[d.UUID] = d.Idx
		}
	}

	// The pod's server sees only the pod's cards, and numbers them in PCI bus
	// order, which is the order of the device plugin's NVML indices.
	cards := slices.SortedFunc(maps.Keys(index), func(a, b string) int {
		return cmp.Or(index[a]-index[b], strings.Compare(a, b))
	})
	ordinal := make(map[string]int, len(cards))
	physical := make([]string, len(cards))
	for i, id := range cards {
		ordinal[id] = i
		_, physical[i], _ = strings.Cut(id, deviceIDSeparator)
	}
	for i, ctrDevs := range devList {
		visible := make([]string, 0, len(ctrDevs))
		for _, d := range ctrDevs {
			visible = append(visible, strconv.Itoa(ordinal[d.UUID]))
		}
		// Each container sees only its own cards. Allocations are indexed
		// by container, init containers first, the same way they were fitted.
		if name := containerName(pod, i); name != "" && len(ctrDevs) > 0 {
			(*annoinput)[VisibleDevicesAnnoPrefix+name] = strings.Join(visible, ",")
		}
	}

	// Fit refuses to span two servers, so any card names the node the pod's
	// server is started on.
	if len(cards) > 0 {
		if ep, ok := dev.pool.assignEndpoint(serverOf(cards[0]), podKey(pod)); ok {
			(*annoinput)[LupineServerAnno] = ep
			(*annoinput)[ServerDevicesAnno] = strings.Join(physical, ",")
			dev.pool.place(podKey(pod), placement{allocation: deviceStr, endpoint: ep, cards: (*annoinput)[ServerDevicesAnno]})
			return *annoinput
		}
	}
	klog.ErrorS(nil, "remotegpu: allocated devices resolve to no free lupine endpoint", "devices", deviceStr)
	return *annoinput
}

// containerName names the container at position i of a pod's allocation,
// counting init containers first.
func containerName(pod *corev1.Pod, i int) string {
	if pod == nil || i < 0 {
		return ""
	}
	if i < len(pod.Spec.InitContainers) {
		return pod.Spec.InitContainers[i].Name
	}
	if i -= len(pod.Spec.InitContainers); i < len(pod.Spec.Containers) {
		return pod.Spec.Containers[i].Name
	}
	return ""
}

// LockNode is deliberately a no-op. The shared node lock exists so a node's
// device plugin can serialise Allocate against the scheduler; a GPU-less
// client node has no such plugin, so a lock taken here would never be
// released.
func (dev *RemoteGPUDevices) LockNode(_ *corev1.Node, _ *corev1.Pod) error {
	return nil
}

// ReleaseNodeLock has no lock to release.
func (dev *RemoteGPUDevices) ReleaseNodeLock(_ *corev1.Node, _ *corev1.Pod) error {
	return nil
}

// ReleaseReservation gives back a Pod's GPU and endpoint booking after a
// terminal scheduling failure.
func (dev *RemoteGPUDevices) ReleaseReservation(pod *corev1.Pod) {
	dev.pool.release(podUID(pod))
}

// ReleaseUnpinnedReservation is ReleaseReservation for a failure seen by the
// informer. It can be late, so it must not take the booking a Bind works with.
func (dev *RemoteGPUDevices) ReleaseUnpinnedReservation(pod *corev1.Pod) {
	dev.pool.mu.Lock()
	defer dev.pool.mu.Unlock()
	if key := podKey(pod); !dev.pool.binding[key] {
		dev.pool.dropBookingLocked(key)
	}
}

// UnpinReservation lets a booking pinned by ValidateReservedServer age out
// again, from now if the pod bound.
func (dev *RemoteGPUDevices) UnpinReservation(pod *corev1.Pod, bound bool) {
	dev.pool.unpin(podKey(pod), bound)
}

// AssumeGone makes Fit count the cards of the pods in gone as free while it
// places pod, until the returned function is called. Preempt leaves its victims
// out of the node usage, but Fit reads who holds a card from the pool. pod is
// matched by pointer, so callers pass a private copy.
func (dev *RemoteGPUDevices) AssumeGone(pod *corev1.Pod, gone map[types.UID]struct{}) func() {
	keys := make([]string, 0, len(gone))
	for uid := range gone {
		keys = append(keys, string(uid))
	}
	dev.pool.mu.Lock()
	defer dev.pool.mu.Unlock()
	dev.pool.leaving[pod] = keys
	return func() {
		dev.pool.mu.Lock()
		defer dev.pool.mu.Unlock()
		delete(dev.pool.leaving, pod)
	}
}

// HoldFrom makes Fit for pod count the cards planned for nominated as taken,
// until the returned function is called. The node usage has them only on the
// node each is nominated to, while every client node offers the same cards.
func (dev *RemoteGPUDevices) HoldFrom(pod *corev1.Pod, nominated []*device.PodInfo) func() {
	shares := map[string][]share{}
	for _, holder := range nominated {
		for id, s := range allocationShares(holder.Pod, holder.RawDevices[RemoteGPUCommonWord]) {
			shares[id] = append(shares[id], s)
		}
	}
	if len(shares) == 0 {
		return func() {}
	}
	key := podKey(pod)
	dev.pool.mu.Lock()
	defer dev.pool.mu.Unlock()
	dev.pool.promised[key] = shares
	return func() {
		dev.pool.mu.Lock()
		defer dev.pool.mu.Unlock()
		delete(dev.pool.promised, key)
	}
}

// podUID is the identity a booking is filed under.
func podUID(pod *corev1.Pod) types.UID {
	if pod == nil {
		return ""
	}
	return pod.UID
}

func (dev *RemoteGPUDevices) ScoreNode(_ *corev1.Node, _ device.PodSingleDevice, _ []*device.DeviceUsage, _ string) float32 {
	return 0
}

func (dev *RemoteGPUDevices) AddResourceUsage(_ *corev1.Pod, n *device.DeviceUsage, ctr *device.ContainerDevice) error {
	n.Used++
	n.Usedmem += ctr.Usedmem
	n.Usedcores += ctr.Usedcores
	return nil
}

// Fit hands out cards from one lupine server.
//
// Several pods can use one server: each sees only its own cards, through
// CUDA_VISIBLE_DEVICES. A request that names its memory shares a card with
// other such requests when HAMi-core can hold each to its limit; one that does
// not takes whole cards. A pod never spans two servers, because each client
// container is pointed at exactly one, which is why a request for more cards
// than any single server has free goes unfilled even when the fleet holds
// enough.
func (dev *RemoteGPUDevices) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, pod *corev1.Pod, _ *device.NodeInfo, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	selector, err := lupineServerSelector(pod)
	if err != nil {
		return false, map[string]device.ContainerDevices{}, err.Error()
	}
	byServer := map[string][]*device.DeviceUsage{}
	servers := make([]string, 0, len(devices))
	for _, d := range devices {
		server := serverOf(d.ID)
		if server == "" {
			klog.V(5).InfoS("remotegpu: skipping device with no server prefix", "device", d.ID)
			continue
		}
		if _, seen := byServer[server]; !seen {
			servers = append(servers, server)
		}
		byServer[server] = append(byServer[server], d)
	}
	// Map iteration order is random; sort so equal-fitting servers are picked
	// deterministically across Filter calls.
	sort.Strings(servers)
	if selector != nil && len(servers) == 0 {
		return false, map[string]device.ContainerDevices{}, errNoPool.Error()
	}
	servers = dev.pool.matchingServers(selector, servers)
	if selector != nil && len(servers) == 0 {
		return false, map[string]device.ContainerDevices{}, errNoMatchingLupineServer.Error()
	}

	// A previous container fixes this pod to one server. HAMi currently
	// injects one LUPINE_SERVER endpoint into each client container, so a
	// later container must use cards served by that same endpoint.
	prior, own := committedAllocation(allocated, pod)
	requirements := []phasedRequest{{request: request}}
	if prior != "" {
		if len(dev.pool.matchingServers(selector, []string{prior})) == 0 {
			return false, map[string]device.ContainerDevices{}, errNoMatchingLupineServer.Error()
		}
		servers = []string{prior}
	} else if podRequests, err := dev.podRequests(pod); err != nil {
		return false, map[string]device.ContainerDevices{}, err.Error()
	} else if len(podRequests) > 0 {
		// The first container chooses the endpoint for the whole pod. Qualify
		// candidates against each container's request independently so a later
		// init, sidecar, or app container cannot invalidate that choice.
		requirements = podRequests
	}

	fit, tmpDevs, reason, contended := dev.tryFit(byServer, servers, request, requirements, pod, own, allocated)
	if !fit && contended {
		// Only other pods stood in the way, and what they hold comes from a
		// snapshot up to poolTTL old: a card freed moments ago still reads as
		// taken. Refusing here is expensive, because kube-scheduler parks the
		// pod until its next periodic flush of the unschedulable queue,
		// minutes away. Pay for a fresh read instead of guessing wrong.
		dev.pool.refreshNow(context.Background())
		// Only the servers the refresh left intact are retried. If none are,
		// the first refusal stands rather than becoming a refusal with nothing
		// to say: the pod cannot be placed either way, and kube-scheduler
		// still needs a reason for it.
		cards, _ := dev.pool.allocationSnapshot()
		if intact := dev.pool.matchingServers(selector, dev.serversStillWhole(byServer, servers, cards)); len(intact) > 0 {
			fit, tmpDevs, reason, _ = dev.tryFit(byServer, intact, request, requirements, pod, own, allocated)
		}
	}
	if fit {
		return true, tmpDevs, ""
	}
	return false, tmpDevs, common.GenReason(reason, len(devices))
}

// ValidateReservedServer verifies that a reserved RemoteGPU allocation is
// still booked and still belongs to a server selected by the Pod, and pins the
// booking until UnpinReservation. Bind calls this after Filter has recorded the
// allocation, before Kubernetes commits the Pod to its node.
func (dev *RemoteGPUDevices) ValidateReservedServer(pod *corev1.Pod, allocated device.PodDevices) error {
	selector, err := lupineServerSelector(pod)
	if err != nil {
		return err
	}
	server, _ := committedAllocation(&allocated, pod)
	if server == "" {
		if PodRequestsRemoteGPU(pod) {
			return fmt.Errorf("no Lupine server is reserved for RemoteGPU pod")
		}
		return nil
	}
	if selector != nil {
		if err := dev.reservedServerMatches(selector, server); err != nil {
			return err
		}
	}
	// The booking is what keeps the pod's cards from other pods until it is
	// bound. One that ran out before Bind, after heldTTL, may have let another
	// pod onto them, so the pod is fitted again instead.
	if !dev.pool.pin(podKey(pod)) {
		return fmt.Errorf("the RemoteGPU booking for this pod has expired before Bind")
	}
	return nil
}

// reservedServerMatches checks the reserved server against the pod's selector.
func (dev *RemoteGPUDevices) reservedServerMatches(selector labels.Selector, server string) error {
	// After a scheduler restart the pool may not yet have been populated by
	// registration. Load it before deciding that a reserved server mismatches.
	dev.pool.mu.Lock()
	cold := dev.pool.fetchedAt.IsZero() && len(dev.pool.serverLabels) == 0
	dev.pool.mu.Unlock()
	if cold {
		dev.pool.refresh(context.Background())
	}
	if len(dev.pool.matchingServers(selector, []string{server})) == 0 {
		return fmt.Errorf("reserved Lupine server %q no longer matches %s", server, LupineServerSelectorAnno)
	}
	return nil
}

// lupineServerSelector parses the optional pod-level server selector. The
// feature deliberately accepts one equality requirement only: RemoteGPU
// server pools are named groups, not a general placement policy language.
func lupineServerSelector(pod *corev1.Pod) (labels.Selector, error) {
	if pod == nil || pod.Annotations == nil {
		return nil, nil
	}
	raw, found := pod.Annotations[LupineServerSelectorAnno]
	if !found {
		return nil, nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("invalid %s: must not be empty", LupineServerSelectorAnno)
	}
	selector, err := labels.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", LupineServerSelectorAnno, err)
	}
	requirements, selectable := selector.Requirements()
	if !selectable || len(requirements) != 1 || (requirements[0].Operator() != selection.Equals && requirements[0].Operator() != selection.DoubleEquals) {
		return nil, fmt.Errorf("invalid %s: must be one equality selector such as gpu-pool=inference", LupineServerSelectorAnno)
	}
	return selector, nil
}

// ValidateLupineServerSelector validates the optional server-pool annotation
// without mutating the Pod. The admission webhook also uses it for updates.
func ValidateLupineServerSelector(pod *corev1.Pod) error {
	_, err := lupineServerSelector(pod)
	return err
}

// PodRequestsRemoteGPU reports whether any container requests a RemoteGPU.
// It is used by update admission to preserve the create-time rule: an
// unrelated Pod may carry no RemoteGPU selector semantics at all.
func PodRequestsRemoteGPU(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for i := range pod.Spec.InitContainers {
		if count, _ := resourceValue(&pod.Spec.InitContainers[i], RemoteGPUResourceCount); count > 0 {
			return true
		}
	}
	for i := range pod.Spec.Containers {
		if count, _ := resourceValue(&pod.Spec.Containers[i], RemoteGPUResourceCount); count > 0 {
			return true
		}
	}
	return false
}

// phasedRequest is one container's request and when it runs. An ordinary
// init container runs alone, beside the sidecars started before it, and is
// done before the next container starts. Sidecars and app containers run
// together.
type phasedRequest struct {
	slot         int
	request      device.ContainerDeviceRequest
	ordinaryInit bool
}

// ordinaryInit reports whether allocation entry i of a pod, which counts init
// containers first, is an init container that runs to completion rather than
// a sidecar.
func ordinaryInit(pod *corev1.Pod, i int) bool {
	return pod != nil && i >= 0 && i < len(pod.Spec.InitContainers) && !util.IsSidecarContainer(&pod.Spec.InitContainers[i])
}

// podRequests returns every RemoteGPU request in the order the containers
// start, without merging container boundaries. Native sidecars live in
// InitContainers, so walking both pod container lists covers ordinary init
// containers, sidecars, and app containers while preserving each request's
// count and memory combination.
func (dev *RemoteGPUDevices) podRequests(pod *corev1.Pod) ([]phasedRequest, error) {
	if pod == nil {
		return nil, nil
	}
	requests := make([]phasedRequest, 0, len(pod.Spec.InitContainers)+len(pod.Spec.Containers))
	add := func(ctr *corev1.Container, slot int) error {
		request, err := dev.GenerateResourceRequests(ctr)
		if err != nil {
			return err
		}
		if request.Nums > 0 {
			requests = append(requests, phasedRequest{request: request, slot: slot, ordinaryInit: ordinaryInit(pod, slot)})
		}
		return nil
	}
	for i := range pod.Spec.InitContainers {
		if err := add(&pod.Spec.InitContainers[i], i); err != nil {
			return nil, err
		}
	}
	for i := range pod.Spec.Containers {
		if err := add(&pod.Spec.Containers[i], len(pod.Spec.InitContainers)+i); err != nil {
			return nil, err
		}
	}
	return requests, nil
}

// committedAllocation returns the lupine server already chosen by a previous
// container of this pod, and what those containers hold of each card while
// the next one runs. An ordinary init container is done by then, so it fixes
// the server but holds nothing.
func committedAllocation(allocated *device.PodDevices, pod *corev1.Pod) (string, map[string]share) {
	if allocated == nil {
		return "", nil
	}
	var server string
	own := map[string]share{}
	for i, ctrList := range (*allocated)[RemoteGPUCommonWord] {
		for _, d := range ctrList {
			if s := serverOf(d.UUID); s != "" {
				if server == "" {
					server = s
				}
				if !ordinaryInit(pod, i) {
					own[d.UUID] = own[d.UUID].add(grantShare(d))
				}
			}
		}
	}
	return server, own
}

// serversStillWhole drops servers the pool no longer has, or no longer has
// every card of.
//
// A refresh can clear the bookings that made tryFit refuse, but it can also
// remove a server or one of its cards. Retrying with the pre-refresh view
// would then read a card the fleet no longer has as merely unbooked, and
// PatchAnnotations would find no endpoint for the server naming it. A card the
// server gained does not matter: cards are handed out one by one.
func (dev *RemoteGPUDevices) serversStillWhole(byServer map[string][]*device.DeviceUsage, servers []string, live map[string]device.DeviceInfo) []string {
	kept := make([]string, 0, len(servers))
	for _, server := range servers {
		if _, ok := dev.pool.endpoint(server); !ok {
			continue
		}
		intact := true
		for _, d := range byServer[server] {
			if _, ok := live[d.ID]; !ok {
				intact = false
				break
			}
		}
		if intact {
			kept = append(kept, server)
		}
	}
	return kept
}

// shareable reports whether a request may take part of a card. It must name
// its memory, and HAMi-core must be delivered to the pod's server to hold it
// to that; without the library the memory request is only a filter and the
// card is taken whole.
func shareable(request device.ContainerDeviceRequest) bool {
	return request.Memreq > 0 && RemoteGPULibImage != ""
}

// cardState is one card as a request sees it.
type cardState struct {
	d *device.DeviceUsage
	// others is what other pods hold. own is what earlier containers of this
	// pod hold, which the request may share without limit on users.
	others cardUsage
	own    share
	// mutex is set when the pod runs under the mutex GPU scheduler policy.
	mutex bool
}

func (c cardState) usedMem() int64 {
	if c.own.whole {
		return c.d.Totalmem
	}
	return c.others.mem + c.own.mem
}

// check reports why a card cannot serve one container of the request, or ""
// when it can. contended says the reason is something another pod holds,
// which a fresh read of the pool may show has gone.
func (c cardState) check(request device.ContainerDeviceRequest) (reason string, contended bool) {
	switch {
	case !c.d.Health:
		return common.CardNotHealth, false
	case c.others.foreign:
		return common.ExclusiveDeviceAllocateConflict, true
	case c.mutex && c.others.users > 0:
		return common.ExclusiveDeviceAllocateConflict, true
	case request.Memreq > 0 && c.d.Totalmem < request.Memreq:
		return common.CardInsufficientMemory, false
	case c.others.users == 0 && c.own.whole:
		// An earlier container of this pod took the card whole. It is the
		// pod's alone, and its containers may share it as they like.
		return "", false
	case !shareable(request):
		// A whole card: nobody else may be on it.
		if c.others.users > 0 {
			return common.ExclusiveDeviceAllocateConflict, true
		}
	case c.others.whole:
		// Another pod took the card whole. Its grant records the card's
		// memory when it was made, which a larger card now would read as
		// room to share.
		return common.ExclusiveDeviceAllocateConflict, true
	case int64(c.others.users+c.own.users) >= c.d.Count:
		return common.CardTimeSlicingExhausted, c.others.users > 0
	case c.d.Totalmem-c.usedMem() < request.Memreq:
		return common.CardInsufficientMemory, c.others.users > 0
	}
	return "", false
}

// grant is what one container is given of a card.
func grant(c cardState, request device.ContainerDeviceRequest) device.ContainerDevice {
	if shareable(request) {
		return device.ContainerDevice{Idx: int(c.d.Index), UUID: c.d.ID, Type: request.Type, Usedmem: request.Memreq}
	}
	return device.ContainerDevice{Idx: int(c.d.Index), UUID: c.d.ID, Type: request.Type, Usedmem: c.d.Totalmem, Usedcores: c.d.Totalcore}
}

// pick returns the cards one container of the request would be given, or nil
// when the server cannot serve it, and how many cards could serve it. reason,
// when not nil, collects why the others were passed over. Cards this pod
// already uses come first, then the fullest, so a shared request fills one
// card before it starts on the next and whole cards stay whole.
func pick(cards []cardState, request device.ContainerDeviceRequest, reason map[string]int) (picked []int, usableCards int, contended bool) {
	usable := make([]int, 0, len(cards))
	for i, c := range cards {
		why, busy := c.check(request)
		if why != "" {
			if reason != nil {
				reason[why]++
			}
			contended = contended || busy
			continue
		}
		usable = append(usable, i)
	}
	if int64(len(usable)) < request.Nums {
		return nil, len(usable), contended
	}
	sort.SliceStable(usable, func(i, j int) bool {
		a, b := cards[usable[i]], cards[usable[j]]
		if (a.own.users > 0) != (b.own.users > 0) {
			return a.own.users > 0
		}
		if fa, fb := a.d.Totalmem-a.usedMem(), b.d.Totalmem-b.usedMem(); fa != fb {
			return fa < fb
		}
		return a.d.Index < b.d.Index
	})
	return usable[:request.Nums], len(usable), contended
}

// tryFit picks the server and cards the request should come from. It reads
// pool reservations, so the same call can answer differently before and after
// a refresh.
func (dev *RemoteGPUDevices) tryFit(byServer map[string][]*device.DeviceUsage, servers []string, request device.ContainerDeviceRequest, requirements []phasedRequest, pod *corev1.Pod, own map[string]share, allocated *device.PodDevices) (bool, map[string]device.ContainerDevices, map[string]int, bool) {
	tmpDevs := map[string]device.ContainerDevices{}
	reason := map[string]int{}
	contended := false
	// Usage may predate a pool refresh, including the forced refresh in Fit.
	// Missing or changed cards and failed reservation reads must not be
	// treated as free just because the caller's cached usage still reports
	// them healthy. Cards and holders are read under one lock.
	live, holders := dev.pool.snapshotFor(pod)
	whole := map[string]bool{}
	for _, server := range dev.serversStillWhole(byServer, servers, live) {
		whole[server] = true
	}

	type candidate struct {
		server string
		cards  []cardState
		plan   device.PodSingleDevice // all grants when choosing a shared endpoint
		picked []int                  // the cards this container gets
		usable int                    // cards that could serve it
	}
	isMutex := util.PolicyContains(util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, pod), util.GPUSchedulerPolicyMutex)
	candidates := make([]candidate, 0, len(servers))
	for _, server := range servers {
		if !whole[server] {
			reason[common.CardNotHealth] += len(byServer[server])
			continue
		}
		c := candidate{server: server, cards: make([]cardState, 0, len(byServer[server]))}
		for _, d := range byServer[server] {
			// What the card offers comes from the same read as who holds it.
			// The caller's copy may predate a refresh that changed its split
			// count or memory, and sharing by those would overcommit it.
			lc := live[d.ID]
			cur := *d
			cur.Index, cur.Count, cur.Totalmem, cur.Totalcore = lc.Index, lc.Count, lc.Devmem, lc.Devcore
			cur.Health = d.Health && lc.Health
			d = &cur
			st := cardState{d: d, others: holders[d.ID], own: own[d.ID], mutex: isMutex}
			// The node's usage view covers pods on this client node, which the
			// pool counts too, plus this pod's earlier containers. Taking the
			// larger of the two views never counts a pod twice.
			ownMem := max(st.own.mem, 0)
			st.others.users = max(st.others.users, int(d.Used)-st.own.users)
			st.others.mem = max(st.others.mem, d.Usedmem-ownMem)
			c.cards = append(c.cards, st)
		}
		picked, usable, busy := pick(c.cards, request, reason)
		contended = contended || busy
		plan, fits, busy := podFits(c.cards, requirements)
		contended = contended || busy
		if picked == nil || !fits {
			reason[common.NodeInsufficientDevice]++
			continue
		}
		c.plan = plan
		c.picked, c.usable = picked, usable
		candidates = append(candidates, c)
	}

	// The server with the fewest usable cards that still serves the request
	// leaves the deeper servers for requests that need them. servers arrives
	// sorted by name and the sort is stable, so equal servers are picked the
	// same way on every call, which repeated Filter calls for one pod rely on.
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].usable < candidates[j].usable
	})
	for _, c := range candidates {
		// Whole-card grants charge the server's actual card memory.
		grants := make(device.ContainerDevices, 0, len(c.picked))
		for _, i := range c.picked {
			grants = append(grants, grant(c.cards[i], request))
		}
		// The first grant pins the endpoint. Check quota as it will look
		// at the last request, including any later whole-card grants.
		prior, current := allocated, grants
		if c.plan != nil {
			last := len(c.plan) - 1
			prior = &device.PodDevices{RemoteGPUDevice: c.plan[:last]}
			current = c.plan[last]
		}
		if !device.FitPodQuota(pod, prior, RemoteGPUDevice, current) {
			reason[common.ResourceQuotaNotFit] += len(c.picked)
			continue
		}
		tmpDevs[request.Type] = grants
		klog.V(4).InfoS("remotegpu: allocated from a lupine server",
			"pod", klog.KObj(pod), "server", c.server, "cards", request.Nums, "shared", shareable(request))
		return true, tmpDevs, reason, contended
	}
	return false, tmpDevs, reason, contended
}

// podFits reports whether the server can serve every container request of the
// pod, as the later containers will be fitted: in order, each on the cards
// the ones still running before it left. Capacity is checked at the pod's
// peak, so an ordinary init container is fitted beside the sidecars before it
// and then gives its cards back. Requests are deliberately not collapsed: a
// server with one large and one small card can satisfy 1x large-memory and 2x
// low-memory requests even though it cannot satisfy a synthetic 2x
// large-memory request.
//
// It also reports whether another pod stood in the way of a request, which a
// fresh read of the pool may show has gone.
//
// For a multi-container choice, return the grants in their original pod
// slots so quota accounting can distinguish ordinary init from concurrent use.
func podFits(cards []cardState, requests []phasedRequest) (device.PodSingleDevice, bool, bool) {
	var plan device.PodSingleDevice
	if len(requests) > 1 {
		plan = make(device.PodSingleDevice, requests[len(requests)-1].slot+1)
	}
	cards = slices.Clone(cards)
	for _, r := range requests {
		picked, _, busy := pick(cards, r.request, nil)
		if picked == nil {
			return nil, false, busy
		}
		for _, i := range picked {
			g := grant(cards[i], r.request)
			if plan != nil {
				plan[r.slot] = append(plan[r.slot], g)
			}
			if !r.ordinaryInit {
				cards[i].own = cards[i].own.add(grantShare(g))
			}
		}
	}
	return plan, true, false
}

// resourceQuantity reads a resource from limits, falling back to requests.
func resourceQuantity(ctr *corev1.Container, name string) (resource.Quantity, bool) {
	if name == "" || ctr == nil {
		return resource.Quantity{}, false
	}
	v, ok := ctr.Resources.Limits[corev1.ResourceName(name)]
	if !ok {
		v, ok = ctr.Resources.Requests[corev1.ResourceName(name)]
	}
	return v, ok
}

// resourceValue reads a resource from limits, falling back to requests, as a
// whole number between 0 and MaxInt64. A missing resource is 0. AsInt64 is not
// enough: it refuses 1000m and 9223372036854775807, which are whole numbers.
func resourceValue(ctr *corev1.Container, name string) (int64, error) {
	v, ok := resourceQuantity(ctr, name)
	if !ok || v.Sign() == 0 {
		return 0, nil
	}
	// A value scaled by 10^19 or more is past MaxInt64. Refusing it before
	// Cmp keeps an exponent such as 1e1000000 from a costly rescale.
	whole := v.Sign() > 0 && v.AsDec().Scale() >= -18
	var n int64
	if whole {
		n = v.Value()
		whole = v.Cmp(*resource.NewQuantity(n, resource.DecimalSI)) == 0
	}
	if !whole {
		return 0, fmt.Errorf("%s %s is not a whole number between 0 and %d", name, v.String(), int64(math.MaxInt64))
	}
	return n, nil
}

// requestedCards reads a container's RemoteGPU count and per-card memory.
// Memory is read only with a positive count; zero memory means no limit.
func requestedCards(ctr *corev1.Container) (count, memory int64, err error) {
	count, err = resourceValue(ctr, RemoteGPUResourceCount)
	if err == nil && count > 0 {
		memory, err = resourceValue(ctr, RemoteGPUResourceMemory)
	}
	if err != nil {
		return 0, 0, &device.ErrInvalidDeviceRequest{Container: ctr.Name, Device: "remotegpu", Reason: err.Error()}
	}
	return count, memory, nil
}

// rejectForeignWorkloadIdentity refuses a workload identity admission would
// otherwise replace. The monitor matches Lupine's client_id to the Pod UID
// and container name, so a different value cannot be attributed.
func rejectForeignWorkloadIdentity(ctr *corev1.Container) error {
	wantID := "$(" + remotePodUIDEnv + ")/" + ctr.Name
	for _, env := range ctr.Env {
		switch env.Name {
		case remotePodUIDEnv:
			if !canonicalPodUIDEnv(env) {
				return fmt.Errorf("container %q sets %s; leave it unset so admission can use the Pod UID", ctr.Name, remotePodUIDEnv)
			}
		case lupineWorkloadIDEnv:
			if env.ValueFrom != nil || env.Value != wantID {
				return fmt.Errorf("container %q sets %s to %q; leave it unset so admission can use the Pod UID and container name", ctr.Name, lupineWorkloadIDEnv, env.Value)
			}
		}
	}
	return nil
}

func canonicalPodUIDEnv(env corev1.EnvVar) bool {
	if env.Value != "" || env.ValueFrom == nil || env.ValueFrom.FieldRef == nil {
		return false
	}
	src := env.ValueFrom
	if src.ConfigMapKeyRef != nil || src.SecretKeyRef != nil || src.ResourceFieldRef != nil {
		return false
	}
	return src.FieldRef.FieldPath == "metadata.uid"
}

// setEnv replaces an env var of the same name rather than appending a second
// entry with the same key.
func setEnv(ctr *corev1.Container, env corev1.EnvVar) {
	for i := range ctr.Env {
		if ctr.Env[i].Name == env.Name {
			ctr.Env[i] = env
			// Kubelet uses the last value. Keep the first position for
			// expansion by later variables, but remove any shadowing entries.
			tail := slices.DeleteFunc(ctr.Env[i+1:], func(e corev1.EnvVar) bool { return e.Name == env.Name })
			ctr.Env = ctr.Env[:i+1+len(tail)]
			return
		}
	}
	ctr.Env = append(ctr.Env, env)
}
