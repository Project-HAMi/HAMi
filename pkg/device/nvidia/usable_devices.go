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
	"fmt"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"k8s.io/klog/v2"
)

// skippedModels are the models go-nvlib's device.New skips by default.
var skippedModels = map[string]struct{}{
	"DGX Display":        {},
	"NVIDIA DGX Display": {},
}

// usableDevices walks the GPUs like go-nvlib's device.Interface, but skips a
// GPU that NVML reports as lost or needing a reset instead of failing the
// whole walk. go-nvlib returns on the first failed handle lookup, before the
// visit callback runs, so the walk reads NVML itself. Other NVML errors still
// fail, and so does a walk that finds no usable GPU.
type usableDevices struct {
	device.Interface
	nvmllib nvml.Interface
}

// NewUsableDevices wraps devicelib so its walks skip a GPU that is lost or
// needs a reset. It returns devicelib when nvmllib is nil.
func NewUsableDevices(nvmllib nvml.Interface, devicelib device.Interface) device.Interface {
	if nvmllib == nil {
		return devicelib
	}
	return &usableDevices{Interface: devicelib, nvmllib: nvmllib}
}

// VisitDevices visits each usable top-level GPU, with its NVML index.
func (u *usableDevices) VisitDevices(visit func(int, device.Device) error) error {
	count, ret := u.nvmllib.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("error getting device count: %v", ret)
	}
	usable := 0
	var skipErr error
	for i := range count {
		handle, name, ret, err := probeGPU(u.nvmllib, i)
		if err != nil {
			if !IsUnusableGPU(ret) {
				return err
			}
			klog.Warningf("Skipping GPU %d: %v", i, err)
			skipErr = err
			continue
		}
		if _, skip := skippedModels[name]; skip {
			continue
		}
		dev, err := u.NewDevice(handle)
		if err != nil {
			return fmt.Errorf("error creating new device wrapper: %v", err)
		}
		usable++
		if err := visit(i, dev); err != nil {
			return fmt.Errorf("error visiting device: %v", err)
		}
	}
	if usable == 0 && skipErr != nil {
		return fmt.Errorf("no usable GPU: %w", skipErr)
	}
	return nil
}

// GetDevices returns the usable top-level GPUs.
func (u *usableDevices) GetDevices() ([]device.Device, error) {
	var devices []device.Device
	err := u.VisitDevices(func(_ int, dev device.Device) error {
		devices = append(devices, dev)
		return nil
	})
	return devices, err
}

// probeGPU reads the calls that fail on a lost GPU: the handle, the name, and
// the MIG mode. A MIG mode error other than an unusable GPU is left to the
// caller, as go-nvlib does.
func probeGPU(lib nvml.Interface, i int) (nvml.Device, string, nvml.Return, error) {
	handle, ret := lib.DeviceGetHandleByIndex(i)
	if ret != nvml.SUCCESS {
		return nil, "", ret, fmt.Errorf("error getting device handle for index '%v': %v", i, ret)
	}
	name, ret := handle.GetName()
	if ret != nvml.SUCCESS {
		return nil, "", ret, fmt.Errorf("error getting device name for index '%v': %v", i, ret)
	}
	if _, _, ret := handle.GetMigMode(); IsUnusableGPU(ret) {
		return nil, "", ret, fmt.Errorf("error getting MIG mode for index '%v': %v", i, ret)
	}
	return handle, name, nvml.SUCCESS, nil
}

// VisitMigDevices visits each MIG device on the usable GPUs.
func (u *usableDevices) VisitMigDevices(visit func(int, device.Device, int, device.MigDevice) error) error {
	return u.VisitDevices(func(i int, dev device.Device) error {
		return dev.VisitMigDevices(func(j int, mig device.MigDevice) error {
			return visit(i, dev, j, mig)
		})
	})
}

// VisitMigProfiles visits each unique MIG profile on the usable GPUs.
func (u *usableDevices) VisitMigProfiles(visit func(device.MigProfile) error) error {
	visited := make(map[string]bool)
	return u.VisitDevices(func(_ int, dev device.Device) error {
		return dev.VisitMigProfiles(func(p device.MigProfile) error {
			if visited[p.String()] {
				return nil
			}
			if err := visit(p); err != nil {
				return err
			}
			visited[p.String()] = true
			return nil
		})
	})
}
