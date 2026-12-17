/*
Copyright 2024 The HAMi Authors.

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
	"k8s.io/apimachinery/pkg/labels"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestFilterMetaXZeroSidecar(t *testing.T) {
	oldName, oldDevices, oldTypes := config.SchedulerName, device.DevicesMap, device.DevicesToHandle
	oldRequests, oldSupport := device.InRequestDevices, device.SupportDevices
	oldCount, oldMemory := metax.MetaxResourceNameVCount, metax.MetaxResourceNameVMemory
	oldCore, oldTopology := metax.MetaxResourceNameVCore, metax.MetaxTopologyAware
	t.Cleanup(func() {
		config.SchedulerName, device.DevicesMap, device.DevicesToHandle = oldName, oldDevices, oldTypes
		device.InRequestDevices, device.SupportDevices = oldRequests, oldSupport
		metax.MetaxResourceNameVCount, metax.MetaxResourceNameVMemory = oldCount, oldMemory
		metax.MetaxResourceNameVCore, metax.MetaxTopologyAware = oldCore, oldTopology
	})
	config.SchedulerName = "hami-scheduler"
	vendor := metax.MetaxSGPUDevice
	device.InRequestDevices, device.SupportDevices = map[string]string{}, map[string]string{}
	device.DevicesToHandle = []string{vendor}
	device.DevicesMap = map[string]device.Devices{vendor: metax.InitMetaxSDevice(metax.MetaxConfig{
		ResourceVCountName: "metax-tech.com/sgpu", ResourceVMemoryName: "metax-tech.com/vmemory", ResourceVCoreName: "metax-tech.com/vcore",
	})}

	pod := makeGPUPod("metax-zero-sidecar", "default", "", 1)
	pod.Spec.Containers = nil
	add := func(name string, limits corev1.ResourceList) {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: name, Image: "busybox",
			Resources: corev1.ResourceRequirements{Limits: limits, Requests: limits.DeepCopy()}})
	}
	node := makeNodeWithLabels("metax-zero-sidecar", nil)
	node.Annotations = map[string]string{}
	pod.Annotations = map[string]string{metax.MetaxSGPUAppClass: metax.Online}
	add("worker", corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1"), "metax-tech.com/vmemory": resource.MustParse("4")})
	add("metrics", corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("0")})
	zero := pod.DeepCopy()
	zero.Spec.Containers = zero.Spec.Containers[1:]
	zeroResp := admitPod(t, zero)
	assert.Assert(t, zeroResp.Allowed, "%v", zeroResp.Result)
	zero = admitted(t, zero, zeroResp)
	assert.Equal(t, zero.Spec.SchedulerName, config.SchedulerName)
	assert.Assert(t, !containerUsesDevice(device.DevicesMap[vendor], &zero.Spec.Containers[0]))

	node.Status.Allocatable = corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("16")}
	node.Annotations[metax.MetaxSDeviceAnno] = `[{"uuid":"GPU-123","model":"sgpu","totalDevCount":16,"totalCompute":100,"bdf":"0000:44:00.0","totalVRam":32768,"numa":1,"healthy":true}]`
	node.Status.Capacity = node.Status.Allocatable.DeepCopy()
	resp := admitPod(t, pod)
	assert.Assert(t, resp.Allowed, "%v", resp.Result)
	pod = admitted(t, pod, resp)
	assert.Equal(t, pod.Spec.SchedulerName, config.SchedulerName)

	s := schedulerWithPods(t, pod)
	s.quotaManager = &device.QuotaManager{Quotas: make(map[string]*device.DeviceQuota)}
	t.Cleanup(s.Stop)
	oldClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	s.nodeLister = newTestNodeLister(t, node)
	names := []string{node.Name}
	t.Cleanup(func() { device.ForgetRegisteredDevices(vendor, node.Name) })
	s.register(labels.Everything())
	want := node.Name
	result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
	assert.NilError(t, err)
	reservation, ok := s.podManager.GetPod(pod)
	assert.Assert(t, ok, "no reservation: %v", result.FailedNodes)
	assert.Equal(t, reservation.NodeID, want)
	rows := reservation.Devices[vendor]
	assert.Assert(t, len(rows) > 0)
	assert.Equal(t, len(rows[0]), 1)
	assert.Equal(t, rows[0][0].Usedmem, int64(4096))
	for _, row := range rows[1:] {
		assert.Equal(t, len(row), 0)
	}
}
