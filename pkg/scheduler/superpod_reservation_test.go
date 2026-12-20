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
	"math"
	"strconv"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// superpodReservationScheduler returns a scheduler with one node n1 in
// superpod sp-1 that has two GPUs.
func superpodReservationScheduler(t *testing.T, pods ...*corev1.Pod) *Scheduler {
	t.Helper()
	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1"})
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("110")}
	s := schedulerWithPods(t, pods...)
	t.Cleanup(s.Stop)
	previous := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previous })
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode("n1", &device.NodeInfo{ID: "n1", Node: node, Devices: map[string][]device.DeviceInfo{
		nvidia.NvidiaGPUDevice: {makeGPUDeviceInfo("n1-gpu0", 0, 10), makeGPUDeviceInfo("n1-gpu1", 1, 10)},
	}})
	return s
}

// runningTaskPod returns a running 1-GPU pod on n1 of task name that declares
// the given superpod total request.
func runningTaskPod(name, namespace, total string) *corev1.Pod {
	p := makeGPUPod(name, namespace, "", 1)
	p.Labels[util.TaskIDLabel] = name
	p.Labels[util.SuperpodTotalRequestLabel] = total
	p.Spec.NodeName = "n1"
	p.Status.Phase = corev1.PodRunning
	return p
}

func withSuperpodPolicy(p *corev1.Pod) *corev1.Pod {
	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[util.NodeSchedulerPolicyAnnotationKey] = util.NodeSchedulerPolicySuperpod.String()
	return p
}

func addRunningTaskPod(s *Scheduler, p *corev1.Pod) {
	s.podManager.AddPod(p, "n1", device.PodDevices{nvidia.NvidiaGPUDevice: {{{
		UUID: "n1-gpu0", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000, Usedcores: 30,
	}}}})
}

func TestSuperpodReservationRequiresSuperpodPolicy(t *testing.T) {
	tests := []struct {
		name          string
		holderPolicy  bool
		clusterPolicy string
		wantReserved  bool
	}{
		{name: "holder without the policy reserves nothing"},
		{name: "holder with the policy annotation reserves", holderPolicy: true, wantReserved: true},
		{
			name:          "holder under a cluster-wide superpod policy reserves",
			clusterPolicy: util.NodeSchedulerPolicySuperpod.String(),
			wantReserved:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetSuperpodTestDevices(t)
			if tt.clusterPolicy != "" {
				original := config.NodeSchedulerPolicy
				config.NodeSchedulerPolicy = tt.clusterPolicy
				t.Cleanup(func() { config.NodeSchedulerPolicy = original })
			}
			holder := runningTaskPod("other", "team-a", "1000000")
			if tt.holderPolicy {
				withSuperpodPolicy(holder)
			}
			task := withSuperpodPolicy(makeGPUPod("worker", "team-b", "", 1))
			task.Labels[util.TaskIDLabel] = "job"
			s := superpodReservationScheduler(t, holder, task)
			addRunningTaskPod(s, holder)

			_, overall, _, err := s.getNodesUsage(nil, nil)
			assert.NilError(t, err)
			reservations, err := s.collectAnchoredTaskReservations(map[string]struct{}{"sp-1": {}}, *overall, task)
			assert.NilError(t, err)
			assert.Equal(t, reservations["sp-1"] > 0, tt.wantReserved, "reservations: %v", reservations)

			names := []string{"n1"}
			got, err := s.Filter(extenderv1.ExtenderArgs{Pod: task, NodeNames: &names})
			assert.NilError(t, err)
			if tt.wantReserved {
				assert.Equal(t, got.FailedNodes["n1"], common.SuperpodInsufficientCapacity)
			} else {
				assert.Assert(t, got.NodeNames != nil && len(*got.NodeNames) == 1, "n1 rejected: %v", got.FailedNodes)
			}
		})
	}
}

func TestSuperpodReservationSizedFromPolicyPod(t *testing.T) {
	resetSuperpodTestDevices(t)
	anchor := withSuperpodPolicy(runningTaskPod("anchor", "team-a", "3"))
	// The sibling has no policy and has released its init-container GPU, so
	// only PodManager still counts it as a placed replica.
	sibling := runningTaskPod("sibling", "team-a", "1000000")
	sibling.Labels[util.TaskIDLabel] = "anchor"
	sibling.Spec.InitContainers = sibling.Spec.Containers
	sibling.Spec.Containers = []corev1.Container{{Name: "app", Image: "busybox"}}
	sibling.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: "worker", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
	}}
	s := superpodReservationScheduler(t, anchor, sibling)
	addRunningTaskPod(s, anchor)
	raw := device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "n1-gpu1", Usedmem: 1000, Usedcores: 30}}, nil}}
	s.podManager.AddPod(sibling, "n1", raw)
	s.releaseCompletedInitContainersLocked(sibling, nil, raw)
	info, ok := s.podManager.GetPod(sibling)
	assert.Assert(t, ok && info.InitContainerResourceReleased)

	_, overall, _, err := s.getNodesUsage(nil, nil)
	assert.NilError(t, err)
	reservations, err := s.collectAnchoredTaskReservations(map[string]struct{}{"sp-1": {}}, *overall, nil)
	assert.NilError(t, err)
	// The task needs three pods, as the anchor declares, and both pods are
	// placed, so one replica is still reserved.
	assert.Equal(t, reservations["sp-1"], int64(1))
}

func TestSuperpodReservationSumSaturates(t *testing.T) {
	resetSuperpodTestDevices(t)
	maxTotal := strconv.FormatInt(math.MaxInt64, 10)
	one := withSuperpodPolicy(runningTaskPod("one", "team-a", maxTotal))
	two := withSuperpodPolicy(runningTaskPod("two", "team-a", maxTotal))
	s := superpodReservationScheduler(t, one, two)
	addRunningTaskPod(s, one)
	addRunningTaskPod(s, two)

	_, overall, _, err := s.getNodesUsage(nil, nil)
	assert.NilError(t, err)
	reservations, err := s.collectAnchoredTaskReservations(map[string]struct{}{"sp-1": {}}, *overall, nil)
	assert.NilError(t, err)
	assert.Equal(t, reservations["sp-1"], int64(math.MaxInt64))
}
