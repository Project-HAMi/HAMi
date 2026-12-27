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
	"maps"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

const (
	typeA100 = "NVIDIA A100-SXM4-80GB"
	typeH100 = "NVIDIA H100 80GB HBM3"
)

// Each of the 4 pods needs a whole H100. The small superpod has 4 GPUs, but not
// 4 H100s, so the task has to go to the large one.
func TestFilterSuperpodCountsOnlySelectedGPUs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		small       []string
		annotations map[string]string
	}{
		{"other card type", []string{typeA100, typeA100, typeA100, typeA100}, map[string]string{nvidia.GPUInUse: "H100"}},
		{"excluded card type", []string{typeA100, typeA100, typeA100, typeA100}, map[string]string{nvidia.GPUNoUse: "A100"}},
		{"half the cards match", []string{typeA100, typeA100, typeH100, typeH100}, map[string]string{nvidia.GPUInUse: "H100"}},
		{"excluded UUIDs", []string{typeH100, typeH100, typeH100, typeH100}, map[string]string{nvidia.GPUNoUseUUID: "GPU-small-0,GPU-small-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetSuperpodTestDevices(t)
			pods := make([]*corev1.Pod, 4)
			for i := range pods {
				pods[i] = makeGPUPod(fmt.Sprintf("worker-%d", i), "superpod-card-type", "task", 1)
				pods[i].Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(100, resource.DecimalSI)
				pods[i].Labels[util.TaskIDLabel] = "task"
				pods[i].Labels[util.SuperpodTotalRequestLabel] = "4"
				pods[i].Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
				maps.Copy(pods[i].Annotations, tc.annotations)
			}
			s := schedulerWithPods(t, pods...)
			t.Cleanup(s.Stop)
			previousClient := client.KubeClient
			client.KubeClient = s.kubeClient
			t.Cleanup(func() { client.KubeClient = previousClient })
			s.superpodInformersSynced = true

			var nodes []*corev1.Node
			for name, types := range map[string][]string{"small": tc.small, "large": {typeH100, typeH100, typeH100, typeH100, typeH100}} {
				node := makeNodeWithLabels(name, map[string]string{util.SuperPodIDLabel: name + "-sp"})
				infos := make([]device.DeviceInfo, len(types))
				for i, cardType := range types {
					infos[i] = makeGPUDeviceInfo(fmt.Sprintf("GPU-%s-%d", name, i), uint(i), 10)
					infos[i].Type = cardType
				}
				s.addNode(name, &device.NodeInfo{ID: name, Node: node, Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: infos}})
				nodes = append(nodes, node)
			}
			s.nodeLister = newTestNodeLister(t, nodes...)

			names := []string{"small", "large"}
			for _, pod := range pods {
				result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
				assert.NilError(t, err)
				assert.Assert(t, result.NodeNames != nil, "%s was not scheduled: %v", pod.Name, result.FailedNodes)
				assert.DeepEqual(t, *result.NodeNames, []string{"large"})
			}
		})
	}
}

// The replicas of one task can want different cards. A pod without devices does
// not make the cards of the others count.
func TestSuperpodCapacityOfMixedCardTypes(t *testing.T) {
	resetSuperpodTestDevices(t)
	worker := func(name, cardType string) *corev1.Pod {
		pod := makeGPUPod(name, "default", "task", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(100, resource.DecimalSI)
		pod.Labels[util.TaskIDLabel] = "task"
		pod.Annotations = map[string]string{nvidia.GPUInUse: cardType}
		return pod
	}
	mutex := func(pod *corev1.Pod, containers int) *corev1.Pod {
		pod.Annotations[util.GPUSchedulerPolicyAnnotationKey] = "mutex"
		for len(pod.Spec.Containers) < containers {
			pod.Spec.Containers = append(pod.Spec.Containers, pod.Spec.Containers[0])
		}
		return pod
	}
	elsewhere := func(pod *corev1.Pod) *corev1.Pod {
		pod.Spec.NodeSelector = map[string]string{"gpu": "a100"}
		return pod
	}
	smaller := func(pod *corev1.Pod) *corev1.Pod {
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = *resource.NewQuantity(50, resource.DecimalSI)
		return pod
	}
	bigger := func(pod *corev1.Pod) *corev1.Pod {
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("1000000")
		return pod
	}
	launcher := worker("launcher", "")
	launcher.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
	bound := worker("bound", "A100")
	bound.Spec.NodeName = "n1"
	first := worker("first", "H100")

	mutexH100 := mutex(worker("first", "H100"), 1)
	mutexPair := mutex(worker("first", "H100"), 2)
	threeH100 := []string{typeH100, typeH100, typeH100, typeA100}

	for _, tc := range []struct {
		name     string
		first    *corev1.Pod
		siblings []*corev1.Pod
		cards    []string
		want     int64
	}{
		{"same card type", first, []*corev1.Pod{worker("second", "H100")}, nil, 2},
		{"other card type", first, []*corev1.Pod{worker("second", "A100")}, nil, 4},
		{"no devices", first, []*corev1.Pod{launcher}, nil, 2},
		{"already bound", first, []*corev1.Pod{bound}, nil, 2},
		{"same card type under mutex", mutexH100, []*corev1.Pod{mutex(worker("second", "H100"), 1)}, nil, 2},
		{"too few cards for the current pod's choice", worker("first", "H100"), []*corev1.Pod{worker("second", "H100"), worker("third", "H100"), worker("fourth", "A100")}, nil, 2},
		{"too few cards for a sibling's choice", first, []*corev1.Pod{worker("second", "A100"), worker("third", "A100")}, threeH100, 1},
		{"enough cards for each choice", first, []*corev1.Pod{worker("second", "H100"), worker("third", "H100"), worker("fourth", "A100")}, threeH100, 4},
		{"a sibling that needs other nodes", first, []*corev1.Pod{elsewhere(worker("second", "A100")), elsewhere(worker("third", "A100"))}, threeH100, 0},
		{"a bigger sibling under mutex", mutexH100, []*corev1.Pod{mutex(bigger(worker("second", "A100")), 1)}, nil, 0},
		{"smaller siblings", first, []*corev1.Pod{smaller(worker("second", "A100")), smaller(worker("third", "A100"))}, threeH100, 4},
		{"other card type under mutex", mutexH100, []*corev1.Pod{mutex(worker("second", "A100"), 1)}, nil, 4},
		{"a pod that does not fit frees its cards", mutexPair, []*corev1.Pod{mutex(worker("second", "H100,A100"), 2)}, threeH100, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.podLister = newTestPodLister(t, append(tc.siblings, tc.first)...)
			cards := tc.cards
			if cards == nil {
				cards = []string{typeH100, typeH100, typeA100, typeA100}
			}
			infos := make([]device.DeviceInfo, len(cards))
			for i, cardType := range cards {
				infos[i] = makeGPUDeviceInfo(fmt.Sprintf("GPU-%d", i), uint(i), 10)
				infos[i].Type = cardType
			}
			s.addNode("n1", &device.NodeInfo{
				ID: "n1", Node: makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"}),
				Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: infos},
			})
			capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp": {}}, tc.first)
			assert.NilError(t, err)
			assert.Equal(t, capacities["sp"], tc.want)
		})
	}
}

// Neither pod can use the node of the other, but the task fits.
func TestSuperpodCapacityOfSiblingsOnOtherNodes(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	pods := map[string]*corev1.Pod{}
	for name, cardType := range map[string]string{"h100": typeH100, "a100": typeA100} {
		info := makeGPUDeviceInfo("GPU-"+name, 0, 10)
		info.Type = cardType
		s.addNode(name, &device.NodeInfo{
			ID: name, Node: makeNodeWithLabels(name, map[string]string{util.SuperPodIDLabel: "sp", "gpu": name}),
			Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {info}},
		})
		pod := makeGPUPod(name, "default", "task", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = resource.MustParse("100")
		pod.Labels[util.TaskIDLabel] = "task"
		pod.Annotations = map[string]string{nvidia.GPUInUse: name}
		pod.Spec.NodeSelector = map[string]string{"gpu": name}
		pods[name] = pod
	}
	s.podLister = newTestPodLister(t, pods["h100"], pods["a100"])
	for name, pod := range pods {
		capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp": {}}, pod)
		assert.NilError(t, err)
		assert.Equal(t, capacities["sp"], int64(2), name)
	}
}

// The node of the four siblings refuses the current pod, but has cards for both
// of their choices.
func TestSuperpodCapacityAddsChoicesOnANodeTheCurrentPodCannotUse(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	for name, cards := range map[string][]string{"x": {typeH100, typeH100, typeA100, typeA100}, "y": {typeH100}} {
		infos := make([]device.DeviceInfo, len(cards))
		for i, cardType := range cards {
			infos[i] = makeGPUDeviceInfo(fmt.Sprintf("GPU-%s-%d", name, i), uint(i), 10)
			infos[i].Type = cardType
		}
		s.addNode(name, &device.NodeInfo{
			ID: name, Node: makeNodeWithLabels(name, map[string]string{util.SuperPodIDLabel: "sp", "pool": name}),
			Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: infos},
		})
	}
	worker := func(name, cardType, pool string) *corev1.Pod {
		pod := makeGPUPod(name, "default", "task", 1)
		pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = resource.MustParse("100")
		pod.Labels[util.TaskIDLabel] = "task"
		pod.Annotations = map[string]string{nvidia.GPUInUse: cardType}
		pod.Spec.NodeSelector = map[string]string{"pool": pool}
		return pod
	}
	current := worker("current", "H100", "y")
	s.podLister = newTestPodLister(t, current, worker("h100-0", "H100", "x"), worker("h100-1", "H100", "x"),
		worker("a100-0", "A100", "x"), worker("a100-1", "A100", "x"))
	capacities, err := s.collectSuperpodCapacities(map[string]struct{}{"sp": {}}, current)
	assert.NilError(t, err)
	assert.Equal(t, capacities["sp"], int64(5))
}

type countingPodLister struct {
	corelisters.PodLister
	lists int
}

func (l *countingPodLister) List(selector labels.Selector) ([]*corev1.Pod, error) {
	l.lists++
	return l.PodLister.List(selector)
}

// Reading all pods for each request made Filter slow for large tasks.
func TestSuperpodCapacityReadsThePodsOnce(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	s.addNode("n1", &device.NodeInfo{
		ID: "n1", Node: makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp"}),
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("GPU-0", 0, 10)}},
	})
	lists := func(count int) int {
		pods := make([]*corev1.Pod, count)
		for i := range pods {
			pods[i] = makeGPUPod(fmt.Sprintf("worker-%d", i), "default", "task", 1)
			pods[i].Labels[util.TaskIDLabel] = "task"
			pods[i].Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(int64(i+1), resource.DecimalSI)}
		}
		lister := &countingPodLister{PodLister: newTestPodLister(t, pods...)}
		s.podLister = lister
		_, err := s.collectSuperpodCapacities(map[string]struct{}{"sp": {}}, pods[0])
		assert.NilError(t, err)
		return lister.lists
	}
	assert.Equal(t, lists(10), lists(1))
}

// The estimate has to refuse the cards that Fit refuses by the pod's annotations.
func TestCountFittingPodsFollowsDeviceAnnotations(t *testing.T) {
	initPlacedRequestDevices(t)
	for _, tc := range []struct {
		name        string
		vendor      string
		resource    string
		annotations map[string]string
		want        bool
	}{
		{"no annotation", nvidia.NvidiaGPUDevice, "hami.io/gpu", nil, true},
		{"wanted type", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUInUse: "H100"}, true},
		{"other type", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUInUse: "A100"}, false},
		{"excluded type", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUNoUse: "H100"}, false},
		{"wanted UUID", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUUseUUID: "card-0"}, true},
		{"other UUID", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.GPUUseUUID: "card-1"}, false},
		{"other mode", nvidia.NvidiaGPUDevice, "hami.io/gpu", map[string]string{nvidia.AllocateMode: nvidia.MigMode}, false},
		{"Ascend", "Ascend910B", "huawei.com/Ascend910B", nil, true},
		{"Ascend wanted UUID", "Ascend910B", "huawei.com/Ascend910B", map[string]string{"hami.io/use-Ascend910B-uuid": "card-0"}, true},
		{"Ascend excluded UUID", "Ascend910B", "huawei.com/Ascend910B", map[string]string{"hami.io/no-use-Ascend910B-uuid": "card-0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cardType := tc.vendor
			if tc.vendor == nvidia.NvidiaGPUDevice {
				cardType = typeH100
			}
			card := &device.DeviceUsage{
				ID: "card-0", Type: cardType, DeviceVendor: tc.vendor, Mode: nvidia.HamiCoreMode,
				Count: 1, Totalmem: 65536, Totalcore: 100, Health: true,
			}
			node := makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{card})
			pod := podRequesting(tc.resource, "", tc.annotations)
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)

			fit, _, reason := device.GetDevices()[tc.vendor].Fit([]*device.DeviceUsage{card}, requests[0][tc.vendor], pod, node.NodeInfo, &device.PodDevices{})
			assert.Equal(t, fit, tc.want, reason)
			got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
			assert.Equal(t, got > 0, tc.want)
		})
	}
}

// Pods can have annotations of their own, such as the index of an Indexed Job.
// Checking the cards against each pod made the estimate slow for large tasks.
func TestWaitingSuperpodSiblingsKeepsOnePodPerChoice(t *testing.T) {
	resetSuperpodTestDevices(t)
	pods := make([]*corev1.Pod, 8)
	for i := range pods {
		pods[i] = makeGPUPod(fmt.Sprintf("worker-%d", i), "default", "task", 1)
		pods[i].Labels[util.TaskIDLabel] = "task"
		pods[i].Annotations = map[string]string{
			batchv1.JobCompletionIndexAnnotation: strconv.Itoa(i),
			"example.com/request-id":             strconv.Itoa(i),
			nvidia.GPUInUse:                      []string{"H100", "A100"}[i%2],
		}
	}
	s := newSuperpodTestScheduler()
	s.podLister = newTestPodLister(t, pods...)

	siblings, _, err := s.waitingSuperpodSiblings(pods[0])
	assert.NilError(t, err)
	assert.Equal(t, len(siblings), 1)
	assert.Equal(t, siblings[0].pod.Annotations[nvidia.GPUInUse], "A100")
}

// The task's total counts replicas that have no pod yet, so the cards they
// want count too.
func TestWaitingSuperpodSiblingsReadsReplicaSetTemplates(t *testing.T) {
	resetSuperpodTestDevices(t)
	first := makeGPUPod("h100-0", "default", "task", 1)
	first.Labels[util.TaskIDLabel] = "task"
	first.Annotations = map[string]string{nvidia.GPUInUse: "H100"}
	bound := makeGPUPod("bound-0", "default", "task", 1)
	bound.Labels[util.TaskIDLabel] = "task"
	bound.Spec.NodeName = "n1"
	replicas, controller := int32(1), true
	replicaSet := func(name, cardType string) *appsv1.ReplicaSet {
		template := makeGPUPod("", "", "task", 1)
		return &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name), Labels: map[string]string{util.TaskIDLabel: "task"}},
			Spec: appsv1.ReplicaSetSpec{Replicas: &replicas, Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{nvidia.GPUInUse: cardType}}, Spec: template.Spec,
			}},
		}
	}
	bound.OwnerReferences = []metav1.OwnerReference{{UID: "bound", Controller: &controller}}
	failed := makeGPUPod("failed-0", "default", "task", 1)
	failed.Labels[util.TaskIDLabel] = "task"
	failed.Annotations = map[string]string{nvidia.GPUInUse: "T4"}
	failed.OwnerReferences = []metav1.OwnerReference{{UID: "failed", Controller: &controller}}
	failed.Status.Phase = corev1.PodFailed
	leaving := failed.DeepCopy()
	leaving.Name, leaving.UID, leaving.Status.Phase = "leaving-0", "leaving-0-uid", corev1.PodPending
	leaving.OwnerReferences[0].UID = "leaving"
	leaving.DeletionTimestamp, leaving.Finalizers = &metav1.Time{Time: time.Now()}, []string{"test"}
	// The webhook adds the count to a pod that names only memory.
	memoryOnly := replicaSet("memory", "L40")
	delete(memoryOnly.Spec.Template.Spec.Containers[0].Resources.Limits, "hami.io/gpu")
	noGPU := replicaSet("no-gpu", "K80")
	noGPU.Spec.Template.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("0")

	refused := replicaSet("refused", "M60")
	refused.Spec.Template.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = resource.MustParse("101")

	s := newSuperpodTestScheduler()
	s.podLister = newTestPodLister(t, first, bound, failed, leaving)
	s.replicaSetLister, _, _ = newSuperpodTestListers(t, replicaSet("h100", "H100"), replicaSet("a100", "A100"), replicaSet("bound", "V100"),
		replicaSet("failed", "P100"), replicaSet("leaving", "P4"), memoryOnly, noGPU, refused)

	siblings, _, err := s.waitingSuperpodSiblings(first)
	assert.NilError(t, err)
	var choices []string
	for _, sibling := range siblings {
		choices = append(choices, sibling.pod.Annotations[nvidia.GPUInUse])
	}
	slices.Sort(choices)
	assert.DeepEqual(t, choices, []string{"A100", "L40", "P100", "P4"})

	// Filter can get a pod that the lister does not have yet.
	first.OwnerReferences = []metav1.OwnerReference{{UID: "h100", Controller: &controller}}
	for _, listed := range [][]*corev1.Pod{nil, {first}} {
		s.podLister = newTestPodLister(t, listed...)
		_, own, err := s.waitingSuperpodSiblings(first)
		assert.NilError(t, err)
		assert.Equal(t, own.count, int64(1))
	}
	_, counted := memoryOnly.Spec.Template.Spec.Containers[0].Resources.Limits["hami.io/gpu"]
	assert.Assert(t, !counted, "the ReplicaSet of the lister changed")
}

// Each backend's card annotations have to count as a choice.
func TestPicksCards(t *testing.T) {
	for annotation, want := range map[string]bool{
		nvidia.GPUInUse: true, nvidia.GPUNoUse: true, nvidia.GPUUseUUID: true, nvidia.GPUNoUseUUID: true, nvidia.AllocateMode: true,
		"hami.io/no-use-Ascend910B-uuid": true, amd.AMDInUse: true, amd.AMDNoUseUUID: true,
		batchv1.JobCompletionIndexAnnotation: false, util.GPUSchedulerPolicyAnnotationKey: false, "example.com/reuse-id": false,
	} {
		assert.Equal(t, picksCards(annotation), want, annotation)
	}
}

// A sibling that asks only for NPUs does not make GPUs count.
func TestCountFittingPodsIgnoresSiblingsOfOtherVendors(t *testing.T) {
	initPlacedRequestDevices(t)
	pod := podRequesting("hami.io/gpu", "", map[string]string{nvidia.GPUInUse: "H100"})
	pod.UID = "gpu"
	card := &device.DeviceUsage{
		ID: "card-0", Type: typeA100, DeviceVendor: nvidia.NvidiaGPUDevice, Mode: nvidia.HamiCoreMode,
		Count: 1, Totalmem: 65536, Totalcore: 100, Health: true,
	}
	node := makeNodeUsageMultiDevices("n1", nil, []*device.DeviceUsage{card})
	requests, err := device.Resourcereqs(pod)
	assert.NilError(t, err)
	for resourceName, want := range map[string]int64{"huawei.com/Ascend910B": 0, "hami.io/gpu": 1} {
		sibling := podRequesting(resourceName, "", nil)
		sibling.Name, sibling.UID = "sibling", "sibling"
		for _, p := range []*corev1.Pod{pod, sibling} {
			p.Labels = map[string]string{util.TaskIDLabel: "task"}
		}
		s := newSuperpodTestScheduler()
		s.podLister = newTestPodLister(t, pod, sibling)
		siblings, _, err := s.waitingSuperpodSiblings(pod)
		assert.NilError(t, err)
		assert.Equal(t, s.countFittingPods(node, pod, requests, math.MaxInt64, siblings...), want, resourceName)
	}
}
