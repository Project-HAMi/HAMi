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
	"math"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/hygon"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// Superpod capacity counts a Hygon card only when Fit would place the pod on it.
func TestCountFittingPodsCountsOnlySelectedHygonCards(t *testing.T) {
	oldDevices := device.DevicesMap
	oldCount, oldMemory, oldCore, oldFactor := hygon.HygonResourceCount, hygon.HygonResourceMemory, hygon.HygonResourceCores, hygon.MemoryFactor
	oldRequests, oldSupport, oldHandshake := maps.Clone(device.InRequestDevices), maps.Clone(device.SupportDevices), maps.Clone(util.HandshakeAnnos)
	t.Cleanup(func() {
		device.DevicesMap = oldDevices
		hygon.HygonResourceCount, hygon.HygonResourceMemory, hygon.HygonResourceCores, hygon.MemoryFactor = oldCount, oldMemory, oldCore, oldFactor
		device.InRequestDevices, device.SupportDevices, util.HandshakeAnnos = oldRequests, oldSupport, oldHandshake
	})
	hcu := hygon.InitHCUDevice(hygon.HygonConfig{
		ResourceCountName: "hygon.com/hcunum", ResourceMemoryName: "hygon.com/hcumem",
		ResourceCoreName: "hygon.com/hcucores", MemoryFactor: 1,
	})
	device.DevicesMap = map[string]device.Devices{hygon.HygonHCUDevice: hcu}

	for _, tc := range []struct {
		name        string
		annotations map[string]string
		want        int64
	}{
		{"no annotations", nil, 4},
		{"selected card type", map[string]string{hygon.HCUInUse: "K100"}, 4},
		{"other card type", map[string]string{hygon.HCUInUse: "Z100"}, 0},
		{"excluded card type", map[string]string{hygon.HCUNoUse: "K100"}, 0},
		{"other UUID", map[string]string{hygon.HCUUseUUID: "hcu-1"}, 0},
		{"excluded UUID", map[string]string{hygon.HCUNoUseUUID: "hcu-0"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := &device.DeviceUsage{
				ID: "hcu-0", Type: "HCU-K100_AI", DeviceVendor: hygon.HygonHCUDevice,
				Count: 4, Totalmem: 65536, Totalcore: 100, Health: true,
			}
			node := makeNodeUsageMultiDevices("hcu-node", map[string]string{util.SuperPodIDLabel: "sp"}, []*device.DeviceUsage{card})
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "worker", Annotations: tc.annotations},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app",
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
						"hygon.com/hcunum": resource.MustParse("1"),
						"hygon.com/hcumem": resource.MustParse("1024"),
					}}}}},
			}
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)
			assert.Equal(t, countPodsByFit(node, pod, requests, hygon.HygonHCUDevice, math.MaxInt64), tc.want, "Fit")
			assert.Equal(t, (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64), tc.want, "estimate")
		})
	}
}
