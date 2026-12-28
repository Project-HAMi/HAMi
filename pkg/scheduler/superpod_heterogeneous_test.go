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
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestSuperpodIndependentFitDoesNotChangeUsage(t *testing.T) {
	for _, initContainers := range []int{0, 2} {
		for _, full := range []bool{false, true} {
			usage := (*newBenchmarkNodes(1, 4))["node-0"]
			if full {
				for _, entry := range usage.Devices.DeviceLists {
					entry.Device.Used = entry.Device.Count
				}
			}
			before := usage.copyForScoring()
			node, nodeInfo := usage.Node.DeepCopy(), usage.NodeInfo.Node.DeepCopy()
			pod, requests := newBenchmarkPod(initContainers), newBenchmarkRequests(initContainers)
			s := &Scheduler{}
			want := s.scoreNode("node-0", usage.copyForScoring(), requests, pod.DeepCopy(), "binpack", nil, util.DefaultDeviceScoringWeights())
			got := s.scoreNodeWithUsage("node-0", usage, requests, pod.DeepCopy(), "binpack", nil, util.DefaultDeviceScoringWeights(), false)
			if (want.score != nil) == full {
				t.Fatalf("init=%d full=%t: invalid fit fixture: %+v", initContainers, full, want)
			}
			if !reflect.DeepEqual(before.Devices, usage.Devices) || !reflect.DeepEqual(node, usage.Node) || !reflect.DeepEqual(nodeInfo, usage.NodeInfo.Node) {
				t.Fatalf("init=%d full=%t: fit check changed device usage", initContainers, full)
			}
			if (want.score == nil) != (got.score == nil) || want.reason != got.reason || !reflect.DeepEqual(want.err, got.err) ||
				want.score != nil && !reflect.DeepEqual(want.score.Devices, got.score.Devices) {
				t.Fatalf("init=%d full=%t: fit differs: want=%+v got=%+v", initContainers, full, want, got)
			}
		}
	}
}

func TestSuperpodHeterogeneousMemoryPlacement(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	labels := map[string]string{util.SuperPodIDLabel: "sp1"}
	gpuA, gpuB := makeGPUDeviceInfo("n1-gpu0", 0, 2), makeGPUDeviceInfo("n1-gpu1", 1, 2)
	gpuA.Devmem, gpuB.Devmem = 100, 1000
	n := makeNodeWithLabels("n1", labels)
	s.addNode("n1", &device.NodeInfo{ID: "n1", Node: n, Devices: map[string][]device.DeviceInfo{"NVIDIA": {gpuA, gpuB}}})
	existing := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "mixed-memory-regression", UID: "existing"}}
	s.podManager.AddPod(existing, "n1", device.PodDevices{"NVIDIA": {{{UUID: "n1-gpu0", Type: "NVIDIA", Usedmem: 25}, {UUID: "n1-gpu1", Type: "NVIDIA", Usedmem: 900}}}})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "mixed-memory-regression", UID: "worker", Labels: map[string]string{util.TaskIDLabel: "job"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "absolute", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}}, {Name: "percent", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem-percentage": resource.MustParse("50")}}}}}}
	ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	candidateNames := []string{"n1"}
	candidates, _, _, err := s.getNodesUsage(&candidateNames, pod)
	if err != nil {
		t.Fatal(err)
	}
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	score := s.scoreNode("n1", (*candidates)["n1"].DeepCopy(), requests, pod, "binpack", nil, util.DeviceScoringWeights{})
	if score.err != nil || score.score == nil {
		t.Fatalf("normal backend fit failed: %s %v", score.reason, score.err)
	}
	failed := map[string]string{}
	if err = s.applySuperpodFilter(ctx, pod, candidates, failed); err != nil {
		t.Fatal(err)
	}
	if _, ok := (*candidates)["n1"]; !ok {
		t.Fatalf("feasible node rejected: capacity=%v reason=%s", ctx.superpodCapacities, failed["n1"])
	}
}

func TestMixedSuperpodJointFitPreservesMPSCompatibility(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	node := makeNodeUsageWithPhysicalCount("n1", nil, 1, 10, 0)
	gpu := node.Devices.DeviceLists[0].Device
	gpu.Mode = nvidia.CgroupMode
	gpu.CustomInfo = map[string]any{
		nvidia.CgroupComputeModeKey: nvidia.CgroupComputeMPSV3,
		nvidia.MPSV3ComputeModeKey:  nvidia.MPSV3NamespaceCap,
		nvidia.MPSV3GeometryKey:     nvidia.MPSV3Geometry{SMs: 80, Chunk: 8},
	}
	makePod := func(name string, annotations map[string]string) (*corev1.Pod, device.PodDeviceRequests) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "mps", UID: types.UID(name), Annotations: annotations}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "gpu", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100"), "hami.io/gpucores": resource.MustParse("20"),
		}}}}}}
		reqs, err := device.Resourcereqs(pod)
		if err != nil {
			t.Fatal(err)
		}
		return pod, reqs
	}
	percentage, percentageReq := makePod("percentage", map[string]string{nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3NamespaceCap})
	static, staticReq := makePod("static", map[string]string{nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3NamespaceCap, nvidia.MPSV3SMCountAnnotation: "8"})
	members := []topologyGangMember{{pod: percentage, resourceReqs: percentageReq}, {pod: static, resourceReqs: staticReq}}
	for _, member := range members {
		result := s.scoreNode("n1", node.DeepCopy(), member.resourceReqs, member.pod, "binpack", nil, util.DeviceScoringWeights{})
		if result.err != nil || result.score == nil {
			t.Fatalf("fixture should fit each pod independently: %s %v", result.reason, result.err)
		}
	}
	if s.mixedSuperpodJointFits(map[string]*NodeUsage{"n1": node}, members, map[string][]int{"n1": {0, 1}}, 2) {
		t.Fatal("incompatible MPS provisioning modes were accepted on one GPU")
	}
}

func TestMixedSuperpodPlacementInitAndSidecar(t *testing.T) {
	resetSuperpodTestDevices(t)
	container := func(name, resourceName, amount string) corev1.Container {
		return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"hami.io/gpu": resource.MustParse("1"), corev1.ResourceName(resourceName): resource.MustParse(amount),
		}}}
	}
	absolute := container("absolute", "hami.io/gpumem", "100")
	percent := container("percent", "hami.io/gpumem-percentage", "50")
	sidecar := percent.DeepCopy()
	restartAlways := corev1.ContainerRestartPolicyAlways
	sidecar.RestartPolicy = &restartAlways
	for _, tc := range []struct {
		name string
		init []corev1.Container
		app  []corev1.Container
	}{
		{name: "application containers", app: []corev1.Container{absolute, percent}},
		{name: "sequential init", init: []corev1.Container{absolute}, app: []corev1.Container{percent}},
		{name: "sidecar", init: []corev1.Container{*sidecar}, app: []corev1.Container{absolute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			a, b := makeGPUDeviceInfo("a", 0, 2), makeGPUDeviceInfo("b", 1, 2)
			a.Devmem, b.Devmem = 100, 1000
			node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"})
			s.addNode("n1", &device.NodeInfo{ID: "n1", Node: node, Devices: map[string][]device.DeviceInfo{"NVIDIA": {a, b}}})
			existing := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "busy", Namespace: "busy", UID: "busy"}}
			s.podManager.AddPod(existing, "n1", device.PodDevices{"NVIDIA": {{{UUID: "a", Type: "NVIDIA", Usedmem: 25}, {UUID: "b", Type: "NVIDIA", Usedmem: 900}}}})
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "lifecycle", UID: "pod", Labels: map[string]string{util.TaskIDLabel: "task"}}, Spec: corev1.PodSpec{InitContainers: tc.init, Containers: tc.app}}
			names := []string{"n1"}
			nodes, _, _, err := s.getNodesUsage(&names, pod)
			if err != nil {
				t.Fatal(err)
			}
			before := (*nodes)["n1"].DeepCopy()
			ctx := &superpodContext{TaskID: "task", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
			if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
				t.Fatal(err)
			}
			if (*nodes)["n1"] == nil {
				t.Fatal("feasible lifecycle placement was rejected")
			}
			if !reflect.DeepEqual(before, (*nodes)["n1"]) {
				t.Fatal("placement simulation changed the input snapshot")
			}
		})
	}
}

func TestDifferentContainerDeviceRequests(t *testing.T) {
	base := device.ContainerDeviceRequest{Type: "NVIDIA", Nums: 1, Memreq: 100}
	for _, tc := range []struct {
		name     string
		requests device.PodDeviceRequests
		want     bool
	}{
		{"one GPU container", device.PodDeviceRequests{{"NVIDIA": base}, nil}, false},
		{"same amounts", device.PodDeviceRequests{{"NVIDIA": base}, {"NVIDIA": base}}, false},
		{"different memory", device.PodDeviceRequests{{"NVIDIA": base}, {"NVIDIA": {Type: "NVIDIA", Nums: 1, Memreq: 200}}}, true},
		{"percentage memory", device.PodDeviceRequests{{"NVIDIA": base}, {"NVIDIA": {Type: "NVIDIA", Nums: 1, MemPercentagereq: 50}}}, true},
		{"different cores", device.PodDeviceRequests{{"NVIDIA": base}, {"NVIDIA": {Type: "NVIDIA", Nums: 1, Memreq: 100, Coresreq: 20}}}, true},
		{"inactive requests ignored", device.PodDeviceRequests{{"NVIDIA": base, "AMD": {Type: "AMD"}}, {"NVIDIA": base, "MLU": {Type: "MLU", Nums: -1}}}, false},
		{"additional active vendor", device.PodDeviceRequests{{"NVIDIA": base, "AMD": {Type: "AMD"}}, {"NVIDIA": base, "AMD": {Type: "AMD", Nums: 1}}}, true},
		{"different active vendor", device.PodDeviceRequests{{"NVIDIA": base}, {"AMD": base}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := differentContainerDeviceRequests(tc.requests); got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMixedSuperpodPlacementHonorsWholeTaskAndReservations(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name        string
		taskShares  string
		reserved    string
		wantAllowed bool
	}{
		{name: "one pod fits", taskShares: "2", wantAllowed: true},
		{name: "whole task does not fit", taskShares: "4"},
		{name: "outstanding reservation consumes room", taskShares: "2", reserved: "2"},
		{name: "completed reservation leaves room", taskShares: "2", reserved: "1", wantAllowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("n1", map[string]string{util.SuperPodIDLabel: "sp"}, 3, 1)
			prior := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prior", Namespace: "old", UID: "prior", Labels: map[string]string{util.TaskIDLabel: "old"}}, Spec: corev1.PodSpec{NodeName: "n1"}}
			if tc.reserved != "" {
				prior.Annotations = map[string]string{util.SuperpodAdmittedTotalAnnotation: tc.reserved}
				s.podManager.AddPod(prior, "n1", device.PodDevices{"NVIDIA": {{{UUID: "n1-gpu0", Type: "NVIDIA", Usedmem: 10}}}})
				s.podLister = newTestPodLister(t, prior)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: "new", UID: "incoming", Labels: map[string]string{util.TaskIDLabel: "new", util.SuperpodTotalRequestLabel: tc.taskShares}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
				{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
			}}}
			names := []string{"n1"}
			nodes, _, _, err := s.getNodesUsage(&names, pod)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &superpodContext{TaskID: "new", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
			if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
				t.Fatal(err)
			}
			_, allowed := (*nodes)["n1"]
			if allowed != tc.wantAllowed {
				t.Fatalf("allowed=%t, want %t; capacities=%v", allowed, tc.wantAllowed, ctx.superpodCapacities)
			}
		})
	}
}

func TestMixedSuperpodPlacementAcrossNodes(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name      string
		cardsA    int
		cardsB    int
		wantNodes int
	}{
		{name: "one replica per node", cardsA: 2, cardsB: 2, wantNodes: 2},
		{name: "free cards cannot fit a second replica", cardsA: 3, cardsB: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("a", map[string]string{util.SuperPodIDLabel: "sp"}, tc.cardsA, 1)
			s.registerSuperpodNode("b", map[string]string{util.SuperPodIDLabel: "sp"}, tc.cardsB, 1)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "multi", UID: "pod", Labels: map[string]string{util.TaskIDLabel: "job", util.SuperpodTotalRequestLabel: "4"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
				{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
			}}}
			names := []string{"a", "b"}
			nodes, _, _, err := s.getNodesUsage(&names, pod)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
			if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
				t.Fatal(err)
			}
			if len(*nodes) != tc.wantNodes {
				t.Fatalf("got %d nodes, want %d", len(*nodes), tc.wantNodes)
			}
		})
	}
}

func TestMixedSuperpodPlacementKeepsAnchoredMismatchReason(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("a", map[string]string{util.SuperPodIDLabel: "sp"}, 2, 1)
	s.registerSuperpodNode("b", map[string]string{util.SuperPodIDLabel: "other"}, 2, 1)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "anchor", UID: "pod", Labels: map[string]string{util.TaskIDLabel: "job"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
		{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
	}}}
	names := []string{"a", "b"}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "job", TaskAnchored: true, Superpods: map[string]struct{}{"sp": {}}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	failed := map[string]string{}
	if err := s.applySuperpodFilter(ctx, pod, nodes, failed); err != nil {
		t.Fatal(err)
	}
	if (*nodes)["a"] == nil || (*nodes)["b"] != nil || failed["b"] != common.GenReason(map[string]int{common.SuperpodMismatch: 1}, 1) {
		t.Fatalf("anchored placement or failure reason changed: nodes=%v failed=%v", *nodes, failed)
	}
}

func TestMixedSuperpodPlacementWithGPUReservations(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name        string
		cards       int
		owner       string
		sibling     bool
		wantAllowed bool
	}{
		{name: "other task holds a GPU", cards: 2, owner: "other"},
		{name: "current pod owns the reservation", cards: 2, owner: "current", wantAllowed: true},
		{name: "reserved sibling counted once", cards: 4, owner: "sibling", sibling: true, wantAllowed: true},
		{name: "reserved sibling leaves too little", cards: 3, owner: "sibling", sibling: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("n1", map[string]string{util.SuperPodIDLabel: "sp"}, tc.cards, 1)
			makePod := func(name string) *corev1.Pod {
				return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name), Labels: map[string]string{util.TaskIDLabel: "job"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
					{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
				}}}
			}
			pod := makePod("current")
			if tc.sibling {
				pod.Labels[util.SuperpodTotalRequestLabel] = "4"
				s.podLister = newTestPodLister(t, pod, makePod("sibling"))
			}
			r := reserving("reservation", tc.owner, 100)
			r.Spec.NodeName = "n1"
			r.Spec.Devices[0].UUID = "n1-gpu0"
			r.Status.Phase = reservationHeld
			withReservations(t, s, r)
			names := []string{"n1"}
			nodes, _, _, err := s.getNodesUsage(&names, pod)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
			if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
				t.Fatal(err)
			}
			if _, allowed := (*nodes)["n1"]; allowed != tc.wantAllowed {
				t.Fatalf("allowed=%t, want %t; capacities=%v", allowed, tc.wantAllowed, ctx.superpodCapacities)
			}
		})
	}
}

func TestMixedSuperpodPlacementReportsSearchSizeLimit(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n1", map[string]string{util.SuperPodIDLabel: "sp"}, 2, 1)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "limit", UID: "pod", Labels: map[string]string{util.TaskIDLabel: "job", util.SuperpodTotalRequestLabel: "2050"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
		{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
	}}}
	names := []string{"n1"}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	err = s.applySuperpodFilter(ctx, pod, nodes, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "maximum is 1024") {
		t.Fatalf("expected an explicit search limit error, got %v", err)
	}
	if (*nodes)["n1"] == nil {
		t.Fatal("an inconclusive search must not classify the node as insufficient")
	}
}

func TestMixedSuperpodPlacementQuotaExcludesReservationStandIns(t *testing.T) {
	resetSuperpodTestDevices(t)
	quota := device.NewQuotaManager()
	quota.Reset()
	t.Cleanup(quota.Reset)
	quota.AddQuota(&corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "limit", Namespace: "new"}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits.hami.io/gpumem": resource.MustParse("300")}}})
	s := newSuperpodTestScheduler()
	s.quotaManager = quota
	s.registerSuperpodNode("n1", map[string]string{util.SuperPodIDLabel: "sp"}, 5, 1)
	prior := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prior", Namespace: "old", UID: "prior", Labels: map[string]string{util.TaskIDLabel: "old"}, Annotations: map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}}, Spec: corev1.PodSpec{NodeName: "n1"}}
	s.podManager.AddPod(prior, "n1", device.PodDevices{"NVIDIA": {{{UUID: "n1-gpu0", Type: "NVIDIA", Usedmem: 10}}}})
	s.podLister = newTestPodLister(t, prior)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: "new", UID: "incoming", Labels: map[string]string{util.TaskIDLabel: "new"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
		{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
	}}}
	if quota.FitQuotaForPod(pod, 301, 0, "NVIDIA") {
		t.Fatal("quota fixture does not enforce its 300 MiB limit")
	}
	names := []string{"n1"}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "new", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := (*nodes)["n1"]; !ok {
		t.Fatal("other task's reservation was charged against incoming task quota")
	}
	if !quota.FitQuotaForPod(pod, 300, 0, "NVIDIA") {
		t.Fatal("placement simulation changed live quota usage")
	}

	// Two actual replicas exceed the quota even though the cards have room.
	s.podManager.DelPod(prior)
	s.podLister = newTestPodLister(t)
	pod.Labels[util.SuperpodTotalRequestLabel] = "4"
	nodes, _, _, err = s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx = &superpodContext{TaskID: "new", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := (*nodes)["n1"]; ok {
		t.Fatal("two task replicas were accepted over their shared quota")
	}
}

func TestMixedSuperpodQuotaStandInOnEarlierNode(t *testing.T) {
	resetSuperpodTestDevices(t)
	quota := device.NewQuotaManager()
	quota.Reset()
	t.Cleanup(quota.Reset)
	quota.AddQuota(&corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "limit", Namespace: "quota"}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits.hami.io/gpumem": resource.MustParse("300")}}})
	s := newSuperpodTestScheduler()
	s.quotaManager = quota
	s.registerSuperpodNode("a", map[string]string{util.SuperPodIDLabel: "sp"}, 2, 1)
	s.registerSuperpodNode("b", map[string]string{util.SuperPodIDLabel: "sp"}, 2, 1)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "real", Namespace: "quota", UID: "real"}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "one", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
		{Name: "two", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
	}}}
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	standIn := pod.DeepCopy()
	standIn.Name, standIn.UID = "reservation", "reservation"
	names := []string{"a", "b"}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	members := []topologyGangMember{{pod: pod, resourceReqs: requests}, {pod: standIn, resourceReqs: requests}}
	if !s.mixedSuperpodJointFits(*nodes, members, map[string][]int{"a": {1}, "b": {0}}, 1) {
		t.Fatal("a reservation stand-in spent the incoming pod's quota")
	}
	if !quota.FitQuotaForPod(pod, 300, 0, "NVIDIA") {
		t.Fatal("simulation changed live quota")
	}
}

func TestSuperpodPlacementRankingAndHomogeneousFastPath(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name        string
		secondMem   string
		secondCards int
		wantSecond  bool
		validated   bool
	}{
		{name: "mixed keeps best estimate", secondMem: "200", secondCards: 4, validated: true},
		{name: "mixed keeps equal best estimates", secondMem: "200", secondCards: 2, wantSecond: true, validated: true},
		{name: "homogeneous keeps original path", secondMem: "100", secondCards: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("first", map[string]string{util.SuperPodIDLabel: "first"}, 2, 1)
			s.registerSuperpodNode("second", map[string]string{util.SuperPodIDLabel: "second"}, tc.secondCards, 1)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "rank", UID: "rank", Labels: map[string]string{util.TaskIDLabel: "rank"}, Annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String()}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "one", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
				{Name: "two", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse(tc.secondMem)}}},
			}}}
			names := []string{"first", "second"}
			nodes, _, _, err := s.getNodesUsage(&names, pod)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &superpodContext{TaskID: "rank", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
			if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
				t.Fatal(err)
			}
			if _, ok := (*nodes)["first"]; !ok {
				t.Fatal("best ranked SuperPod was rejected")
			}
			if _, ok := (*nodes)["second"]; ok != tc.wantSecond {
				t.Fatalf("second SuperPod allowed=%t, want %t; capacities=%v", ok, tc.wantSecond, ctx.superpodCapacities)
			}
			if (ctx.validatedNodes != nil) != tc.validated {
				t.Fatalf("validation ran=%t, want %t", ctx.validatedNodes != nil, tc.validated)
			}
		})
	}
}

func TestMixedSuperpodPlacementIncludesWaitingSibling(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	for _, tc := range []struct {
		name   string
		memory int64
	}{{"a-small", 1000}, {"b-large", 2000}} {
		node := makeNodeWithLabels(tc.name, map[string]string{util.SuperPodIDLabel: tc.name})
		gpu := makeGPUDeviceInfo(tc.name+"-gpu", 0, 4)
		gpu.Devmem = tc.memory
		s.addNode(tc.name, &device.NodeInfo{ID: tc.name, Node: node, Devices: map[string][]device.DeviceInfo{"NVIDIA": {gpu}}})
	}
	makePod := func(name, first, second string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "siblings", UID: types.UID(name), Labels: map[string]string{util.TaskIDLabel: "job", util.SuperpodTotalRequestLabel: "4"}, Annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String()}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "one", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse(first)}}},
			{Name: "two", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse(second)}}},
		}}}
	}
	task := makePod("current", "100", "200")
	sibling := makePod("sibling", "400", "400")
	s.podLister = newTestPodLister(t, task, sibling)
	names := []string{"a-small", "b-large"}
	nodes, _, _, err := s.getNodesUsage(&names, task)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	if err := s.applySuperpodFilter(ctx, task, nodes, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if (*nodes)["a-small"] != nil || (*nodes)["b-large"] == nil {
		t.Fatalf("expected only the node that fits both sibling requests, got %v", *nodes)
	}
}

func TestMixedSuperpodPlacementUsesAMDComputeUnits(t *testing.T) {
	backend := initAMDSuperpodTestDevices(t, true)
	node, info := amdSuperpodNode(t, backend, 1, 32, 2)
	s := newSuperpodTestScheduler()
	s.addNode(node.Name, info)
	pod := amdPod(map[string]string{"amd.com/gpu": "1", "amd.com/gpumem": "1000", "amd.com/gpucores": "1"})
	pod.Labels = map[string]string{util.TaskIDLabel: "amd"}
	second := amdPod(map[string]string{"amd.com/gpu": "1", "amd.com/gpumem": "1000", "amd.com/gpucores": "3"}).Spec.Containers[0]
	second.Name = "second"
	pod.Spec.Containers = append(pod.Spec.Containers, second)
	names := []string{node.Name}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "amd", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if (*nodes)[node.Name] == nil || ctx.validatedNodes == nil {
		t.Fatal("valid AMD compute-unit placement was rejected or not checked")
	}
}
