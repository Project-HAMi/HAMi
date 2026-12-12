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

package nvidia

import (
	"errors"
	"testing"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"
)

// gpuLib returns an NVML mock with one device per name. A device whose name
// is empty fails the name lookup with nameRet.
func gpuLib(count int, names map[int]string, faulty map[int]nvml.Return) nvml.Interface {
	return &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return count, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			if ret, ok := faulty[i]; ok && ret != nvml.SUCCESS {
				return nil, ret
			}
			name, ok := names[i]
			if !ok {
				name = "NVIDIA A100-SXM4-80GB"
			}
			return &nvmlmock.Device{
				GetNameFunc:    func() (string, nvml.Return) { return name, nvml.SUCCESS },
				GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			}, nvml.SUCCESS
		},
	}
}

func TestNewUsableDevicesReturnsDevicelibWithoutNVML(t *testing.T) {
	lib := device.New(gpuLib(0, nil, nil), device.WithVerifySymbols(false))
	require.Equal(t, lib, NewUsableDevices(nil, lib))
}

func TestUsableDevicesVisitDevicesSkipsUnusableGPU(t *testing.T) {
	lib := gpuLib(4, map[int]string{2: "NVIDIA DGX Display"}, map[int]nvml.Return{
		1: nvml.ERROR_GPU_IS_LOST,
	})
	u := NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false)))

	var visited []int
	require.NoError(t, u.VisitDevices(func(i int, _ device.Device) error {
		visited = append(visited, i)
		return nil
	}))
	require.Equal(t, []int{0, 3}, visited)

	devs, err := u.GetDevices()
	require.NoError(t, err)
	require.Len(t, devs, 2)
}

func TestUsableDevicesSkipsGPUWithUnusableName(t *testing.T) {
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 2, nvml.SUCCESS },
		DeviceGetHandleByIndexFunc: func(i int) (nvml.Device, nvml.Return) {
			return &nvmlmock.Device{
				GetNameFunc: func() (string, nvml.Return) {
					if i == 0 {
						return "", nvml.ERROR_RESET_REQUIRED
					}
					return "NVIDIA A100-SXM4-80GB", nvml.SUCCESS
				},
				GetMigModeFunc: func() (int, int, nvml.Return) { return 0, 0, nvml.ERROR_NOT_SUPPORTED },
			}, nvml.SUCCESS
		},
	}
	u := NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false)))
	devs, err := u.GetDevices()
	require.NoError(t, err)
	require.Len(t, devs, 1)
}

func TestUsableDevicesFailsOnOtherErrors(t *testing.T) {
	lib := gpuLib(2, nil, map[int]nvml.Return{1: nvml.ERROR_NO_PERMISSION})
	u := NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false)))
	err := u.VisitDevices(func(int, device.Device) error { return nil })
	require.ErrorContains(t, err, "error getting device handle for index '1'")
}

func TestUsableDevicesFailsWithoutUsableGPU(t *testing.T) {
	lib := gpuLib(2, nil, map[int]nvml.Return{
		0: nvml.ERROR_GPU_IS_LOST,
		1: nvml.ERROR_GPU_IS_LOST,
	})
	u := NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false)))
	err := u.VisitDevices(func(int, device.Device) error { return nil })
	require.ErrorContains(t, err, "no usable GPU")
}

func TestUsableDevicesEmptyNodeIsNotAnError(t *testing.T) {
	lib := gpuLib(0, nil, nil)
	u := NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false)))
	devs, err := u.GetDevices()
	require.NoError(t, err)
	require.Empty(t, devs)
}

func TestUsableDevicesFailsOnDeviceCountError(t *testing.T) {
	lib := &nvmlmock.Interface{
		DeviceGetCountFunc: func() (int, nvml.Return) { return 0, nvml.ERROR_UNINITIALIZED },
	}
	u := NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false)))
	require.ErrorContains(t, u.VisitDevices(func(int, device.Device) error { return nil }), "error getting device count")
}

func TestUsableDevicesStopsOnVisitError(t *testing.T) {
	lib := gpuLib(2, nil, nil)
	u := NewUsableDevices(lib, device.New(lib, device.WithVerifySymbols(false)))
	err := u.VisitDevices(func(int, device.Device) error { return errors.New("boom") })
	require.ErrorContains(t, err, "error visiting device: boom")
}

// fakeMigDevice is a device whose MIG walks are scripted.
type fakeMigDevice struct {
	device.Device
	profiles []string
	migs     int
}

func (f fakeMigDevice) VisitMigDevices(visit func(int, device.MigDevice) error) error {
	for j := 0; j < f.migs; j++ {
		if err := visit(j, nil); err != nil {
			return err
		}
	}
	return nil
}

func (f fakeMigDevice) VisitMigProfiles(visit func(device.MigProfile) error) error {
	for _, p := range f.profiles {
		if err := visit(fakeProfile(p)); err != nil {
			return err
		}
	}
	return nil
}

type fakeProfile string

func (p fakeProfile) String() string                      { return string(p) }
func (p fakeProfile) GetInfo() device.MigProfileInfo      { return device.MigProfileInfo{} }
func (p fakeProfile) Equals(other device.MigProfile) bool { return p.String() == other.String() }
func (p fakeProfile) Matches(profile string) bool         { return string(p) == profile }

// fakeInterface wraps a device.Interface and returns fakeMigDevice values.
type fakeInterface struct {
	device.Interface
	perDevice []fakeMigDevice
}

func (f fakeInterface) NewDevice(nvml.Device) (device.Device, error) {
	return f.perDevice[0], nil
}

func TestUsableDevicesVisitMigDevices(t *testing.T) {
	lib := gpuLib(2, nil, map[int]nvml.Return{1: nvml.ERROR_GPU_IS_LOST})
	u := &usableDevices{
		Interface: fakeInterface{perDevice: []fakeMigDevice{{migs: 2}}},
		nvmllib:   lib,
	}
	var got [][2]int
	require.NoError(t, u.VisitMigDevices(func(i int, _ device.Device, j int, _ device.MigDevice) error {
		got = append(got, [2]int{i, j})
		return nil
	}))
	require.Equal(t, [][2]int{{0, 0}, {0, 1}}, got)

	err := u.VisitMigDevices(func(int, device.Device, int, device.MigDevice) error {
		return errors.New("stop")
	})
	require.ErrorContains(t, err, "stop")
}

func TestUsableDevicesVisitMigProfilesDeduplicates(t *testing.T) {
	lib := gpuLib(2, nil, nil)
	u := &usableDevices{
		Interface: fakeInterface{perDevice: []fakeMigDevice{{profiles: []string{"1g.10gb", "2g.20gb"}}}},
		nvmllib:   lib,
	}
	var got []string
	require.NoError(t, u.VisitMigProfiles(func(p device.MigProfile) error {
		got = append(got, p.String())
		return nil
	}))
	require.Equal(t, []string{"1g.10gb", "2g.20gb"}, got)

	err := u.VisitMigProfiles(func(device.MigProfile) error { return errors.New("stop") })
	require.ErrorContains(t, err, "stop")
}
