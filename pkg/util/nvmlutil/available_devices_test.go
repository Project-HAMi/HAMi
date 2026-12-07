/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */
package nvmlutil

import (
	"errors"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
)

func TestAvailableDevicesPreservesIndices(t *testing.T) {
	for _, tc := range []struct {
		name    string
		returns []nvml.Return
		indices []int
		wantErr bool
	}{
		{"healthy", []nvml.Return{nvml.SUCCESS, nvml.SUCCESS}, []int{0, 1}, false},
		{"lost", []nvml.Return{nvml.SUCCESS, nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS}, []int{0, 2}, false},
		{"multiple", []nvml.Return{nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS, nvml.ERROR_RESET_REQUIRED}, []int{1}, false},
		{"all unavailable", []nvml.Return{nvml.ERROR_GPU_IS_LOST}, nil, true},
		{"unexpected", []nvml.Return{nvml.ERROR_NO_PERMISSION}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := &nvmlmock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return len(tc.returns), nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
				if tc.returns[i] != nvml.SUCCESS {
					return nil, tc.returns[i]
				}
				return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
			}}
			a := AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib}
			var indices []int
			err := a.VisitDevices(func(i int, _ device.Device) error { indices = append(indices, i); return nil })
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.indices, indices)
		})
	}
}

func TestAvailableDevicesPropagatesCountAndVisitorErrors(t *testing.T) {
	lib := &nvmlmock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 0, nvml.ERROR_UNINITIALIZED }}
	a := AvailableDevices{Interface: device.New(lib), NVML: lib}
	require.ErrorIs(t, a.VisitDevices(func(int, device.Device) error { return nil }), nvml.ERROR_UNINITIALIZED)
	lib.DeviceGetCountFunc = func() (int, nvml.Return) { return 1, nvml.SUCCESS }
	lib.DeviceGetHandleByIndexFunc = func(int) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
	}
	sentinel := errors.New("visitor failed")
	require.ErrorIs(t, a.VisitDevices(func(int, device.Device) error { return sentinel }), sentinel)
}

type testMIGDeviceLib struct {
	device.Interface
	dev device.Device
}

func (m testMIGDeviceLib) NewDevice(nvml.Device) (device.Device, error) { return m.dev, nil }

type testMIGParent struct {
	device.Device
}

type testProfileParent struct {
	device.Device
	profiles []device.MigProfile
}

func (d testProfileParent) VisitMigProfiles(visit func(device.MigProfile) error) error {
	for _, profile := range d.profiles {
		if err := visit(profile); err != nil {
			return err
		}
	}
	return nil
}

func TestAvailableDevicesMIGProfilesSkipUnavailableAndDeduplicate(t *testing.T) {
	profile := device.MigProfileInfo{C: 1, G: 1, GB: 5}
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 3, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }}, nvml.SUCCESS
		},
	}
	a := AvailableDevices{Interface: testMIGDeviceLib{Interface: device.New(lib), dev: testProfileParent{profiles: []device.MigProfile{profile}}}, NVML: lib}
	var profiles []string
	err := a.VisitMigProfiles(func(p device.MigProfile) error { profiles = append(profiles, p.String()); return nil })
	require.NoError(t, err)
	require.Equal(t, []string{"1g.5gb"}, profiles)
}

func TestAvailableDevicesMIGProfilesPropagatesErrors(t *testing.T) {
	profile := device.MigProfileInfo{C: 1, G: 1, GB: 5}
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) {
			return nil, nvml.ERROR_UNKNOWN
		},
	}
	a := AvailableDevices{Interface: testMIGDeviceLib{Interface: device.New(lib), dev: testProfileParent{profiles: []device.MigProfile{profile}}}, NVML: lib}
	require.ErrorIs(t, a.VisitMigProfiles(func(device.MigProfile) error { return nil }), nvml.ERROR_UNKNOWN)

	lib.DeviceGetHandleByIndexFunc = func(int) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }}, nvml.SUCCESS
	}
	sentinel := errors.New("profile visitor failed")
	require.ErrorIs(t, a.VisitMigProfiles(func(device.MigProfile) error { return sentinel }), sentinel)
}

func (testMIGParent) IsMigEnabled() (bool, error) { return false, nil }

func (testMIGParent) VisitMigDevices(visit func(int, device.MigDevice) error) error {
	return visit(3, nil)
}

func TestAvailableDevicesMIGPreservesParentAndInstanceIndices(t *testing.T) {
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 0 {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
		},
	}
	a := AvailableDevices{Interface: testMIGDeviceLib{Interface: device.New(lib), dev: testMIGParent{}}, NVML: lib}
	visited := 0
	require.NoError(t, a.VisitMigDevices(func(parent int, _ device.Device, instance int, _ device.MigDevice) error {
		require.Equal(t, 1, parent)
		require.Equal(t, 3, instance)
		visited++
		return nil
	}))
	require.Equal(t, 1, visited)
}

func TestAvailableDevicesRediscoversRecoveredGPU(t *testing.T) {
	lost := true
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 1 && lost {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
		},
	}
	a := AvailableDevices{Interface: device.New(lib), NVML: lib}
	var before, after []int
	require.NoError(t, a.VisitDevices(func(i int, _ device.Device) error { before = append(before, i); return nil }))
	lost = false
	require.NoError(t, a.VisitDevices(func(i int, _ device.Device) error { after = append(after, i); return nil }))
	require.Equal(t, []int{0}, before)
	require.Equal(t, []int{0, 1}, after)
}

func TestAvailableDevicesRetainsUnavailableIndicesAcrossDiscoveryPasses(t *testing.T) {
	lost := true
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 1 && lost {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED }}, nvml.SUCCESS
		},
	}
	skipped := map[int]struct{}{}
	a := AvailableDevices{Interface: device.New(lib), NVML: lib, Skipped: skipped}
	require.NoError(t, a.VisitDevices(func(int, device.Device) error { return nil }))
	lost = false
	require.NoError(t, a.VisitDevices(func(int, device.Device) error { return nil }))
	require.Contains(t, skipped, 1)
}

func TestAvailableDevicesMIGModeErrorsFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		returns []nvml.Return
	}{
		{"permission denied", []nvml.Return{nvml.ERROR_NO_PERMISSION, nvml.ERROR_NO_PERMISSION}},
		{"unknown driver failure", []nvml.Return{nvml.ERROR_UNKNOWN, nvml.ERROR_UNKNOWN}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			lib := &nvmlmock.Interface{
				DeviceGetCountFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS },
				DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) {
					return &nvmlmock.Device{
						GetNameFunc:    func() (string, nvml.Return) { return "GPU", nvml.SUCCESS },
						GetMigModeFunc: func() (int, int, nvml.Return) { ret := tc.returns[calls]; calls++; return 0, 0, ret },
					}, nvml.SUCCESS
				},
			}
			skipped := map[int]struct{}{}
			a := AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib, Skipped: skipped, CheckMIGMode: true}
			called := false
			err := a.VisitDevices(func(int, device.Device) error { called = true; return nil })
			require.Error(t, err)
			require.False(t, called)
			require.Empty(t, skipped)
			require.Equal(t, 1, calls)
		})
	}
}

func TestUnknownErrorFailsClosedWithHealthyPeer(t *testing.T) {
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if i == 1 {
				return nil, nvml.ERROR_UNKNOWN
			}
			return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }}, nvml.SUCCESS
		},
	}
	a := AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib}
	err := a.VisitDevices(func(int, device.Device) error { return nil })
	require.ErrorIs(t, err, nvml.ERROR_UNKNOWN)
}

func TestUnavailableMIGModeOriginalUnknownIsNotMasked(t *testing.T) {
	calls := 0
	lib := &nvmlmock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }, GetMigModeFunc: func() (int, int, nvml.Return) {
			if i == 0 {
				return 0, 0, nvml.ERROR_NOT_SUPPORTED
			}
			calls++
			if calls == 1 {
				return 0, 0, nvml.ERROR_UNKNOWN
			}
			return 0, 0, nvml.ERROR_GPU_IS_LOST
		}}, nvml.SUCCESS
	}}
	a := AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib, CheckMIGMode: true}
	err := a.VisitDevices(func(int, device.Device) error { return nil })
	require.Error(t, err)
}

func TestAvailableDevicesNameAndMIGFailures(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		nameStatus, migStatus nvml.Return
		wantSkipped           bool
		wantErr               nvml.Return
	}{
		{"lost while reading name", nvml.ERROR_GPU_IS_LOST, nvml.SUCCESS, true, nvml.SUCCESS},
		{"name permission denied", nvml.ERROR_NO_PERMISSION, nvml.SUCCESS, false, nvml.ERROR_NO_PERMISSION},
		{"reset while reading MIG mode", nvml.SUCCESS, nvml.ERROR_RESET_REQUIRED, true, nvml.SUCCESS},
		{"unsupported MIG mode", nvml.SUCCESS, nvml.ERROR_NOT_SUPPORTED, false, nvml.SUCCESS},
		{"missing MIG symbol", nvml.SUCCESS, nvml.ERROR_FUNCTION_NOT_FOUND, false, nvml.SUCCESS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := &nvmlmock.Interface{
				DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
				DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
					nameStatus, migStatus := nvml.SUCCESS, nvml.SUCCESS
					if i == 1 {
						nameStatus, migStatus = tc.nameStatus, tc.migStatus
					}
					return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nameStatus }, GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, migStatus }}, nvml.SUCCESS
				},
			}
			skipped := map[int]struct{}{}
			a := AvailableDevices{Interface: device.New(lib, device.WithVerifySymbols(false)), NVML: lib, Skipped: skipped, CheckMIGMode: true}
			devices, err := a.GetDevices()
			if tc.wantErr != nvml.SUCCESS {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.wantSkipped {
				require.Len(t, devices, 1)
				require.Contains(t, skipped, 1)
			} else {
				require.Len(t, devices, 2)
				require.Empty(t, skipped)
			}
		})
	}
}

func TestAvailableDevicesSkipsDisplayAndReportsWrapFailure(t *testing.T) {
	lib := &nvmlmock.Interface{DeviceGetCountFunc: func() (int, nvml.Return) { return 1, nvml.SUCCESS }, DeviceGetHandleByIndexFunc: func(int) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "DGX Display", nvml.SUCCESS }}, nvml.SUCCESS
	}}
	a := AvailableDevices{Interface: device.New(lib), NVML: lib}
	devices, err := a.GetDevices()
	require.NoError(t, err)
	require.Empty(t, devices)
	lib.DeviceGetHandleByIndexFunc = func(int) (nvml.Device, nvml.Return) {
		return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return "GPU", nvml.SUCCESS }}, nvml.SUCCESS
	}
	sentinel := errors.New("cannot wrap GPU")
	a.Interface = failingDeviceLib{Interface: device.New(lib), err: sentinel}
	_, err = a.GetDevices()
	require.ErrorIs(t, err, sentinel)
}

type failingDeviceLib struct {
	device.Interface
	err error
}

func (f failingDeviceLib) NewDevice(nvml.Device) (device.Device, error) { return nil, f.err }

func TestAvailableDevicesHonorsGoNVLibSkippedDeviceOptions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		deviceName string
		options    []device.Option
		want       []int
	}{
		{name: "default skipped device", deviceName: "NVIDIA DGX Display", want: []int{1}},
		{name: "custom skipped device", deviceName: "custom display", options: []device.Option{device.WithSkippedDevices("custom display")}, want: []int{1}},
		{name: "custom option replaces default", deviceName: "NVIDIA DGX Display", options: []device.Option{device.WithSkippedDevices("custom display")}, want: []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := &nvmlmock.Interface{
				DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
				DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
					name := "compute GPU"
					if i == 0 {
						name = tc.deviceName
					}
					return &nvmlmock.Device{GetNameFunc: func() (string, nvml.Return) { return name, nvml.SUCCESS }}, nvml.SUCCESS
				},
			}
			a := AvailableDevices{Interface: device.New(lib, tc.options...), NVML: lib, DeviceOptions: tc.options}
			var indices []int
			require.NoError(t, a.VisitDevices(func(i int, _ device.Device) error { indices = append(indices, i); return nil }))
			require.Equal(t, tc.want, indices)
		})
	}
}
