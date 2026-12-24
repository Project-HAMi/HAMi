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
	"github.com/Project-HAMi/HAMi/pkg/util"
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

// entry returns a pod cache entry that holds the devices of the reservation,
// less what the pods it takes over still use of them.
func (r *gpuReservation) entry(podsInfo []*device.PodInfo) *device.PodInfo {
	var held device.ContainerDevices
	for _, d := range r.Spec.Devices {
		memory, cores := d.MemoryMiB, d.Cores
		for _, pi := range podsInfo {
			if pi.NodeID != r.Spec.NodeName || !slices.Contains(r.Spec.TakesOver, pi.UID) {
				continue
			}
			for _, ctr := range pi.Devices[nvidia.NvidiaGPUDevice] {
				for _, used := range ctr {
					if used.UUID == d.UUID {
						memory, cores = memory-used.Usedmem, cores-used.Usedcores
					}
				}
			}
		}
		held = append(held, device.ContainerDevice{
			UUID: d.UUID, Type: nvidia.NvidiaGPUDevice, Usedmem: max(memory, 0), Usedcores: max(cores, 0),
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

// reservationsAgainst returns the reservations that count for task next to
// podsInfo. The members of a gang are no exception: their reservations keep each
// other out.
func (s *Scheduler) reservationsAgainst(task *corev1.Pod, podsInfo []*device.PodInfo) []*gpuReservation {
	active := s.activeReservations()
	if len(active) == 0 {
		return nil
	}
	return slices.DeleteFunc(active, func(r *gpuReservation) bool {
		return r.expired() || r.owns(task) || r.consumed(podsInfo)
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
	var held []*device.PodInfo
	staying := without(podsInfo, gone)
	for _, r := range reservations {
		held = append(held, r.entry(staying))
	}
	return held
}

// expectReservationOwners returns pod cache entries for the reservations against
// task, and those of them that stand for a task pod in place of its reservation:
// the pods that wait for the devices and fit there, as Filter would place them.
func (s *Scheduler) expectReservationOwners(task *corev1.Pod, requests device.PodDeviceRequests, podsInfo []*device.PodInfo) (entries, owners []*device.PodInfo) {
	reservations := s.reservationsAgainst(task, podsInfo)
	if len(reservations) == 0 {
		return nil, nil
	}
	holds := make([]*device.PodInfo, len(reservations))
	for i, r := range reservations {
		holds[i] = r.entry(podsInfo)
	}
	// usage returns the node of reservation i for pod, without what i holds.
	usage := func(pod *corev1.Pod, i int, gone map[k8stypes.UID]struct{}) *NodeUsage {
		nodes := []string{reservations[i].Spec.NodeName}
		counted := slices.Concat(podsInfo, owners, holds[:i], holds[i+1:])
		usage, _, _, err := s.nodesUsageFrom(&nodes, pod, counted, gone)
		if err != nil {
			return nil
		}
		return (*usage)[nodes[0]]
	}
	place := func(i int, pod *corev1.Pod) device.PodDevices {
		gone := map[k8stypes.UID]struct{}{}
		for _, uid := range reservations[i].Spec.TakesOver {
			gone[uid] = struct{}{}
		}
		node := usage(pod, i, gone)
		podRequests, err := device.Resourcereqs(pod)
		if node == nil || err != nil {
			return nil
		}
		weights, err := util.GetDeviceScoringWeightsByPod(pod)
		if err != nil {
			return nil
		}
		node.Devices.DeviceLists = slices.DeleteFunc(node.Devices.DeviceLists, func(d *policy.DeviceListsScore) bool {
			return !slices.ContainsFunc(reservations[i].Spec.Devices, func(reserved reservedDevice) bool {
				return matchesDevice(d.Device, nvidia.NvidiaGPUDevice, reserved.UUID)
			})
		})
		result := s.scoreNode(reservations[i].Spec.NodeName, node, podRequests, pod, "", nil, weights)
		if result.score == nil {
			return nil
		}
		return device.CollapseInitContainerUsage(pod, result.score.Devices)
	}

	pods := s.waitingTaskPods()
	candidates := make([][]int, len(reservations))
	for i, r := range reservations {
		for j, pod := range pods {
			if r.owns(pod) && place(i, pod) != nil {
				candidates[i] = append(candidates[i], j)
			}
		}
	}
	expected, served := make([]bool, len(pods)), make([]bool, len(reservations))
	for j, i := range matchReservations(candidates, len(pods)) {
		if i < 0 {
			continue
		}
		// An earlier pod can have taken the room next to the reservation.
		if devices := place(i, pods[j]); devices != nil {
			expected[j], served[i] = true, true
			owner := &device.PodInfo{Pod: pods[j], NodeID: reservations[i].Spec.NodeName, Devices: devices}
			reservations[i].handOver(holds[i], devices)
			owners = append(owners, owner)
		}
	}

	// Where the pod does not fit, the reservation still costs task the room of a
	// pod or more. Let it stand for the pod then, instead of counting both.
	for i, r := range reservations {
		if served[i] {
			continue
		}
		j := -1
		for k, pod := range pods {
			if !expected[k] && r.owns(pod) && !sameSuperpodTask(pod, task) {
				j = k
				break
			}
		}
		if j < 0 {
			continue
		}
		free := usage(task, i, nil)
		if free == nil {
			continue
		}
		limits, err := s.hostResourceFitLimits(task, map[string]*NodeUsage{r.Spec.NodeName: free}, owners...)
		if err != nil {
			continue
		}
		limit := limits[r.Spec.NodeName]
		before := s.countFittingPods(free, task, requests, limit)
		chargeHeld(free, holds[i])
		if s.countFittingPods(free, task, requests, limit) < before {
			expected[j] = true
			holds[i].Pod = pods[j]
		}
	}
	return slices.Concat(owners, holds), owners
}

// handOver leaves in held the devices that the owner did not get, and takes off
// devices what the pods that the reservation takes over still use of them.
func (r *gpuReservation) handOver(held *device.PodInfo, devices device.PodDevices) {
	rows := held.Devices[nvidia.NvidiaGPUDevice]
	var unused device.ContainerDevices
	for i, left := range rows[0] {
		inUse, inUseCores := r.Spec.Devices[i].MemoryMiB-left.Usedmem, r.Spec.Devices[i].Cores-left.Usedcores
		got := false
		for _, containers := range devices[nvidia.NvidiaGPUDevice] {
			for k := range containers {
				if d := &containers[k]; d.UUID == left.UUID {
					got = true
					memory, cores := min(inUse, d.Usedmem), min(inUseCores, d.Usedcores)
					d.Usedmem, d.Usedcores = d.Usedmem-memory, d.Usedcores-cores
					inUse, inUseCores = inUse-memory, inUseCores-cores
				}
			}
		}
		if !got {
			unused = append(unused, left)
		}
	}
	rows[0] = unused
}

// chargeHeld adds what held holds to node.
func chargeHeld(node *NodeUsage, held *device.PodInfo) {
	for _, d := range held.Devices[nvidia.NvidiaGPUDevice][0] {
		for _, entry := range node.Devices.DeviceLists {
			if matchesDevice(entry.Device, nvidia.NvidiaGPUDevice, d.UUID) {
				entry.Device.Used++
				entry.Device.Usedmem += d.Usedmem
				entry.Device.Usedcores += d.Usedcores
			}
		}
	}
}

// waitingTaskPods returns the live task pods without devices in a fixed order.
func (s *Scheduler) waitingTaskPods() []*corev1.Pod {
	if s.podLister == nil {
		return nil
	}
	pods, err := s.podLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list the pods of GPU reservations")
		return nil
	}
	pods = slices.DeleteFunc(slices.Clone(pods), func(pod *corev1.Pod) bool {
		_, allocated := s.podManager.GetPod(pod)
		return allocated || pod.Labels[util.TaskIDLabel] == "" || util.IsPodInTerminatedState(pod) || util.IsPodTerminating(pod)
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
	staying := without(podsInfo, gone)
	all := s.podManager.ListPodsInfo()
	beside := []*gpuReservation{r}
	for _, other := range counted {
		if !other.consumed(all) {
			entries = append(entries, other.entry(staying))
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
