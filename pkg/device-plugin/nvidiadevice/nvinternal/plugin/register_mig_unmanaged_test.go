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

package plugin

import (
	"errors"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

// migCard is an A100 40GB that offers 1g, 2g and 3g and holds the given GPU
// instances, by profile ID.
type migCard struct {
	instances map[int][]nvml.GpuInstanceInfo
	listRet   nvml.Return
}

func (c *migCard) device(t *testing.T) nvml.Device {
	t.Helper()
	handle, ret := fakeT4Handle("GPU-0")
	require.Equal(t, nvml.SUCCESS, ret)
	dev := handle.(*nvmlmock.Device)
	dev.GetNameFunc = func() (string, nvml.Return) { return "NVIDIA A100-SXM4-40GB", nvml.SUCCESS }
	offered := map[int][]nvml.GpuInstancePlacement{
		nvml.GPU_INSTANCE_PROFILE_1_SLICE: {{Start: 0, Size: 1}, {Start: 1, Size: 1}, {Start: 2, Size: 1}, {Start: 3, Size: 1}, {Start: 4, Size: 1}, {Start: 5, Size: 1}, {Start: 6, Size: 1}},
		nvml.GPU_INSTANCE_PROFILE_2_SLICE: {{Start: 0, Size: 2}, {Start: 2, Size: 2}, {Start: 4, Size: 2}},
		nvml.GPU_INSTANCE_PROFILE_3_SLICE: {{Start: 0, Size: 4}, {Start: 4, Size: 4}},
		// The media extension variant of 1g, which HAMi never creates.
		nvml.GPU_INSTANCE_PROFILE_1_SLICE_REV1: {{Start: 0, Size: 1}},
	}
	dev.GetGpuInstanceProfileInfoFunc = func(id int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
		if _, ok := offered[id]; !ok {
			return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
		}
		return nvml.GpuInstanceProfileInfo{Id: uint32(id), MemorySizeMB: 4864, InstanceCount: 7}, nvml.SUCCESS
	}
	dev.GetGpuInstancePossiblePlacementsFunc = func(info *nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstancePlacement, nvml.Return) {
		return offered[int(info.Id)], nvml.SUCCESS
	}
	dev.GetGpuInstancesFunc = func(info *nvml.GpuInstanceProfileInfo) ([]nvml.GpuInstance, nvml.Return) {
		var out []nvml.GpuInstance
		for _, instance := range c.instances[int(info.Id)] {
			out = append(out, &nvmlmock.GpuInstance{GetInfoFunc: func() (nvml.GpuInstanceInfo, nvml.Return) { return instance, nvml.SUCCESS }})
		}
		return out, c.listRet
	}
	return dev
}

func (c *migCard) plugin(t *testing.T) *NvidiaDevicePlugin {
	t.Helper()
	dev := c.device(t)
	manager := newMigInstanceManager(&nvmlmock.Interface{
		InitFunc:     func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc: func() nvml.Return { return nvml.SUCCESS },
		ExtensionsFunc: func() nvml.ExtendedInterface {
			return &nvmlmock.ExtendedInterface{LookupSymbolFunc: func(string) error { return errors.New("undefined symbol") }}
		},
		DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return dev, nvml.SUCCESS },
	})
	require.NoError(t, manager.Init())
	t.Cleanup(manager.Shutdown)
	return &NvidiaDevicePlugin{
		operatingMode: nvidia.MigMode,
		migMgr:        manager,
		rm: &rm.ResourceManagerMock{DevicesFunc: func() rm.Devices {
			return rm.Devices{"GPU-0": &rm.Device{Device: kubeletdevicepluginv1beta1.Device{ID: "GPU-0", Health: "Healthy"}}}
		}},
		schedulerConfig: nvidia.NvidiaConfig{MigProfileAllowlist: []device.AllowedMigProfiles{
			{Models: []string{"A100-SXM4-40GB"}, Profiles: []string{"1g.5gb", "2g.10gb", "3g.20gb"}},
		}},
	}
}

// registeredStarts returns the placement starts offered to the scheduler per profile.
func registeredStarts(t *testing.T, plugin *NvidiaDevicePlugin) map[string][]uint32 {
	t.Helper()
	cards, err := plugin.getAPIDevices()
	require.NoError(t, err)
	require.Len(t, *cards, 1)
	starts := map[string][]uint32{}
	for _, profile := range (*cards)[0].MIGProfiles {
		starts[profile.Name] = []uint32{}
		for _, placement := range profile.Placements {
			starts[profile.Name] = append(starts[profile.Name], placement.Start)
		}
	}
	return starts
}

var allMigStarts = map[string][]uint32{"1g.5gb": {0, 1, 2, 3, 4, 5, 6}, "2g.10gb": {0, 2, 4}, "3g.20gb": {0, 4}}

// The plugin keeps the GPU instances HAMi did not create, so a pod scheduled on
// their slices can never get its MIG device.
func TestRegistrationWithdrawsUnmanagedMIGPlacements(t *testing.T) {
	at := func(id, start, size uint32) nvml.GpuInstanceInfo {
		return nvml.GpuInstanceInfo{Id: id, Placement: nvml.GpuInstancePlacement{Start: start, Size: size}}
	}
	for name, tc := range map[string]struct {
		instances map[int][]nvml.GpuInstanceInfo
		want      map[string][]uint32
	}{
		"no instance": {want: allMigStarts},
		"one half of the card": {
			instances: map[int][]nvml.GpuInstanceInfo{nvml.GPU_INSTANCE_PROFILE_3_SLICE: {at(1, 0, 4)}},
			want:      map[string][]uint32{"1g.5gb": {4, 5, 6}, "2g.10gb": {4}, "3g.20gb": {4}},
		},
		"profile that HAMi does not use": {
			instances: map[int][]nvml.GpuInstanceInfo{nvml.GPU_INSTANCE_PROFILE_1_SLICE_REV1: {at(1, 0, 1)}},
			want:      map[string][]uint32{"1g.5gb": {1, 2, 3, 4, 5, 6}, "2g.10gb": {2, 4}, "3g.20gb": {4}},
		},
		"profile without a free placement": {
			instances: map[int][]nvml.GpuInstanceInfo{nvml.GPU_INSTANCE_PROFILE_1_SLICE: {at(1, 0, 1), at(2, 4, 1)}},
			want:      map[string][]uint32{"1g.5gb": {1, 2, 3, 5, 6}, "2g.10gb": {2}, "3g.20gb": {}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, registeredStarts(t, (&migCard{instances: tc.instances}).plugin(t)))
		})
	}
}

// HAMi's own instances are reused or reclaimed, so their slices stay offered.
func TestRegistrationKeepsManagedMIGPlacements(t *testing.T) {
	own := nvml.GpuInstancePlacement{Start: 0, Size: 4}
	card := &migCard{instances: map[int][]nvml.GpuInstanceInfo{nvml.GPU_INSTANCE_PROFILE_3_SLICE: {{Id: 0, Placement: own}}}}
	plugin := card.plugin(t)
	key := allocationKey(0, "3g.20gb", own)
	for _, state := range []migInstanceState{migInstanceActive, migInstanceIdle, migInstanceError} {
		plugin.migMgr.byAllocation[key] = &migInstance{GIID: 0, Placement: own, State: state}
		require.Equal(t, allMigStarts, registeredStarts(t, plugin), state)
	}

	// The same instance ID on another card is a different instance.
	delete(plugin.migMgr.byAllocation, key)
	plugin.migMgr.byAllocation[allocationKey(1, "3g.20gb", own)] = &migInstance{GIID: 0, Placement: own}
	require.Equal(t, []uint32{4}, registeredStarts(t, plugin)["3g.20gb"])

	card.instances = nil
	require.Equal(t, allMigStarts, registeredStarts(t, plugin), "removing the instance frees its slices")
}

func TestRegistrationWhenMIGInstancesCannotBeListed(t *testing.T) {
	card := &migCard{listRet: nvml.ERROR_TIMEOUT}
	plugin := card.plugin(t)
	_, err := plugin.getAPIDevices()
	require.ErrorContains(t, err, "list GI profile")

	card.listRet = nvml.ERROR_GPU_IS_LOST
	cards, err := plugin.getAPIDevices()
	require.NoError(t, err)
	require.Empty(t, *cards)
}
