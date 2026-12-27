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
	"flag"
	"maps"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/iluvatar"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// MR-V100 is a prefix of MR-V100A, and both are in the default config. A node
// holding both must serve an MR-V100 request from its MR-V100 card.
func TestFitInDevicesKeepsModelsWithSharedPrefixApart(t *testing.T) {
	oldDevices, oldInRequest, oldSupport, oldHandshake := device.DevicesMap, device.InRequestDevices, device.SupportDevices, util.HandshakeAnnos
	t.Cleanup(func() {
		device.DevicesMap, device.InRequestDevices, device.SupportDevices, util.HandshakeAnnos = oldDevices, oldInRequest, oldSupport, oldHandshake
	})
	device.InRequestDevices, device.SupportDevices, util.HandshakeAnnos = maps.Clone(oldInRequest), maps.Clone(oldSupport), maps.Clone(oldHandshake)

	flags := flag.NewFlagSet("iluvatar", flag.ContinueOnError)
	enabled := strconv.FormatBool(iluvatar.Enabled())
	iluvatar.ParseConfig(flags)
	t.Cleanup(func() { require.NoError(t, flags.Set("enable-iluvatar", enabled)) })
	require.NoError(t, flags.Set("enable-iluvatar", "true"))

	device.DevicesMap = map[string]device.Devices{}
	for _, dev := range iluvatar.InitIluvatarDevice([]iluvatar.IluvatarConfig{
		{CommonWord: "MR-V100", ResourceCountName: "iluvatar.ai/MR-V100-vgpu"},
		{CommonWord: "MR-V100A", ResourceCountName: "iluvatar.ai/MR-V100A-vgpu"},
	}) {
		device.DevicesMap[dev.CommonWord()] = dev
	}

	for _, policy := range []string{util.GPUSchedulerPolicyBinpack.String(), util.GPUSchedulerPolicySpread.String()} {
		for _, usedCard := range []string{"MR-V100", "MR-V100A"} {
			t.Run(policy+"/used "+usedCard, func(t *testing.T) {
				nodeInfo := &device.NodeInfo{
					ID:   "node1",
					Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
					Devices: map[string][]device.DeviceInfo{
						"MR-V100":  {{ID: "v100", Type: "MR-V100", DeviceVendor: "MR-V100", Count: 10, Devmem: 32768, Devcore: 100, Health: true}},
						"MR-V100A": {{ID: "v100a", Type: "MR-V100A", DeviceVendor: "MR-V100A", Count: 10, Devmem: 32768, Devcore: 100, Health: true}},
					},
				}
				pod := &corev1.Pod{}
				usage := buildNodeUsage(nodeInfo, pod)
				usage.Devices.Policy = policy
				for _, entry := range usage.Devices.DeviceLists {
					if entry.Device.Type == usedCard {
						entry.Device.Used, entry.Device.Usedmem, entry.Device.Usedcores = 1, 8192, 25
					}
				}
				allocated := device.PodDevices{}
				request := device.ContainerDeviceRequests{"MR-V100": {Nums: 1, Type: "MR-V100", Memreq: 8192, Coresreq: 25}}

				fit, reason := fitInDevices(usage, request, pod, nodeInfo, &allocated, util.DefaultDeviceScoringWeights())

				require.True(t, fit, reason)
				require.Equal(t, "v100", allocated["MR-V100"][0][0].UUID)
			})
		}
	}
}
