/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */

/*
 * Licensed to NVIDIA CORPORATION under one or more contributor
 * license agreements. See the NOTICE file distributed with
 * this work for additional information regarding copyright
 * ownership. NVIDIA CORPORATION licenses this file to you under
 * the Apache License, Version 2.0 (the "License"); you may
 * not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

/*
 * Modifications Copyright The HAMi Authors. See
 * GitHub history for details.
 */

package rm

import (
	"fmt"

	"github.com/NVIDIA/go-gpuallocator/gpuallocator"
	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	"github.com/NVIDIA/go-nvlib/pkg/nvlib/info"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/nvmlutil"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"k8s.io/klog/v2"

	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
)

type nvmlResourceManager struct {
	resourceManager
	nvml nvml.Interface
}

var _ ResourceManager = (*nvmlResourceManager)(nil)

// NewNVMLResourceManagers returns a set of ResourceManagers, one for each NVML resource in 'config'.
func NewNVMLResourceManagers(infolib info.Interface, nvmllib nvml.Interface, devicelib device.Interface, config *spec.Config) ([]ResourceManager, error) {
	ret := nvmllib.Init()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("failed to initialize NVML: %v", ret)
	}
	defer func() {
		ret := nvmllib.Shutdown()
		if ret != nvml.SUCCESS {
			klog.Infof("Error shutting down NVML: %v", ret)
		}
	}()

	skipped := make(map[int]struct{})
	unavailable := &unavailableDevices{indices: skipped, lostUUID: func(uuid string) bool {
		_, ret := nvmllib.DeviceGetHandleByUUID(uuid)
		return nvmlutil.IsUnavailable(ret)
	}}
	deviceMap, err := newDeviceMap(infolib, nvmlutil.AvailableDevices{Interface: devicelib, NVML: nvmllib, Skipped: skipped, CheckMIGMode: true}, config, unavailable)
	if err != nil {
		return nil, fmt.Errorf("error building device map: %v", err)
	}

	var rms []ResourceManager
	for resourceName, devices := range deviceMap {
		if len(devices) == 0 {
			continue
		}
		for key, value := range devices {
			if nvidia.FilterDeviceToRegister(value.ID, value.Index) {
				klog.V(5).InfoS("Filtering device", "device", value.ID)
				delete(devices, key)
			}
		}
		r := &nvmlResourceManager{
			resourceManager: resourceManager{
				config:   config,
				resource: resourceName,
				devices:  devices,
			},
			nvml: nvmllib,
		}
		rms = append(rms, r)
	}

	return rms, nil
}

// GetPreferredAllocation runs an allocation algorithm over the inputs.
// The algorithm chosen is based both on the incoming set of available devices and various config settings.
func (r *nvmlResourceManager) GetPreferredAllocation(available, required []string, size int) ([]string, error) {
	return r.getPreferredAllocation(available, required, size)
}

// GetDevicePaths returns the required and optional device nodes for the requested resources
func (r *nvmlResourceManager) GetDevicePaths(ids []string) []string {
	paths := []string{
		"/dev/nvidiactl",
		"/dev/nvidia-uvm",
		"/dev/nvidia-uvm-tools",
		"/dev/nvidia-modeset",
	}

	return append(paths, r.Devices().Subset(ids).GetPaths()...)
}

// CheckHealth performs health checks on a set of devices, writing to the 'unhealthy' channel with any unhealthy devices
func (r *nvmlResourceManager) CheckHealth(stop <-chan interface{}, unhealthy chan<- *Device, disableNVML <-chan bool, ackDisableHealthChecks chan<- bool) error {
	for {
		// first check if disableNVML channel signal is pass close into checkHealth function
		// if signal is pass close, return error "close signal received"
		err := r.checkHealth(stop, r.devices, unhealthy, disableNVML)
		// checkHealth returns nil when health checks are disabled or on shutdown.
		if err != nil && err.Error() == "close signal received" {
			select {
			case ackDisableHealthChecks <- true:
			case <-stop:
				return nil
			}
			klog.Info("Check Health has been closed")
			// when disableNVML channel signal is pass restart, continue to restart checkHealth function
			// when disableNVML channel signal is not pass restart, wait for restart signal
			select {
			case <-disableNVML:
			case <-stop:
				return nil
			}
			klog.Info("Restarting Check Health")
			continue

		}
		return err
	}
}

// getPreferredAllocation runs an allocation algorithm over the inputs.
// The algorithm chosen is based both on the incoming set of available devices and various config settings.
func (r *nvmlResourceManager) getPreferredAllocation(available, required []string, size int) ([]string, error) {
	// If all of the available devices are full GPUs without replicas, then
	// calculate an aligned allocation across those devices.
	if r.Devices().AlignedAllocationSupported() && !AnnotatedIDs(available).AnyHasAnnotations() {
		return r.alignedAlloc(available, required, size)
	}

	// Otherwise, distribute them evenly across all replicated GPUs
	return r.distributedAlloc(available, required, size)
}

// alignedAlloc shells out to the alignedAllocationPolicy that is set in
// order to calculate the preferred allocation.
func (r *nvmlResourceManager) alignedAlloc(available, required []string, size int) ([]string, error) {
	var devices []string

	linkedDevices, err := gpuallocator.NewDevices(
		gpuallocator.WithNvmlLib(r.nvml),
		gpuallocator.WithDeviceLib(nvmlutil.AvailableDevices{Interface: device.New(r.nvml), NVML: r.nvml, CheckMIGMode: true}),
	)
	if err != nil {
		return nil, fmt.Errorf("unable to get device link information: %w", err)
	}

	availableDevices, err := linkedDevices.Filter(available)
	if err != nil {
		return nil, fmt.Errorf("unable to retrieve list of available devices: %v", err)
	}

	requiredDevices, err := linkedDevices.Filter(required)
	if err != nil {
		return nil, fmt.Errorf("unable to retrieve list of required devices: %v", err)
	}

	allocatedDevices := gpuallocator.NewBestEffortPolicy().Allocate(availableDevices, requiredDevices, size)
	for _, device := range allocatedDevices {
		devices = append(devices, device.UUID)
	}

	return devices, nil
}
