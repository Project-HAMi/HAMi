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
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestFilterSuperpodAfterNodeUncordon(t *testing.T) {
	t.Setenv("ENABLE_TOPOLOGY_SCORE", "false")
	t.Setenv("POD_NAMESPACE", "")
	oldDevices, oldClient := device.DevicesMap, client.KubeClient
	t.Cleanup(func() { device.DevicesMap, client.KubeClient = oldDevices, oldClient })
	device.DevicesMap = map[string]device.Devices{nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem", ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1})}
	pod := makeGPUPod("worker", "uncordon", "task", 1)
	pod.Labels[util.TaskIDLabel] = "task"
	pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String()}
	s := schedulerWithPods(t, pod)
	t.Cleanup(s.Stop)
	client.KubeClient = s.kubeClient
	s.superpodInformersSynced = true
	factory := informers.NewSharedInformerFactory(s.kubeClient, time.Hour)
	nodes := factory.Core().V1().Nodes().Informer().GetIndexer()
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	node := makeNodeWithLabels("gpu-node", map[string]string{util.SuperPodIDLabel: "sp"})
	node.Spec.Unschedulable = true
	node.Annotations = map[string]string{nvidia.RegisterAnnos: `[{"id":"GPU-0","count":10,"devmem":8192,"devcore":100,"type":"NVIDIA-Tesla T4","health":true}]`}
	node.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("10")}
	assert.NilError(t, nodes.Add(node))
	s.register(labels.Everything())

	live := node.DeepCopy()
	live.Spec.Unschedulable = false
	assert.NilError(t, nodes.Update(live))
	s.register(labels.Everything())
	cached, err := s.GetNode(node.Name)
	assert.NilError(t, err)
	assert.Equal(t, cached.Node.Spec.Unschedulable, true)

	names := []string{node.Name}
	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
	assert.NilError(t, err)
	assert.Assert(t, result.NodeNames != nil, "uncordoned node rejected: %v", result.FailedNodes)
	assert.DeepEqual(t, *result.NodeNames, names)
}

func TestSuperpodCapacityUsesCurrentNodeSchedulability(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name            string
		cached, current bool
		want            int64
	}{
		{name: "newly uncordoned", cached: true, current: false, want: 3},
		{name: "newly cordoned", cached: false, current: true, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("node", map[string]string{util.SuperPodIDLabel: "sp"}, 1, 10)
			info, err := s.GetNode("node")
			assert.NilError(t, err)
			info.Node.Spec.Unschedulable = tc.cached
			s.addNode("node", info)
			live := info.Node.DeepCopy()
			live.Spec.Unschedulable = tc.current
			s.nodeLister = newTestNodeLister(t, live)
			pod := makeGPUPod("worker", "uncordon", "task", 1)
			capacity, err := s.collectSuperpodCapacities(map[string]struct{}{"sp": {}}, pod)
			assert.NilError(t, err)
			assert.Equal(t, capacity["sp"], tc.want)
		})
	}
}
