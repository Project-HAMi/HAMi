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

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// Simulation callers such as the cluster autoscaler send Nodes instead of
// NodeNames. A pod without any HAMi resource must get the template nodes
// echoed back; dropping them makes the extender veto scale up for every
// ordinary non GPU workload.
func Test_Filter_SimulationEchoesNodesForNonHAMiPod(t *testing.T) {
	s := NewScheduler()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
	}
	nodes := &corev1.NodeList{Items: []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "template-node-1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "template-node-2"}},
	}}

	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, Nodes: nodes})
	assert.NilError(t, err)
	assert.Assert(t, res.Nodes != nil, "template nodes were dropped")
	assert.Equal(t, len(res.Nodes.Items), 2)
	assert.Equal(t, res.Error, "")
}

// Autoscaler templates usually have no topology labels. A hard-mode HAMi Pod
// must still get a template node back when the devices fit.
func Test_Filter_SimulationAllowsHardTopologyHAMiPod(t *testing.T) {
	resetQuotaManager(t)
	assert.NilError(t, initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
		ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
	}}))
	s := topologyTestScheduler(t, cceTopologyNodes()[:1])
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "hard", Namespace: "default",
			Annotations: map[string]string{
				util.TopologyModeAnnotationKey:        util.TopologyModeHard,
				util.TopologyHighestTierAnnotationKey: "1",
				util.TopologyGroupAnnotationKey:       "train",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "worker",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"hami.io/gpu":      *resource.NewQuantity(1, resource.DecimalSI),
				"hami.io/gpucores": *resource.NewQuantity(100, resource.DecimalSI),
				"hami.io/gpumem":   *resource.NewQuantity(100, resource.DecimalSI),
			}},
		}}},
	}
	template := corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "template-node",
		Annotations: map[string]string{
			nvidia.RegisterAnnos: device.MarshalNodeDevices([]*device.DeviceInfo{{
				ID: "GPU-0", Count: 10, Devmem: 8192, Devcore: 100, Type: nvidia.NvidiaGPUDevice, Health: true,
			}}),
		},
	}}
	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, Nodes: &corev1.NodeList{Items: []corev1.Node{template}}})
	assert.NilError(t, err)
	assert.Assert(t, res.Nodes != nil && len(res.Nodes.Items) == 1, "hard topology rejected the unlabeled template node")
	assert.Equal(t, res.Nodes.Items[0].Name, "template-node")
}
