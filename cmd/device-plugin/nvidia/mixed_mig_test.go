/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */

package main

import (
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	nvinfo "github.com/NVIDIA/go-nvlib/pkg/nvlib/info"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/stretchr/testify/require"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/nvmlutil"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
)

type mixedMIGInfo struct{ nvinfo.Interface }

func (mixedMIGInfo) HasNvml() (bool, string) { return true, "" }

type mixedMIGDeviceLib struct{ device.Interface }

func (mixedMIGDeviceLib) NewDevice(nvml.Device) (device.Device, error) {
	return mixedMIGDevice{}, nil
}

type mixedMIGDevice struct{ device.Device }

func (mixedMIGDevice) VisitMigProfiles(visit func(device.MigProfile) error) error {
	return visit(device.MigProfileInfo{C: 1, G: 1, GB: 5})
}

func TestMixedMIGDefaultResourcesWithUnavailableGPU(t *testing.T) {
	lib := &nvmlmock.Interface{
		InitFunc:           func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc:       func() nvml.Return { return nvml.SUCCESS },
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return &nvmlmock.Device{
				GetNameFunc:    func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
				GetMigModeFunc: func() (int, int, nvml.Return) { return 1, 1, nvml.SUCCESS },
			}, nvml.SUCCESS
		},
	}
	devices := nvmlutil.AvailableDevices{Interface: mixedMIGDeviceLib{Interface: device.New(lib)}, NVML: lib, CheckMIGMode: true}
	strategy, resourceName := spec.MigStrategyMixed, "nvidia.com/gpu"
	failOnInit := true
	config := nvidia.DeviceConfig{Config: &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{MigStrategy: &strategy, FailOnInitError: &failOnInit}}}, ResourceName: &resourceName}
	require.NoError(t, rm.AddDefaultResourcesToConfig(mixedMIGInfo{}, lib, devices, &config))
	require.Equal(t, []spec.Resource{{Pattern: "1g.5gb", Name: "nvidia.com/mig-1g.5gb"}}, config.Resources.MIGs)
}
