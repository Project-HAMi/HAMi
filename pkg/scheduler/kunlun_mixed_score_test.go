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
	"maps"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/kunlun"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestFilterKunlunMixedScore(t *testing.T) {
	for _, tt := range []struct {
		name   string
		vendor string
		policy string
	}{
		{"kunlun", kunlun.KunlunGPUDevice, "binpack"},
		{"kunlun-spread", kunlun.KunlunGPUDevice, "spread"},
		{"NVIDIA", nvidia.NvidiaGPUDevice, "binpack"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vendor := tt.vendor
			restoreDefaultTestDevices(t)
			oldName, oldDevices, oldTypes := config.SchedulerName, device.DevicesMap, device.DevicesToHandle
			oldRequests, oldSupport, oldHandshake := maps.Clone(device.InRequestDevices), maps.Clone(device.SupportDevices), maps.Clone(util.HandshakeAnnos)
			oldKunlunCount := kunlun.KunlunResourceCount
			t.Cleanup(func() {
				config.SchedulerName, device.DevicesMap, device.DevicesToHandle = oldName, oldDevices, oldTypes
				device.InRequestDevices, device.SupportDevices, util.HandshakeAnnos = oldRequests, oldSupport, oldHandshake
				kunlun.KunlunResourceCount = oldKunlunCount
			})
			config.SchedulerName = "hami-scheduler"
			device.DevicesMap = map[string]device.Devices{
				nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{
					ResourceCountName:            "hami.io/gpu",
					ResourceMemoryName:           "hami.io/gpumem",
					ResourceCoreName:             "hami.io/gpucores",
					ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
					DefaultGPUNum:                1,
				}),
				kunlun.KunlunGPUCommonWord: kunlun.InitKunlunDevice(kunlun.KunlunConfig{
					ResourceCountName: "kunlunxin.com/xpu",
				}),
			}
			device.DevicesToHandle = []string{nvidia.NvidiaGPUDevice, kunlun.KunlunGPUCommonWord}
			pod := makeGPUPod("kunlun-mixed-score", "default", "", 1)
			pod.Spec.Containers = nil
			add := func(name string, limits corev1.ResourceList) {
				pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: name, Image: "busybox",
					Resources: corev1.ResourceRequirements{Limits: limits, Requests: limits.DeepCopy()}})
			}
			node := makeNodeWithLabels("mixed", nil)
			node.Annotations = map[string]string{}
			pod.Annotations = map[string]string{"hami.io/node-scheduler-policy": tt.policy}
			node.Status.Allocatable = corev1.ResourceList{"kunlunxin.com/xpu": resource.MustParse("8"), "hami.io/gpu": resource.MustParse("10")}
			node.Annotations[nvidia.RegisterAnnos] = `[{"id":"GPU-0","count":10,"devmem":40960,"devcore":100,"type":"NVIDIA-A100","health":true,"mode":"hami-core"}]`
			plain := makeNodeWithLabels("plain", nil)
			want := node.Name
			residentNode := node.Name
			held := device.ContainerDevices{{UUID: "mixed-kunlun-0", Type: vendor, Usedcores: 100, Usedmem: 98304}, {UUID: "mixed-kunlun-1", Type: vendor, Usedcores: 100, Usedmem: 98304}}
			if vendor == kunlun.KunlunGPUDevice {
				add("worker", corev1.ResourceList{"kunlunxin.com/xpu": resource.MustParse("2")})
				plain.Status.Allocatable = corev1.ResourceList{"kunlunxin.com/xpu": resource.MustParse("8")}
			} else {
				// Binpack should still prefer the partially occupied GPU on the NVIDIA-only node.
				want = plain.Name
				residentNode = plain.Name
				held = device.ContainerDevices{{UUID: "GPU-1", Type: vendor, Usedcores: 20, Usedmem: 1024}}
				add("worker", corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpucores": resource.MustParse("20"), "hami.io/gpumem": resource.MustParse("1024")})
				plain.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("10")}
				plain.Annotations = map[string]string{nvidia.RegisterAnnos: `[{"id":"GPU-1","count":10,"devmem":40960,"devcore":100,"type":"NVIDIA-A100","health":true,"mode":"hami-core"}]`}
			}
			plain.Status.Capacity = plain.Status.Allocatable.DeepCopy()
			node.Status.Capacity = node.Status.Allocatable.DeepCopy()
			resp := admitPod(t, pod)
			assert.Assert(t, resp.Allowed, "%v", resp.Result)
			pod = admitted(t, pod, resp)
			assert.Equal(t, pod.Spec.SchedulerName, config.SchedulerName)

			s := schedulerWithPods(t, pod)
			t.Cleanup(s.Stop)
			oldClient := client.KubeClient
			client.KubeClient = s.kubeClient
			t.Cleanup(func() { client.KubeClient = oldClient })
			s.nodeLister = newTestNodeLister(t, node, plain)
			names := []string{node.Name, plain.Name}
			for _, name := range names {
				for typ := range device.GetDevices() {
					device.ForgetRegisteredDevices(typ, name)
					t.Cleanup(func() { device.ForgetRegisteredDevices(typ, name) })
				}
			}
			s.register(labels.Everything())
			info, err := s.GetNode(node.Name)
			assert.NilError(t, err)
			assert.Equal(t, len(info.Devices[kunlun.KunlunGPUDevice]), 8)
			assert.Equal(t, len(info.Devices[nvidia.NvidiaGPUDevice]), 1)
			resident := makeGPUPod("resident", "default", "", 1)
			resident.Spec.Containers[0].Resources = pod.Spec.Containers[0].Resources
			if tt.policy == "spread" {
				want = plain.Name
			}
			s.podManager.AddPod(resident, residentNode, device.PodDevices{vendor: {held}})
			result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
			assert.NilError(t, err)
			reservation, ok := s.podManager.GetPod(pod)
			assert.Assert(t, ok, "no reservation: %v", result.FailedNodes)
			assert.Equal(t, reservation.NodeID, want)
			rows := reservation.Devices[vendor]
			assert.Assert(t, len(rows) > 0)
			assert.Equal(t, len(rows[0]), len(held))
		})
	}
}
