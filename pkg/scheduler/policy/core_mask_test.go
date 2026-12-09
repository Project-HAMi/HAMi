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

package policy

import (
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/tecorigin"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// registerTeco makes the Tecorigin backend, whose Usedcores and Totalcore are
// core bit masks, visible through device.GetDevices for the test.
func registerTeco(t *testing.T) {
	t.Helper()
	prev := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = prev })
	device.DevicesMap = map[string]device.Devices{
		tecorigin.TecoDevice: tecorigin.InitTecoDevice(tecorigin.TecoConfig{}),
	}
}

// tecoCard is a 4-core card with 2 cores in use. usedMask says which ones.
func tecoCard(usedMask int64) *device.DeviceUsage {
	return &device.DeviceUsage{
		ID:           "teco-0",
		Count:        4,
		Used:         2,
		Totalcore:    0b1111,
		Usedcores:    usedMask,
		Totalmem:     1024,
		Type:         tecorigin.TecoCommonWord,
		DeviceVendor: tecorigin.TecoCommonWord,
	}
}

func TestComputeDefaultScoreCountsMaskedCores(t *testing.T) {
	registerTeco(t)
	// 2 of 4 slots and 2 of 4 cores are in use, no memory.
	want := float32(util.Weight) * (0.5 + 0.5 + 0)
	for _, mask := range []int64{0b0011, 0b1100, 0b1001} {
		ns := &NodeScore{NodeID: "n"}
		ns.ComputeDefaultScore(DeviceUsageList{DeviceLists: []*DeviceListsScore{{Device: tecoCard(mask)}}})
		if ns.Score != want {
			t.Errorf("used cores %04b: score = %v, want %v", mask, ns.Score, want)
		}
	}
}

func TestComputeScoreCountsMaskedCores(t *testing.T) {
	registerTeco(t)
	weights := util.DeviceScoringWeights{Slot: 1, Core: 1, Memory: 1}
	// No request: 2 of 4 slots and 2 of 4 cores are in use, no memory.
	want := float32(util.Weight) * (0.5 + 0.5 + 0)
	for _, mask := range []int64{0b0011, 0b1100, 0b1001} {
		ds := &DeviceListsScore{Device: tecoCard(mask)}
		ds.ComputeScore(device.ContainerDeviceRequests{}, weights)
		if ds.Score != want {
			t.Errorf("used cores %04b: score = %v, want %v", mask, ds.Score, want)
		}
	}
}

// registerNeuron makes the AWS Neuron backend, whose Usedcores and Totalcore
// are core bit masks, visible through device.GetDevices for the test.
func registerNeuron(t *testing.T) {
	t.Helper()
	prev := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = prev })
	device.DevicesMap = map[string]device.Devices{
		awsneuron.AWSNeuronDevice: awsneuron.InitAWSNeuronDevice(awsneuron.AWSNeuronConfig{}),
	}
}

// neuronCard mirrors what the AWS Neuron backend reports: a 2-core device
// with no device memory (Devmem is 0). One core is in use; usedMask says which.
func neuronCard(usedMask int64) *device.DeviceUsage {
	return &device.DeviceUsage{
		ID:           "neuron-0",
		Count:        2,
		Used:         1,
		Totalcore:    0b11,
		Usedcores:    usedMask,
		Totalmem:     0,
		Type:         awsneuron.AWSNeuronDevice,
		DeviceVendor: awsneuron.AWSNeuronCommonWord,
	}
}

func TestComputeDefaultScoreWithoutDeviceMemory(t *testing.T) {
	registerNeuron(t)
	// 1 of 2 slots and 1 of 2 cores are in use; memory is not reported.
	want := float32(util.Weight) * (0.5 + 0.5)
	for _, mask := range []int64{0b01, 0b10} {
		ns := &NodeScore{NodeID: "n"}
		ns.ComputeDefaultScore(DeviceUsageList{DeviceLists: []*DeviceListsScore{{Device: neuronCard(mask)}}})
		if ns.Score != want {
			t.Errorf("used cores %02b: score = %v, want %v", mask, ns.Score, want)
		}
	}
}

func TestComputeScoreWithoutDeviceMemory(t *testing.T) {
	registerNeuron(t)
	weights := util.DeviceScoringWeights{Slot: 1, Core: 1, Memory: 1}
	// No request: 1 of 2 slots and 1 of 2 cores are in use; memory is not reported.
	want := float32(util.Weight) * (0.5 + 0.5)
	for _, mask := range []int64{0b01, 0b10} {
		ds := &DeviceListsScore{Device: neuronCard(mask)}
		ds.ComputeScore(device.ContainerDeviceRequests{}, weights)
		if ds.Score != want {
			t.Errorf("used cores %02b: score = %v, want %v", mask, ds.Score, want)
		}
	}
}
