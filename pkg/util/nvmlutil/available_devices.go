/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */

package nvmlutil

import (
	"fmt"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"k8s.io/klog/v2"
)

// IsUnavailable identifies NVML errors that make an individual GPU unusable.
func IsUnavailable(ret nvml.Return) bool {
	switch ret {
	case nvml.ERROR_GPU_IS_LOST, nvml.ERROR_RESET_REQUIRED, nvml.ERROR_INSUFFICIENT_POWER, nvml.ERROR_IRQ_ISSUE, nvml.ERROR_UNKNOWN:
		return true
	default:
		return false
	}
}

// AvailableDevices retains the physical NVML index when a device cannot be opened.
// Other errors remain fatal: a partial inventory must not disguise a configuration
// or driver failure as a healthy device list.
type AvailableDevices struct {
	device.Interface
	NVML nvml.Interface
	// Skipped accumulates unavailable indices for the duration of one discovery.
	Skipped      map[int]struct{}
	CheckMIGMode bool
	// DeviceOptions are forwarded to go-nvlib's per-device skip check.
	DeviceOptions []device.Option
}

func (a AvailableDevices) skipUnavailable(index int, ret nvml.Return, unavailable *int) bool {
	if !IsUnavailable(ret) {
		return false
	}
	*unavailable++
	if a.Skipped != nil {
		a.Skipped[index] = struct{}{}
	}
	klog.Warningf("Skipping unavailable GPU %d: %v", index, ret)
	return true
}

// singleDeviceNVML lets go-nvlib apply its own skipped-device options to one
// preflighted handle without losing its physical index in the outer loop.
type singleDeviceNVML struct {
	nvml.Interface
	dev nvml.Device
}

func (s singleDeviceNVML) DeviceGetCount() (int, nvml.Return) { return 1, nvml.SUCCESS }
func (s singleDeviceNVML) DeviceGetHandleByIndex(int) (nvml.Device, nvml.Return) {
	return s.dev, nvml.SUCCESS
}

type namedDevice struct {
	nvml.Device
	name string
}

func (d namedDevice) GetName() (string, nvml.Return) { return d.name, nvml.SUCCESS }

func (a AvailableDevices) VisitDevices(visit func(int, device.Device) error) error {
	count, ret := a.NVML.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("get device count: %w", ret)
	}
	available := 0
	unavailable := 0
	for i := range count {
		raw, ret := a.NVML.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			if a.skipUnavailable(i, ret, &unavailable) {
				continue
			}
			return fmt.Errorf("get device %d: %w", i, ret)
		}
		name, ret := raw.GetName()
		if ret != nvml.SUCCESS {
			if a.skipUnavailable(i, ret, &unavailable) {
				continue
			}
			return fmt.Errorf("get device %d name: %w", i, ret)
		}
		included := false
		checker := device.New(singleDeviceNVML{Interface: a.NVML, dev: namedDevice{Device: raw, name: name}}, a.DeviceOptions...)
		if err := checker.VisitDevices(func(int, device.Device) error { included = true; return nil }); err != nil {
			return fmt.Errorf("check device %d: %w", i, err)
		}
		if !included {
			continue
		}
		dev, err := a.NewDevice(raw)
		if err != nil {
			return fmt.Errorf("wrap device %d: %w", i, err)
		}
		if a.CheckMIGMode {
			_, _, ret := raw.GetMigMode()
			if ret != nvml.SUCCESS && ret != nvml.ERROR_NOT_SUPPORTED && ret != nvml.ERROR_FUNCTION_NOT_FOUND {
				if a.skipUnavailable(i, ret, &unavailable) {
					continue
				}
				return fmt.Errorf("get device %d MIG mode: %w", i, ret)
			}
		}
		available++
		if err := visit(i, dev); err != nil {
			return fmt.Errorf("visit device %d: %w", i, err)
		}
	}
	if unavailable > 0 && available == 0 {
		return fmt.Errorf("no accessible compute devices among %d NVML devices", count)
	}
	return nil
}

// GetDevices applies the same availability checks to callers using list discovery.
func (a AvailableDevices) GetDevices() ([]device.Device, error) {
	var devices []device.Device
	err := a.VisitDevices(func(_ int, dev device.Device) error {
		devices = append(devices, dev)
		return nil
	})
	return devices, err
}

func (a AvailableDevices) VisitMigDevices(visit func(int, device.Device, int, device.MigDevice) error) error {
	return a.VisitDevices(func(i int, dev device.Device) error {
		return dev.VisitMigDevices(func(j int, mig device.MigDevice) error { return visit(i, dev, j, mig) })
	})
}

// VisitMigProfiles discovers unique profiles without revisiting unavailable GPUs.
func (a AvailableDevices) VisitMigProfiles(visit func(device.MigProfile) error) error {
	visited := make(map[string]bool)
	return a.VisitDevices(func(_ int, dev device.Device) error {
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
