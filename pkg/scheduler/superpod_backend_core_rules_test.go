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

// Hygon Fit gives a pod asking for all cores only a card no pod uses, and a pod
// asking for no cores only a card with cores left, as NVIDIA Fit does.
// Superpod capacity has to follow the same rules for it.
func TestCountFittingPodsFollowsHygonCoreRules(t *testing.T) {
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
		name      string
		used      int64
		usedcores int64
		limits    corev1.ResourceList
	}{
		{
			name: "all cores on a card a pod without cores uses",
			used: 1,
			limits: corev1.ResourceList{
				"hygon.com/hcunum":   resource.MustParse("1"),
				"hygon.com/hcumem":   resource.MustParse("1024"),
				"hygon.com/hcucores": resource.MustParse("100"),
			},
		},
		{
			name: "no cores on a card a pod holds all the cores of",
			used: 1, usedcores: 100,
			limits: corev1.ResourceList{
				"hygon.com/hcunum": resource.MustParse("1"),
				"hygon.com/hcumem": resource.MustParse("1024"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := &device.DeviceUsage{
				ID: "hcu-0", Type: "K100_AI", DeviceVendor: hygon.HygonHCUDevice,
				Count: 10, Used: tc.used, Totalmem: 65536, Usedmem: 1024,
				Totalcore: 100, Usedcores: tc.usedcores, Health: true,
			}
			node := makeNodeUsageMultiDevices("hcu-node", map[string]string{util.SuperPodIDLabel: "sp"}, []*device.DeviceUsage{card})
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "worker"},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app",
					Resources: corev1.ResourceRequirements{Limits: tc.limits}}}},
			}
			requests, err := device.Resourcereqs(pod)
			assert.NilError(t, err)
			byFit := countPodsByFit(node, pod, requests, hygon.HygonHCUDevice, math.MaxInt64)
			assert.Equal(t, byFit, int64(0), "Fit places the pod on the card")
			got := (&Scheduler{}).countFittingPods(node, pod, requests, math.MaxInt64)
			assert.Equal(t, got, byFit)
		})
	}
}
