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
	"errors"
	"fmt"
	"slices"
	"sync"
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
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

const (
	// reservationHeld says that every Filter counts the reservation.
	reservationHeld = "Held"
	// reservationReleased is final, the reservation holds nothing any more.
	reservationReleased = "Released"

	reservationSyncTimeout = 30 * time.Second
	reservationInterval    = time.Second
	// maxReservationTTL is the largest ttlSeconds the CRD accepts.
	maxReservationTTL = time.Hour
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

// selectorError returns why the podSelector cannot select any pod, or nil.
// Such a reservation has no owner, so it holds nothing back.
func (r *gpuReservation) selectorError() error {
	if r.Spec.PodUID != "" || r.Spec.PodSelector == nil {
		return nil
	}
	selector, err := metav1.LabelSelectorAsSelector(r.Spec.PodSelector)
	if err == nil && selector.Empty() {
		return errors.New("it is empty")
	}
	return err
}

// usesReservedDevices reports whether a pod on node with devices uses any of
// the reservation's devices.
func (r *gpuReservation) usesReservedDevices(node string, devices device.PodDevices) bool {
	if r.Spec.NodeName != node {
		return false
	}
	for _, containers := range devices {
		for _, used := range slices.Concat(containers...) {
			if slices.ContainsFunc(r.Spec.Devices, func(d reservedDevice) bool { return d.UUID == used.UUID }) {
				return true
			}
		}
	}
	return false
}

// consumedBy reports whether pod running on node with devices has taken this
// reservation. For podUID reservations, any device allocation for that pod
// consumes it; for podSelector reservations, it must use a reserved device.
func (r *gpuReservation) consumedBy(pod *corev1.Pod, node string, devices device.PodDevices) bool {
	if !r.owns(pod) {
		return false
	}
	if r.Spec.PodUID != "" {
		return true
	}
	return r.usesReservedDevices(node, devices)
}

// consumed reports whether an owner has taken the reservation, its devices then
// count instead.
func (r *gpuReservation) consumed(podsInfo []*device.PodInfo) bool {
	return slices.ContainsFunc(podsInfo, func(pi *device.PodInfo) bool {
		return r.consumedBy(pi.Pod, pi.NodeID, pi.Devices)
	})
}

// deletedOwners remembers the UIDs of deleted pods for as long as a
// reservation can live. A podUID reservation names a pod that already exists,
// so once that pod is deleted nothing can use the reservation any more.
type deletedOwners struct {
	mu   sync.Mutex
	uids map[k8stypes.UID]time.Time
}

func (d *deletedOwners) add(uid k8stypes.UID, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.uids == nil {
		d.uids = make(map[k8stypes.UID]time.Time)
	}
	d.uids[uid] = now
}

// prune forgets the deletions older than the longest reservation.
func (d *deletedOwners) prune(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for u, at := range d.uids {
		if now.Sub(at) > maxReservationTTL {
			delete(d.uids, u)
		}
	}
}

func (d *deletedOwners) has(uid k8stypes.UID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.uids[uid]
	return ok
}

func (r *gpuReservation) expired() bool {
	return time.Since(r.CreationTimestamp.Time) >= time.Duration(r.Spec.TTLSeconds)*time.Second
}

// gpuClaim is what a reservation, or its owner in place of it, takes of a node
// once the pods in takesOver have ended.
type gpuClaim struct {
	*device.PodInfo
	takesOver []k8stypes.UID
}

func (r *gpuReservation) claim() gpuClaim {
	var held device.ContainerDevices
	for _, d := range r.Spec.Devices {
		held = append(held, device.ContainerDevice{
			UUID: d.UUID, Type: nvidia.NvidiaGPUDevice, Usedmem: d.MemoryMiB, Usedcores: d.Cores,
		})
	}
	return gpuClaim{&device.PodInfo{
		Pod:    &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: r.Name, UID: r.UID}},
		NodeID: r.Spec.NodeName, Devices: device.PodDevices{nvidia.NvidiaGPUDevice: {held}},
	}, r.Spec.TakesOver}
}

// claimEntries returns a pod cache entry for each claim, less what the pods it
// takes over still use of its devices. Claims on the same pod share that once.
func claimEntries(claims []gpuClaim, podsInfo []*device.PodInfo) []*device.PodInfo {
	type share struct {
		pod k8stypes.UID
		gpu string
	}
	passed := map[share]reservedDevice{}
	entries := make([]*device.PodInfo, 0, len(claims))
	for _, claim := range claims {
		devices := claim.Devices.DeepCopy()
		for _, held := range devices[nvidia.NvidiaGPUDevice] {
			for i := range held {
				for _, pi := range podsInfo {
					if pi.NodeID != claim.NodeID || !slices.Contains(claim.takesOver, pi.UID) {
						continue
					}
					key := share{pi.UID, held[i].UUID}
					var memory, cores int64
					for _, used := range slices.Concat(pi.Devices[nvidia.NvidiaGPUDevice]...) {
						if used.UUID == held[i].UUID {
							memory, cores = memory+used.Usedmem, cores+used.Usedcores
						}
					}
					before := passed[key]
					memory = min(memory-before.MemoryMiB, held[i].Usedmem)
					cores = min(cores-before.Cores, held[i].Usedcores)
					held[i].Usedmem, held[i].Usedcores = held[i].Usedmem-memory, held[i].Usedcores-cores
					passed[key] = reservedDevice{MemoryMiB: before.MemoryMiB + memory, Cores: before.Cores + cores}
				}
			}
		}
		entries = append(entries, &device.PodInfo{Pod: claim.Pod, NodeID: claim.NodeID, Devices: devices, RawDevices: devices})
	}
	return entries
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

// reservationsAgainst returns the reservations that count for task next to
// podsInfo. The members of a gang are no exception: their reservations keep each
// other out.
func (s *Scheduler) reservationsAgainst(task *corev1.Pod, podsInfo []*device.PodInfo) []*gpuReservation {
	active := s.activeReservations()
	if len(active) == 0 {
		return nil
	}
	return slices.DeleteFunc(active, func(r *gpuReservation) bool {
		return r.expired() || s.ownerDeleted(r) || r.selectorError() != nil || r.owns(task) || r.consumed(podsInfo)
	})
}

// reservedFrom returns pod cache entries that hold reserved devices back from
// task, once the pods in gone have ended. Callers hold allocLock.
func (s *Scheduler) reservedFrom(task *corev1.Pod, gone map[k8stypes.UID]struct{}) []*device.PodInfo {
	podsInfo := s.podManager.ListPodsInfo()
	reservations := s.reservationsAgainst(task, podsInfo)
	if len(reservations) == 0 {
		return nil
	}
	claims := make([]gpuClaim, len(reservations))
	for i, r := range reservations {
		claims[i] = r.claim()
	}
	return claimEntries(claims, without(podsInfo, gone))
}

// InspectReservedMemory returns the memory in MiB that Held reservations keep
// from other pods, by node and GPU UUID. What the pods in takesOver still use is
// left out, it counts as allocated. It does not take allocLock, so reading the
// metrics never makes Filter wait.
func (s *Scheduler) InspectReservedMemory() map[string]map[string]int64 {
	if s.leaderManager != nil && !s.leaderManager.IsLeader() {
		return nil
	}
	podsInfo := s.podManager.ListPodsInfo()
	var claims []gpuClaim
	for _, r := range s.reservationsAgainst(&corev1.Pod{}, podsInfo) {
		if r.Status.Phase == reservationHeld {
			claims = append(claims, r.claim())
		}
	}
	reserved := map[string]map[string]int64{}
	for _, entry := range claimEntries(claims, podsInfo) {
		if reserved[entry.NodeID] == nil {
			reserved[entry.NodeID] = map[string]int64{}
		}
		for _, d := range slices.Concat(entry.Devices[nvidia.NvidiaGPUDevice]...) {
			reserved[entry.NodeID][d.UUID] += d.Usedmem
		}
	}
	return reserved
}

// expectReservationOwners returns pod cache entries for the reservations against
// task, and those of them that stand for a task pod in place of its reservations:
// the pods that wait for the devices and fit there, as Filter would place them.
func (s *Scheduler) expectReservationOwners(task *corev1.Pod, requests device.PodDeviceRequests, podsInfo []*device.PodInfo) (entries, owners []*device.PodInfo) {
	reservations := s.reservationsAgainst(task, podsInfo)
	if len(reservations) == 0 {
		return nil, nil
	}
	pods := s.waitingOwners(reservations)
	holds := make([]gpuClaim, len(reservations))
	over := make([]bool, len(reservations))
	reservedFor := slices.Repeat([]int{-1}, len(reservations))
	for i, r := range reservations {
		holds[i] = r.claim()
	}
	var placed []gpuClaim
	// claimsWithout returns all claims but the holds that skip names.
	claimsWithout := func(skip func(i int) bool) []gpuClaim {
		claims := slices.Clone(placed)
		for i, hold := range holds {
			if !over[i] && !skip(i) {
				claims = append(claims, hold)
			}
		}
		return claims
	}
	// place returns what pod j gets on the node of reservation i. Its own
	// reservations end with that, unless they are meant for another pod.
	place := func(i, j int) (gpuClaim, bool) {
		pod, nodeID := pods[j], reservations[i].Spec.NodeName
		var reserved []reservedDevice
		var takesOver []k8stypes.UID
		claims := claimsWithout(func(k int) bool {
			r := reservations[k]
			if !r.owns(pod) || reservedFor[k] >= 0 && reservedFor[k] != j {
				return false
			}
			if r.Spec.NodeName == nodeID {
				reserved, takesOver = append(reserved, r.Spec.Devices...), append(takesOver, r.Spec.TakesOver...)
			}
			return true
		})
		devices := s.placeOwner(pod, nodeID, reserved, claims, slices.DeleteFunc(slices.Clone(podsInfo), func(pi *device.PodInfo) bool {
			return slices.Contains(takesOver, pi.UID)
		}))
		return gpuClaim{&device.PodInfo{Pod: pod, NodeID: nodeID, Devices: devices}, takesOver}, devices != nil
	}

	candidates := make([][]int, len(reservations))
	for i, r := range reservations {
		for j, pod := range pods {
			if !r.owns(pod) {
				continue
			}
			if _, fits := place(i, j); fits {
				candidates[i] = append(candidates[i], j)
			}
		}
	}
	matched := matchReservations(candidates, len(pods))
	for j, i := range matched {
		if i >= 0 {
			reservedFor[i] = j
		}
	}
	expected := make([]bool, len(pods))
	for j, i := range matched {
		if i < 0 {
			continue
		}
		// An earlier pod can have taken the room next to the reservation.
		if owner, fits := place(i, j); fits {
			expected[j] = true
			placed = append(placed, owner)
			for k, r := range reservations {
				over[k] = over[k] || r.consumedBy(owner.Pod, owner.NodeID, owner.Devices) && (reservedFor[k] < 0 || reservedFor[k] == j)
			}
		}
	}
	// As in consumed, an owner can also end a reservation meant for another pod.
	for i, r := range reservations {
		over[i] = over[i] || slices.ContainsFunc(placed, func(owner gpuClaim) bool {
			return r.consumedBy(owner.Pod, owner.NodeID, owner.Devices)
		})
	}

	// Where the pod does not fit, the reservation still costs task the room of a
	// pod or more. Let it stand for the pod then, instead of counting both.
	for i, r := range reservations {
		j := -1
		for k, pod := range pods {
			if !expected[k] && r.owns(pod) && !sameSuperpodTask(pod, task) {
				j = k
				break
			}
		}
		if over[i] || j < 0 {
			continue
		}
		room := func(skip bool) int64 {
			claims := claimsWithout(func(k int) bool { return skip && k == i })
			usage, _, _, err := s.nodesUsageFrom(&[]string{r.Spec.NodeName}, task, slices.Concat(podsInfo, claimEntries(claims, podsInfo)), nil)
			if err != nil {
				return 0
			}
			limits, err := s.hostResourceFitLimits(task, *usage, claimEntries(placed, podsInfo)...)
			if err != nil || (*usage)[r.Spec.NodeName] == nil {
				return 0
			}
			return s.countFittingPods((*usage)[r.Spec.NodeName], task, requests, limits[r.Spec.NodeName])
		}
		if room(false) < room(true) {
			expected[j] = true
			holds[i].Pod = pods[j]
		}
	}
	entries = claimEntries(claimsWithout(func(int) bool { return false }), podsInfo)
	return entries, slices.Clone(entries[:len(placed)])
}

// placeOwner returns the devices that pod would get on the node next to claims
// and podsInfo, on the reserved GPUs if it fits there, or nil.
func (s *Scheduler) placeOwner(pod *corev1.Pod, nodeID string, reserved []reservedDevice, claims []gpuClaim, podsInfo []*device.PodInfo) device.PodDevices {
	usage, _, _, err := s.nodesUsageFrom(&[]string{nodeID}, pod, slices.Concat(podsInfo, claimEntries(claims, podsInfo)), nil)
	if err != nil || (*usage)[nodeID] == nil {
		return nil
	}
	all := (*usage)[nodeID]
	node := s.currentNode(nodeID, all.Node)
	if node.Spec.Unschedulable || !topologyGangMemberMatchesNode(pod, node) {
		return nil
	}
	if ctx := s.prepareSuperpodContext(pod, resolveNodeSchedulerPolicy(pod)); ctx != nil && ctx.TaskAnchored {
		if _, joins := ctx.Superpods[node.Labels[util.SuperPodIDLabel]]; !joins {
			return nil
		}
	}
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		return nil
	}
	weights, err := util.GetDeviceScoringWeightsByPod(pod)
	if err != nil {
		return nil
	}
	onReserved := all.DeepCopy()
	onReserved.Devices.DeviceLists = slices.DeleteFunc(onReserved.Devices.DeviceLists, func(d *policy.DeviceListsScore) bool {
		return !slices.ContainsFunc(reserved, func(r reservedDevice) bool {
			return matchesDevice(d.Device, nvidia.NvidiaGPUDevice, r.UUID)
		})
	})
	for _, candidate := range []*NodeUsage{onReserved, all} {
		if result := s.scoreNode(nodeID, candidate, requests, pod, "", nil, weights); result.score != nil {
			return device.CollapseInitContainerUsage(pod, result.score.Devices)
		}
	}
	return nil
}

// waitingOwners returns the live pods that wait for NVIDIA GPUs, the only ones
// reserved, and that one of reservations is for, in a fixed order.
func (s *Scheduler) waitingOwners(reservations []*gpuReservation) []*corev1.Pod {
	if s.podLister == nil {
		return nil
	}
	pods, err := s.podLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list the pods of GPU reservations")
		return nil
	}
	pods = slices.DeleteFunc(slices.Clone(pods), func(pod *corev1.Pod) bool {
		if pod.Spec.NodeName != "" || util.IsPodInTerminatedState(pod) || util.IsPodTerminating(pod) ||
			!slices.ContainsFunc(reservations, func(r *gpuReservation) bool { return r.owns(pod) }) {
			return true
		}
		_, allocated := s.podManager.GetPod(pod)
		_, types := requestedDeviceTypes(pod)
		return allocated || !types[nvidia.NvidiaGPUDevice]
	})
	slices.SortFunc(pods, func(a, b *corev1.Pod) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return pods
}

// matchReservations gives as many reservations as possible a pod of their own.
// candidates lists the pods of each reservation, the result holds the
// reservation of each pod, or -1.
func matchReservations(candidates [][]int, pods int) []int {
	matched := slices.Repeat([]int{-1}, pods)
	var assign func(i int, seen []bool) bool
	assign = func(i int, seen []bool) bool {
		for _, j := range candidates[i] {
			if seen[j] {
				continue
			}
			seen[j] = true
			if matched[j] < 0 || assign(matched[j], seen) {
				matched[j] = i
				return true
			}
		}
		return false
	}
	for i := range candidates {
		assign(i, make([]bool, pods))
	}
	return matched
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

func without(podsInfo []*device.PodInfo, gone map[k8stypes.UID]struct{}) []*device.PodInfo {
	return slices.DeleteFunc(slices.Clone(podsInfo), func(pi *device.PodInfo) bool {
		_, ok := gone[pi.UID]
		return ok
	})
}

// syncReservations writes the phase of every reservation that changed. Only
// the leader does, once it has registered the devices of the nodes: without
// them nothing fits, and Released is final.
func (s *Scheduler) syncReservations() {
	// Every replica records deletions, so every replica forgets them.
	s.deletedOwners.prune(time.Now())
	if !s.leaderManager.IsLeader() || !s.synced.Load() {
		return
	}
	// Before allocLock, because it may read the API server.
	s.recordOwnersGone(s.activeReservations())
	s.allocLock.Lock()
	changed := map[*gpuReservation]gpuReservationStatus{}
	var counted []*gpuReservation
	podsInfo := s.podManager.ListPodsInfo()
	for _, r := range s.activeReservations() {
		if reason := s.reservationOver(r, podsInfo); reason != "" {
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
		s.recordReservationPhaseEvent(r, status)
	}
}

// recordOwnersGone records as deleted the podUID owners that neither the pod
// cache nor the API server has. A pod deleted while no scheduler ran, during an
// upgrade or after a crash, leaves no delete event, and its reservation would
// hold the GPUs until the TTL. The API server is read only for an owner the
// cache misses, once per namespace. The owner existed before its reservation,
// so a missing UID means the pod is gone. A failed read is tried again on the
// next run.
func (s *Scheduler) recordOwnersGone(reservations []*gpuReservation) {
	if s.podLister == nil || s.kubeClient == nil {
		return
	}
	live := map[string]map[k8stypes.UID]struct{}{}
	for _, r := range reservations {
		owner := r.Spec.PodUID
		if owner == "" || s.deletedOwners.has(owner) || r.expired() {
			continue
		}
		cached, err := s.podLister.Pods(r.Namespace).List(labels.Everything())
		if err != nil || slices.ContainsFunc(cached, func(pod *corev1.Pod) bool { return pod.UID == owner }) {
			continue
		}
		uids, read := live[r.Namespace]
		if !read {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			pods, err := s.kubeClient.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{})
			cancel()
			if err != nil {
				klog.V(4).InfoS("Failed to look up the owner of a GPU reservation", "reservation", klog.KRef(r.Namespace, r.Name), "err", err)
				continue
			}
			uids = make(map[k8stypes.UID]struct{}, len(pods.Items))
			for i := range pods.Items {
				uids[pods.Items[i].UID] = struct{}{}
			}
			live[r.Namespace] = uids
		}
		if _, exists := uids[owner]; !exists {
			klog.InfoS("The owner of a GPU reservation is gone", "reservation", klog.KRef(r.Namespace, r.Name), "podUID", owner)
			s.deletedOwners.add(owner, time.Now())
		}
	}
}

// ownerDeleted reports whether the pod that the reservation names is gone.
func (s *Scheduler) ownerDeleted(r *gpuReservation) bool {
	return r.Spec.PodUID != "" && s.deletedOwners.has(r.Spec.PodUID)
}

// reservationOver returns why the reservation is not needed any more, or "".
func (s *Scheduler) reservationOver(r *gpuReservation, podsInfo []*device.PodInfo) string {
	if r.expired() {
		return "the time limit has passed"
	}
	if s.ownerDeleted(r) {
		return fmt.Sprintf("pod %s was deleted", r.Spec.PodUID)
	}
	if err := r.selectorError(); err != nil {
		return fmt.Sprintf("the podSelector selects no pod: %v", err)
	}
	pods, err := s.podLister.Pods(r.Namespace).List(labels.Everything())
	if err != nil {
		return ""
	}
	for _, pod := range pods {
		if pod.Spec.NodeName == "" || !r.owns(pod) {
			continue
		}
		if r.Spec.PodUID != "" {
			return fmt.Sprintf("pod %s runs on node %s", pod.Name, pod.Spec.NodeName)
		}
		if pod.Spec.NodeName != r.Spec.NodeName {
			continue
		}
		var devs device.PodDevices
		if idx := slices.IndexFunc(podsInfo, func(pi *device.PodInfo) bool { return pi.UID == pod.UID }); idx >= 0 {
			devs = podsInfo[idx].Devices
		} else if decoded, err := device.DecodePodDevices(device.SupportDevices, pod.Annotations); err == nil {
			devs = decoded
		}
		if r.usesReservedDevices(pod.Spec.NodeName, devs) {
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
	own := r.claim()
	entries = append(entries, claimEntries([]gpuClaim{own}, nil)...)
	gone := map[k8stypes.UID]struct{}{}
	for _, uid := range r.Spec.TakesOver {
		gone[uid] = struct{}{}
	}
	// Another reservation may take over the same pods, their share is there once.
	staying := without(podsInfo, gone)
	all := s.podManager.ListPodsInfo()
	beside := []*gpuReservation{r}
	var others []gpuClaim
	for _, other := range counted {
		if !other.consumed(all) {
			others = append(others, other.claim())
			beside = append(beside, other)
		}
	}
	entries = append(entries, claimEntries(others, staying)...)
	entries = append(entries, s.nominatedBeside(own.Pod, beside)...)
	usage, _, failed, err := s.nodesUsageFrom(&nodes, own.Pod, entries, gone)
	if err != nil {
		return err.Error()
	}
	node, ok := (*usage)[r.Spec.NodeName]
	if !ok {
		return fmt.Sprintf("node %s: %s", r.Spec.NodeName, failed[r.Spec.NodeName])
	}
	var cordoned map[string]struct{}
	if liveNode := s.currentNode(r.Spec.NodeName, node.Node); liveNode != nil {
		cordoned = common.CordonedDevices(liveNode.Annotations)
	}
	for _, want := range r.Spec.Devices {
		i := slices.IndexFunc(node.Devices.DeviceLists, func(d *policy.DeviceListsScore) bool {
			return matchesDevice(d.Device, nvidia.NvidiaGPUDevice, want.UUID)
		})
		if i < 0 {
			return fmt.Sprintf("node %s has no NVIDIA GPU %s", r.Spec.NodeName, want.UUID)
		}
		d := node.Devices.DeviceLists[i].Device
		_, isCordoned := cordoned[want.UUID]
		switch {
		case d.Mode == nvidia.MigMode, d.Mode == nvidia.MpsMode:
			// Both need more than memory and cores to tell who fits.
			return fmt.Sprintf("GPU %s is in %s mode", want.UUID, d.Mode)
		case nvidia.UsesMPSV3Compute(d):
			// So does mps-v3: the pods next to the reservation are also matched
			// by compute strategy and SM partition, and it has neither.
			return fmt.Sprintf("GPU %s is in %s mode", want.UUID, nvidia.CgroupComputeMPSV3)
		case !d.Health:
			return fmt.Sprintf("GPU %s is not healthy", want.UUID)
		case isCordoned:
			return fmt.Sprintf("GPU %s is cordoned", want.UUID)
		case d.Usedmem > d.Totalmem, d.Used > d.Count, d.Usedcores > d.Totalcore,
			// As in Fit, all cores means no other pod on the GPU.
			want.Cores == d.Totalcore && d.Used > 1,
			want.Cores == 0 && d.Usedcores == d.Totalcore:
			return fmt.Sprintf("GPU %s has no room", want.UUID)
		}
	}
	return ""
}
