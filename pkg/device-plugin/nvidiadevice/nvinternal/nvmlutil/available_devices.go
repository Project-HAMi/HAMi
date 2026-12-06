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
	case nvml.ERROR_GPU_IS_LOST, nvml.ERROR_RESET_REQUIRED, nvml.ERROR_INSUFFICIENT_POWER, nvml.ERROR_IRQ_ISSUE:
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
}

func (a AvailableDevices) VisitDevices(visit func(int, device.Device) error) error {
	count, ret := a.NVML.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return fmt.Errorf("get device count: %w", ret)
	}
	available := 0
	unavailable := 0
	for i := 0; i < count; i++ {
		raw, ret := a.NVML.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			if IsUnavailable(ret) {
				unavailable++
				if a.Skipped != nil {
					a.Skipped[i] = struct{}{}
				}
				klog.Warningf("Skipping unavailable GPU %d: %v", i, ret)
				continue
			}
			return fmt.Errorf("get device %d: %w", i, ret)
		}
		name, ret := raw.GetName()
		if ret != nvml.SUCCESS {
			if IsUnavailable(ret) {
				unavailable++
				if a.Skipped != nil {
					a.Skipped[i] = struct{}{}
				}
				klog.Warningf("Skipping unavailable GPU %d: %v", i, ret)
				continue
			}
			return fmt.Errorf("get device %d name: %w", i, ret)
		}
		// Match go-nvlib's default list of non-compute display devices.
		if name == "DGX Display" || name == "NVIDIA DGX Display" {
			continue
		}
		dev, err := a.NewDevice(raw)
		if err != nil {
			return fmt.Errorf("wrap device %d: %w", i, err)
		}
		// go-nvlib formats the NVML return value in its MIG-mode error,
		// so query it again to classify the failure without parsing text.
		// An error that cannot be confirmed as device-local remains fatal.
		if a.CheckMIGMode {
			if _, err := dev.IsMigEnabled(); err != nil {
				_, _, ret := raw.GetMigMode()
				if IsUnavailable(ret) {
					unavailable++
					if a.Skipped != nil {
						a.Skipped[i] = struct{}{}
					}
					klog.Warningf("Skipping GPU %d with unavailable MIG mode: %v", i, ret)
					continue
				}
				return fmt.Errorf("get device %d MIG mode: %w", i, err)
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

func (a AvailableDevices) VisitMigDevices(visit func(int, device.Device, int, device.MigDevice) error) error {
	return a.VisitDevices(func(i int, dev device.Device) error {
		return dev.VisitMigDevices(func(j int, mig device.MigDevice) error { return visit(i, dev, j, mig) })
	})
}
