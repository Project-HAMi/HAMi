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
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestFilterAMDModelWithoutVendorPrefix(t *testing.T) {
	previousDevices, previousClient := device.DevicesMap, client.KubeClient
	t.Cleanup(func() { device.DevicesMap, client.KubeClient = previousDevices, previousClient })
	dev := amd.InitAMDGPUDevice(amd.AMDConfig{ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem", ResourceCoreName: "amd.com/gpucores"})
	device.DevicesMap = map[string]device.Devices{amd.AMDDevice: dev}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "amd-client", Namespace: "amd-model-test", UID: "amd-model-uid", Annotations: map[string]string{amd.AMDInUse: "MI300X"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"amd.com/gpu": resource.MustParse("1"), "amd.com/gpumem": resource.MustParse("1024"), "amd.com/gpucores": resource.MustParse("25")}}}}}}
	s := schedulerWithPods(t, pod)
	client.KubeClient = s.kubeClient
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "amd-node", Annotations: map[string]string{amd.RegisterAnnos: `[{"id":"gpu-0","index":0,"count":4,"devmem":16384,"devcore":100,"type":"MI300X","health":true}]`}}}
	devices, err := dev.GetNodeDevices(*node)
	assert.NilError(t, err)
	assert.Equal(t, devices[0].Type, "MI300X")
	info := &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{amd.AMDDevice: {*devices[0]}}}
	s.addNode(node.Name, info)
	reqs, err := device.Resourcereqs(pod)
	assert.NilError(t, err)
	assert.Equal(t, s.countFittingPods(buildNodeUsage(info, pod), pod, reqs, 10), int64(4))
	names := []string{node.Name}
	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
	assert.NilError(t, err)
	assert.DeepEqual(t, result.NodeNames, &names)
}
