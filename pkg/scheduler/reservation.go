/*
Copyright 2026 The HAMi Authors.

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

package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
)

const (
	// reservationHeld says that every Filter counts the reservation.
	reservationHeld = "Held"
	// reservationReleased is final, the reservation holds nothing any more.
	reservationReleased = "Released"

	reservationSyncTimeout = 30 * time.Second
	reservationInterval    = time.Second
)

var gpuReservations = schema.GroupVersionResource{Group: "hami.io", Version: "v1alpha1", Resource: "gpureservations"}

// gpuReservation holds shares of GPUs back for one pod of its namespace.
type gpuReservation struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              gpuReservationSpec   `json:"spec"`
	Status            gpuReservationStatus `json:"status"`
}

type gpuReservationSpec struct {
	NodeName string           `json:"nodeName"`
	Devices  []reservedDevice `json:"devices"`
	// Exactly one of PodUID and PodSelector names the owner. The selector is
	// for a pod that does not exist yet, so it ignores older pods.
	PodUID      k8stypes.UID          `json:"podUID"`
	PodSelector *metav1.LabelSelector `json:"podSelector"`
	// TakesOver are running pods whose share passes to the reservation when
	// they end. Until then its memory and cores are not counted twice. The
	// slot is, a reservation always has its own.
	TakesOver  []k8stypes.UID `json:"takesOver"`
	TTLSeconds int64          `json:"ttlSeconds"`
}

// reservedDevice is a share of one NVIDIA GPU that is not in MIG or MPS mode.
type reservedDevice struct {
	UUID      string `json:"uuid"`
	MemoryMiB int64  `json:"memoryMiB"`
	Cores     int64  `json:"cores"`
}

type gpuReservationStatus struct {
	Phase   string `json:"phase"`
	Message string `json:"message"`
}

// owns reports whether the reservation is for pod.
func (r *gpuReservation) owns(pod *corev1.Pod) bool {
	if pod.Namespace != r.Namespace {
		return false
	}
	if r.Spec.PodUID != "" {
		return pod.UID == r.Spec.PodUID
	}
	selector, err := metav1.LabelSelectorAsSelector(r.Spec.PodSelector)
	return err == nil && !selector.Empty() && selector.Matches(labels.Set(pod.Labels)) &&
		!pod.CreationTimestamp.Before(&r.CreationTimestamp)
}

// consumed reports whether the owner has devices, which then count instead of
// the reservation.
func (r *gpuReservation) consumed(podsInfo []*device.PodInfo) bool {
	return slices.ContainsFunc(podsInfo, func(pi *device.PodInfo) bool { return r.owns(pi.Pod) })
}

func (r *gpuReservation) expired() bool {
	return time.Since(r.CreationTimestamp.Time) >= time.Duration(r.Spec.TTLSeconds)*time.Second
}

type takeoverKey struct {
	node string
	pod  k8stypes.UID
	gpu  string
}

// A vertex represents either a running pod's unused share or a reservation.
// Forward edges allow a reservation to use a pod. Reverse edges record how
// much of that pod's share the reservation could move to another source.
type takeoverVertex struct {
	free  int64
	edges map[*takeoverVertex]int64
}

// uncovered matches the new demand without reducing any earlier reservation's
// credit. Each shortest augmenting path moves a whole bottleneck amount, not
// one MiB or core at a time. The graph lasts for one accounting pass.
func uncovered(demand int64, sources []*takeoverVertex) int64 {
	if demand == 0 || len(sources) == 0 {
		return demand
	}
	// A single uncontested source needs no matching graph.
	if len(sources) == 1 && len(sources[0].edges) == 0 {
		amount := min(demand, sources[0].free)
		sources[0].free -= amount
		return demand - amount
	}
	claim := &takeoverVertex{edges: make(map[*takeoverVertex]int64, len(sources))}
	for _, src := range sources {
		claim.edges[src] = demand
	}
	for demand > 0 {
		parent := map[*takeoverVertex]*takeoverVertex{claim: nil}
		queue := []*takeoverVertex{claim}
		for len(queue) > 0 && queue[0].free == 0 {
			v := queue[0]
			queue = queue[1:]
			for next, capacity := range v.edges {
				if _, seen := parent[next]; capacity > 0 && !seen {
					parent[next] = v
					queue = append(queue, next)
				}
			}
		}
		if len(queue) == 0 {
			break
		}
		end := queue[0]
		amount := min(demand, end.free)
		for v := end; v != claim; v = parent[v] {
			amount = min(amount, parent[v].edges[v])
		}
		for v := end; v != claim; v = parent[v] {
			u := parent[v]
			u.edges[v] -= amount
			if v.edges == nil {
				v.edges = make(map[*takeoverVertex]int64)
			}
			v.edges[u] += amount
		}
		end.free -= amount
		demand -= amount
	}
	return demand
}

type takeoverShare struct {
	memory, cores takeoverVertex
}

type takeoverShares map[takeoverKey]*takeoverShare

func remainingShares(podsInfo []*device.PodInfo, gone map[k8stypes.UID]struct{}) takeoverShares {
	shares := make(takeoverShares)
	for _, pi := range podsInfo {
		if _, removed := gone[pi.UID]; removed {
			continue
		}
		for _, ctr := range pi.Devices[nvidia.NvidiaGPUDevice] {
			for _, used := range ctr {
				key := takeoverKey{pi.NodeID, pi.UID, used.UUID}
				if shares[key] == nil {
					shares[key] = &takeoverShare{}
				}
				shares[key].memory.free += used.Usedmem
				shares[key].cores.free += used.Usedcores
			}
		}
	}
	return shares
}

// Each reservation holds its own slot. Memory and cores can transfer
// independently, but only on the same node and GPU.
func (r *gpuReservation) entry(shares takeoverShares) *device.PodInfo {
	var held device.ContainerDevices
	for _, d := range r.Spec.Devices {
		var memory, cores []*takeoverVertex
		for _, uid := range r.Spec.TakesOver {
			if share := shares[takeoverKey{r.Spec.NodeName, uid, d.UUID}]; share != nil {
				memory = append(memory, &share.memory)
				cores = append(cores, &share.cores)
			}
		}
		held = append(held, device.ContainerDevice{
			UUID: d.UUID, Type: nvidia.NvidiaGPUDevice,
			Usedmem: uncovered(d.MemoryMiB, memory), Usedcores: uncovered(d.Cores, cores),
		})
	}
	devices := device.PodDevices{nvidia.NvidiaGPUDevice: {held}}
	return &device.PodInfo{
		Pod:    &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: r.Name, UID: r.UID}},
		NodeID: r.Spec.NodeName, Devices: devices, RawDevices: devices,
	}
}

// startReservations starts the informer of GPUReservations. Without them in
// the cache Filter would give away what is held, so an error stops the start.
func (s *Scheduler) startReservations(dynamicClient dynamic.Interface) error {
	s.dynamicClient = dynamicClient
	informer := dynamicinformer.NewDynamicSharedInformerFactory(s.dynamicClient, defaultResync).ForResource(gpuReservations)
	s.reservationLister = informer.Lister()
	go informer.Informer().Run(s.stopCh)
	ctx, cancel := context.WithTimeout(context.Background(), reservationSyncTimeout)
	defer cancel()
	if !cache.WaitForCacheSync(ctx.Done(), informer.Informer().HasSynced) {
		return fmt.Errorf("the GPUReservation cache did not sync in %s, check the CRD and the RBAC of the scheduler", reservationSyncTimeout)
	}
	go func() {
		ticker := time.NewTicker(reservationInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.syncReservations()
			case <-s.stopCh:
				return
			}
		}
	}()
	return nil
}

// activeReservations returns the reservations that are not released, the held
// ones first and then the oldest.
func (s *Scheduler) activeReservations() []*gpuReservation {
	if s.reservationLister == nil {
		return nil
	}
	objs, err := s.reservationLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list GPU reservations")
		return nil
	}
	var active []*gpuReservation
	for _, obj := range objs {
		object, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		r := &gpuReservation{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, r); err != nil {
			klog.ErrorS(err, "Ignoring a GPU reservation that cannot be read")
			continue
		}
		if r.Status.Phase != reservationReleased {
			active = append(active, r)
		}
	}
	slices.SortFunc(active, func(a, b *gpuReservation) int {
		if a.Status.Phase != b.Status.Phase {
			return -cmp.Compare(a.Status.Phase, b.Status.Phase)
		}
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.UID, b.UID))
	})
	return active
}

// reservationsAgainst returns the reservations that count for task. The members
// of a gang are no exception: their reservations keep each other out.
func (s *Scheduler) reservationsAgainst(task *corev1.Pod) []*gpuReservation {
	active := s.activeReservations()
	if len(active) == 0 {
		return nil
	}
	podsInfo := s.podManager.ListPodsInfo()
	return slices.DeleteFunc(active, func(r *gpuReservation) bool {
		return r.expired() || r.owns(task) || r.consumed(podsInfo)
	})
}

// reservedFrom returns pod cache entries that hold reserved devices back from
// task, once the pods in gone have ended. Callers hold allocLock.
func (s *Scheduler) reservedFrom(task *corev1.Pod, gone map[k8stypes.UID]struct{}) []*device.PodInfo {
	reservations := s.reservationsAgainst(task)
	if len(reservations) == 0 {
		return nil
	}
	var held []*device.PodInfo
	shares := remainingShares(s.podManager.ListPodsInfo(), gone)
	for _, r := range reservations {
		held = append(held, r.entry(shares))
	}
	return held
}

// covers reports whether the reservation holds all of the devices that pod gets
// on node by a preemption plan. It holds one slot of each GPU.
func (r *gpuReservation) covers(pod *corev1.Pod, node string, devices device.PodDevices) bool {
	if r.Spec.NodeName != node || !r.owns(pod) {
		return false
	}
	left := map[string]reservedDevice{}
	for _, d := range r.Spec.Devices {
		left[d.UUID] = d
	}
	for _, containers := range devices {
		for _, used := range slices.Concat(containers...) {
			d, ok := left[used.UUID]
			if !ok || used.Slots > 1 || used.Usedmem > d.MemoryMiB || used.Usedcores > d.Cores {
				return false
			}
			delete(left, used.UUID)
		}
	}
	return true
}

// syncReservations writes the phase of every reservation that changed. Only
// the leader does, once it has registered the devices of the nodes: without
// them nothing fits, and Released is final.
func (s *Scheduler) syncReservations() {
	if !s.leaderManager.IsLeader() || !s.synced.Load() {
		return
	}
	s.allocLock.Lock()
	changed := map[*gpuReservation]gpuReservationStatus{}
	var counted []*gpuReservation
	podsInfo := s.podManager.ListPodsInfo()
	for _, r := range s.activeReservations() {
		if reason := s.reservationOver(r); reason != "" {
			changed[r] = gpuReservationStatus{reservationReleased, reason}
			continue
		}
		// An owner between Filter and Bind has the devices already. Binding ends
		// the reservation, a failure brings it back here.
		if r.Status.Phase != reservationHeld && !r.consumed(podsInfo) {
			if reason := s.reservationMisfit(r, counted); reason != "" {
				changed[r] = gpuReservationStatus{reservationReleased, reason}
				continue
			}
			changed[r] = gpuReservationStatus{Phase: reservationHeld}
		}
		counted = append(counted, r)
	}
	s.allocLock.Unlock()

	for r, status := range changed {
		// With the version, a replica that lost the lead cannot overwrite the
		// status of the new leader.
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": r.ResourceVersion}, "status": status})
		if err != nil {
			klog.ErrorS(err, "Failed to encode the status of a GPU reservation")
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err = s.dynamicClient.Resource(gpuReservations).Namespace(r.Namespace).Patch(ctx, r.Name, k8stypes.MergePatchType, patch, metav1.PatchOptions{}, "status")
		cancel()
		if err != nil {
			// The next run tries again.
			klog.ErrorS(err, "Failed to update a GPU reservation", "reservation", klog.KRef(r.Namespace, r.Name))
			continue
		}
		klog.InfoS("Updated a GPU reservation", "reservation", klog.KRef(r.Namespace, r.Name), "phase", status.Phase, "message", status.Message)
	}
}

// reservationOver returns why the reservation is not needed any more, or "".
func (s *Scheduler) reservationOver(r *gpuReservation) string {
	if r.expired() {
		return "the time limit has passed"
	}
	pods, err := s.podLister.Pods(r.Namespace).List(labels.Everything())
	if err != nil {
		return ""
	}
	for _, pod := range pods {
		if pod.Spec.NodeName != "" && r.owns(pod) {
			return fmt.Sprintf("pod %s runs on node %s", pod.Name, pod.Spec.NodeName)
		}
	}
	return ""
}

// reservationMisfit returns why the devices cannot be held next to the pods and
// the reservations counted before, or "". The pods it takes over count as gone.
// Callers hold allocLock.
func (s *Scheduler) reservationMisfit(r *gpuReservation, counted []*gpuReservation) string {
	nodes := []string{r.Spec.NodeName}
	podsInfo := s.podManager.ListPodsInfoForNodes(&nodes)
	entries := slices.Clone(podsInfo)
	own := r.entry(nil)
	entries = append(entries, own)
	gone := map[k8stypes.UID]struct{}{}
	for _, uid := range r.Spec.TakesOver {
		gone[uid] = struct{}{}
	}
	// Another reservation may take over the same pods, their share is there once.
	shares := remainingShares(podsInfo, gone)
	all := s.podManager.ListPodsInfo()
	beside := []*gpuReservation{r}
	for _, other := range counted {
		if !other.consumed(all) {
			entries = append(entries, other.entry(shares))
			beside = append(beside, other)
		}
	}
	entries = append(entries, s.nominatedBeside(own.Pod, beside)...)
	usage, _, failed, err := s.nodesUsageFrom(&nodes, own.Pod, entries, gone)
	if err != nil {
		return err.Error()
	}
	node, ok := (*usage)[r.Spec.NodeName]
	if !ok {
		return fmt.Sprintf("node %s: %s", r.Spec.NodeName, failed[r.Spec.NodeName])
	}
	for _, want := range r.Spec.Devices {
		i := slices.IndexFunc(node.Devices.DeviceLists, func(d *policy.DeviceListsScore) bool {
			return matchesDevice(d.Device, nvidia.NvidiaGPUDevice, want.UUID)
		})
		if i < 0 {
			return fmt.Sprintf("node %s has no NVIDIA GPU %s", r.Spec.NodeName, want.UUID)
		}
		d := node.Devices.DeviceLists[i].Device
		switch {
		case d.Mode == nvidia.MigMode, d.Mode == nvidia.MpsMode:
			// Both need more than memory and cores to tell who fits.
			return fmt.Sprintf("GPU %s is in %s mode", want.UUID, d.Mode)
		case !d.Health:
			return fmt.Sprintf("GPU %s is not healthy", want.UUID)
		case d.Usedmem > d.Totalmem, d.Used > d.Count, d.Usedcores > d.Totalcore,
			// As in Fit, all cores means no other pod on the GPU.
			want.Cores == d.Totalcore && d.Used > 1,
			want.Cores == 0 && d.Usedcores == d.Totalcore:
			return fmt.Sprintf("GPU %s has no room", want.UUID)
		}
	}
	return ""
}
