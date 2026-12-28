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
	"fmt"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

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

func TestSuperpodPlacementRanking(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name        string
		secondMem   string
		secondCards int
		wantSecond  bool
	}{
		{name: "mixed keeps best estimate", secondMem: "200", secondCards: 4},
		{name: "mixed keeps equal best estimates", secondMem: "200", secondCards: 2, wantSecond: true},
		{name: "homogeneous keeps best estimate", secondMem: "100", secondCards: 4},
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
			failed := map[string]string{}
			if err := s.applySuperpodFilter(ctx, pod, nodes, failed); err != nil {
				t.Fatal(err)
			}
			if _, ok := (*nodes)["first"]; !ok {
				t.Fatal("best ranked SuperPod was rejected")
			}
			if _, ok := (*nodes)["second"]; ok != tc.wantSecond {
				t.Fatalf("second SuperPod allowed=%t, want %t; capacities=%v", ok, tc.wantSecond, ctx.superpodCapacities)
			}
			if want := common.GenReason(map[string]int{common.SuperpodNotBestFit: 1}, 1); !tc.wantSecond && failed["second"] != want {
				t.Fatalf("second SuperPod refused with %q, want %q", failed["second"], want)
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
		gpu := makeGPUDeviceInfo(tc.name+"-gpu", 0, 8)
		gpu.Devmem = tc.memory
		s.addNode(tc.name, &device.NodeInfo{ID: tc.name, Node: node, Devices: map[string][]device.DeviceInfo{"NVIDIA": {gpu}}})
	}
	makePod := func(name, first, second string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "siblings", UID: types.UID(name), Labels: map[string]string{util.TaskIDLabel: "job", util.SuperpodTotalRequestLabel: "6"}, Annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String()}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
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
	if (*nodes)[node.Name] == nil {
		t.Fatal("valid AMD compute-unit placement was rejected")
	}
}

func TestMixedSuperpodPlacementPassesDoNotGrowWithSuperpods(t *testing.T) {
	resetSuperpodTestDevices(t)
	lists := func(superpods int) int {
		s := newSuperpodTestScheduler()
		names := make([]string, superpods)
		for i := range names {
			names[i] = fmt.Sprintf("n%d", i)
			s.registerSuperpodNode(names[i], map[string]string{util.SuperPodIDLabel: names[i]}, 2*(i+1), 1)
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "passes", UID: "pod", Labels: map[string]string{util.TaskIDLabel: "job", util.SuperpodTotalRequestLabel: "100"}, Annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicyBinpack.String()}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "one", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
			{Name: "two", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
		}}}
		lister := &countingPodLister{PodLister: newTestPodLister(t, pod)}
		s.podLister = lister
		nodes, _, _, err := s.getNodesUsage(&names, pod)
		if err != nil {
			t.Fatal(err)
		}
		lister.lists = 0
		ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
		if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		if len(*nodes) != 0 {
			t.Fatalf("no SuperPod fits the task, got %v", *nodes)
		}
		return lister.lists
	}
	if few, many := lists(3), lists(9); few == 0 || many != few {
		t.Fatalf("pods listed %d times for 3 SuperPods and %d times for 9", few, many)
	}
}

// mixedTaskPod returns a pod with one container per resource list.
func mixedTaskPod(name, total string, containers ...corev1.ResourceList) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "mixed", UID: types.UID(name), Labels: map[string]string{util.TaskIDLabel: "job", util.SuperpodTotalRequestLabel: total}}}
	for i, limits := range containers {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: fmt.Sprintf("c%d", i), Resources: corev1.ResourceRequirements{Limits: limits}})
	}
	return pod
}

func gpuLimits(memory string) corev1.ResourceList {
	return corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse(memory)}
}

// mixedNodesLeft returns how many nodes the superpod filter keeps for pod.
func mixedNodesLeft(t *testing.T, s *Scheduler, pod *corev1.Pod, names ...string) int {
	t.Helper()
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	if err := s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	return len(*nodes)
}

func TestMixedSuperpodPlacementLeavesRoomForAnotherTask(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("n1", map[string]string{util.SuperPodIDLabel: "sp"}, 8, 10)
	prior := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prior", Namespace: "old", UID: "prior", Labels: map[string]string{util.TaskIDLabel: "old"}, Annotations: map[string]string{util.SuperpodAdmittedTotalAnnotation: "2"}}, Spec: corev1.PodSpec{NodeName: "n1"}}
	s.podManager.AddPod(prior, "n1", device.PodDevices{"NVIDIA": {{{UUID: "n1-gpu0", Type: "NVIDIA", Usedmem: 10}}}})
	pod := mixedTaskPod("current", "4", gpuLimits("100"), gpuLimits("200"))
	s.podLister = newTestPodLister(t, prior, pod, mixedTaskPod("sibling", "4", gpuLimits("300"), gpuLimits("400")))
	if mixedNodesLeft(t, s, pod, "n1") != 1 {
		t.Fatal("the node has room for the task and for the outstanding pod of the other task")
	}
}

func TestMixedSuperpodPlacementNeedsRoomForPodsNotCreatedYet(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name   string
		second int64
		want   int
	}{{"one node fits the current pod", 250, 0}, {"two nodes fit the current pod", 300, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			names := []string{"a", "b", "c"}
			for i, memory := range []int64{250, tc.second, 300} {
				gpu := makeGPUDeviceInfo(names[i]+"-gpu", 0, 8)
				gpu.Devmem = memory
				s.addNode(names[i], &device.NodeInfo{ID: names[i], Node: makeNodeWithLabels(names[i], map[string]string{util.SuperPodIDLabel: "sp"}), Devices: map[string][]device.DeviceInfo{"NVIDIA": {gpu}}})
			}
			// Two copies of the current pod and one sibling.
			pod := mixedTaskPod("current", "6", gpuLimits("100"), gpuLimits("200"))
			s.podLister = newTestPodLister(t, pod, mixedTaskPod("sibling", "6", gpuLimits("10"), gpuLimits("10")))
			if left := mixedNodesLeft(t, s, pod, names...); left != tc.want {
				t.Fatalf("%d nodes left, want %d", left, tc.want)
			}
		})
	}
}

func TestMixedSuperpodPlacementWithTwoVendors(t *testing.T) {
	if err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem", ResourceMemoryPercentageName: "hami.io/gpumem-percentage", ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1},
		AMDGPUConfig: amd.AMDConfig{ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem", ResourceMemoryPercentageName: "amd.com/gpumem-percentage", ResourceCoreName: "amd.com/gpucores", ComputeSharing: true},
	}); err != nil {
		t.Fatal(err)
	}
	amdLimits := func(memory string) corev1.ResourceList {
		return corev1.ResourceList{"amd.com/gpu": resource.MustParse("1"), "amd.com/gpumem": resource.MustParse(memory), "amd.com/gpucores": resource.MustParse("2")}
	}
	pod := mixedTaskPod("current", "4", gpuLimits("100"), amdLimits("1000"))
	nvidiaOnly := mixedTaskPod("sibling", "4", gpuLimits("100"), gpuLimits("100"))
	node, info := amdSuperpodNode(t, device.GetDevices()[amd.AMDDevice], 1, 32, 2)
	info.Devices["NVIDIA"] = []device.DeviceInfo{makeGPUDeviceInfo("nvidia-gpu", 0, 10)}
	s := newSuperpodTestScheduler()
	s.addNode(node.Name, info)
	s.podLister = newTestPodLister(t, pod, nvidiaOnly)
	if mixedNodesLeft(t, s, pod, node.Name) != 1 {
		t.Fatal("the node fits the pod and its sibling that needs no AMD card")
	}

	// Only one of the two pods that need the AMD card fits.
	info.Devices["NVIDIA"][0].Count = 1
	s = newSuperpodTestScheduler()
	s.addNode(node.Name, info)
	s.registerSuperpodNode("b", map[string]string{util.SuperPodIDLabel: "sp"}, 1, 1)
	s.registerSuperpodNode("c", map[string]string{util.SuperPodIDLabel: "sp"}, 1, 1)
	pod = mixedTaskPod("current", "6", gpuLimits("100"), amdLimits("16000"))
	nvidiaOnly = mixedTaskPod("sibling", "6", gpuLimits("100"))
	s.podLister = newTestPodLister(t, pod, nvidiaOnly, mixedTaskPod("second", "6", gpuLimits("200"), amdLimits("16000")))
	if left := mixedNodesLeft(t, s, pod, node.Name, "b", "c"); left != 0 {
		t.Fatalf("%d nodes left for two pods that need the same AMD card", left)
	}
}

// remoteRequestDevices reads the same limits as requests for a remote GPU.
type remoteRequestDevices struct{ noFitDevices }

func (d remoteRequestDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	request, err := d.noFitDevices.GenerateResourceRequests(ctr)
	request.Type = remotegpu.RemoteGPUDevice
	return request, err
}

// siblingRemoteDevices sees a remote request only for the memory of the sibling.
type siblingRemoteDevices struct{ device.Devices }

func (d siblingRemoteDevices) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	if ctr.Resources.Limits.Name("hami.io/gpumem", resource.DecimalSI).Value() != 300 {
		return device.ContainerDeviceRequest{}, nil
	}
	return d.Devices.GenerateResourceRequests(ctr)
}

func TestMixedSuperpodPlacementDoesNotCallRemoteGPUFit(t *testing.T) {
	resetSuperpodTestDevices(t)
	device.DevicesMap[remotegpu.RemoteGPUDevice] = remoteRequestDevices{noFitDevices{device.DevicesMap[nvidia.NvidiaGPUDevice], t}}
	s := newSuperpodTestScheduler()
	gpu := makeGPUDeviceInfo("gpu", 0, 10)
	remote := makeGPUDeviceInfo("server/gpu", 0, 10)
	remote.Type, remote.DeviceVendor = remotegpu.RemoteGPUDevice, remotegpu.RemoteGPUDevice
	s.addNode("n1", &device.NodeInfo{ID: "n1", Node: makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"}), Devices: map[string][]device.DeviceInfo{"NVIDIA": {gpu}, remotegpu.RemoteGPUDevice: {remote}}})
	pod := mixedTaskPod("current", "2", gpuLimits("100"), gpuLimits("200"))
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	if podDeviceDemands(pod, requests)[remotegpu.RemoteGPUDevice].slots == 0 {
		t.Fatalf("the pod has to request a remote GPU, got %v", requests)
	}
	mixedNodesLeft(t, s, pod, "n1")

	// The same holds when only a waiting sibling requests a remote GPU.
	device.DevicesMap[remotegpu.RemoteGPUDevice] = siblingRemoteDevices{device.DevicesMap[remotegpu.RemoteGPUDevice]}
	s.podLister = newTestPodLister(t, pod, mixedTaskPod("remote", "2", gpuLimits("300")))
	mixedNodesLeft(t, s, pod, "n1")
}
