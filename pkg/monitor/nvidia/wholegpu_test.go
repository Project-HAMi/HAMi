/*
Copyright 2025 The HAMi Authors.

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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	mock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Project-HAMi/HAMi/pkg/device"
	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	v1 "github.com/Project-HAMi/HAMi/pkg/monitor/nvidia/v1"
)

// wholeGPUAnnotation encodes ctrDevs the same way the device plugin does,
// one entry per container in order, and returns it under the annotation key
// reconcileWholeGPU reads.
func wholeGPUAnnotation(ctrDevs ...device.ContainerDevices) map[string]string {
	return map[string]string{nv.AllocatedDevicesAnnotation: device.EncodePodSingleDevice(device.PodSingleDevice(ctrDevs))}
}

func Test_containerNameByIndex(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init-a"}, {Name: "init-b"}},
			Containers:     []corev1.Container{{Name: "main-a"}, {Name: "main-b"}},
		},
	}

	tests := []struct {
		name     string
		idx      int
		wantName string
		wantOK   bool
	}{
		{"negative index", -1, "", false},
		{"first init container", 0, "init-a", true},
		{"second init container", 1, "init-b", true},
		{"first regular container", 2, "main-a", true},
		{"second regular container", 3, "main-b", true},
		{"one past the last container", 4, "", false},
		{"far out of range", 99, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			name, ok := containerNameByIndex(pod, tc.idx)
			assert.Equal(t, ok, tc.wantOK)
			assert.Equal(t, name, tc.wantName)
		})
	}

	t.Run("no init containers", func(t *testing.T) {
		p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "only"}}}}
		name, ok := containerNameByIndex(p, 0)
		assert.Equal(t, ok, true)
		assert.Equal(t, name, "only")
	})
}

func Test_evaluateContainerWholeGPU(t *testing.T) {
	// physOK pretends every UUID carries exactly 8000 MiB of physical memory.
	physOK := func(string) (int64, bool) { return 8000, true }

	// verdict adapts evaluateContainerWholeGPU for assertions that only
	// care about the verdict itself.
	verdict := func(ctrDevs device.ContainerDevices, nodeDevs map[string]*device.DeviceInfo, physMiB func(string) (int64, bool)) wholeGPUVerdict {
		got, _ := evaluateContainerWholeGPU(ctrDevs, nodeDevs, physMiB)
		return got
	}

	t.Run("no devices is not a whole GPU", func(t *testing.T) {
		got := verdict(device.ContainerDevices{}, map[string]*device.DeviceInfo{}, physOK)
		assert.Equal(t, got, notWholeGPU)
	})

	t.Run("full memory allocation on a non-MIG device is confirmed", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), confirmedWholeGPU)
	})

	t.Run("full memory allocation without explicit core request is confirmed", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 0}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), confirmedWholeGPU)
	})

	t.Run("MIG profile core count is not read as a partial core request", func(t *testing.T) {
		// MIG hands out the profile's physical SM count (14 for 1g.10gb) rather
		// than the 100-percent marker, so checking it against WholeGPUUsedCores
		// would reject every instance as a partial allocation.
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 14}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Mode: nv.MigMode}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), confirmedWholeGPU)
	})

	t.Run("unrequested cores do not rescue a core over-subscribed registry", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 0}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 300, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})

	t.Run("over-allocation beyond registered memory is not a whole GPU", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 9000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})

	t.Run("MIG instance is whole even when cores were requested explicitly", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Mode: nv.MigMode}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), confirmedWholeGPU)
	})

	t.Run("fractional memory allocation is not a whole GPU", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 2000}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})

	t.Run("unknown UUID with no other verdict is indeterminate", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-unregistered", Usedmem: 8000}}
		got, cause := evaluateContainerWholeGPU(ctrDevs, map[string]*device.DeviceInfo{}, physOK)
		assert.Equal(t, got, indeterminate)
		assert.Equal(t, cause, causeRegistryMiss)
	})

	t.Run("a confirmed not-whole verdict takes priority over an unknown UUID elsewhere", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{
			{UUID: "GPU-unregistered", Usedmem: 8000},
			{UUID: "GPU-fractional", Usedmem: 1000},
		}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-fractional": {ID: "GPU-fractional", Devmem: 8000, Devcore: 100, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})

	t.Run("multi-device container confirmed only when every device is whole", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{
			{UUID: "GPU-1", Usedmem: 8000, Usedcores: 100},
			{UUID: "GPU-2", Usedmem: 8000, Usedcores: 100},
		}
		nodeDevs := map[string]*device.DeviceInfo{
			"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""},
			"GPU-2": {ID: "GPU-2", Devmem: 8000, Devcore: 100, Mode: ""},
		}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), confirmedWholeGPU)
	})

	t.Run("memory over-subscribed registry is not a whole GPU", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 12000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 12000, Devcore: 100, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})

	t.Run("core over-subscribed registry is not a whole GPU", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 300, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})

	t.Run("unreadable physical memory is indeterminate, not failed closed", func(t *testing.T) {
		physFail := func(string) (int64, bool) { return 0, false }
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}
		got, cause := evaluateContainerWholeGPU(ctrDevs, nodeDevs, physFail)
		assert.Equal(t, got, indeterminate)
		assert.Equal(t, cause, causePhysUnreadable)
	})

	t.Run("registry miss outranks physical read failure for the pending cause", func(t *testing.T) {
		physFail := func(string) (int64, bool) { return 0, false }
		ctrDevs := device.ContainerDevices{
			{UUID: "GPU-unregistered", Usedmem: 8000, Usedcores: 100},
			{UUID: "GPU-1", Usedmem: 8000, Usedcores: 100},
		}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}
		got, cause := evaluateContainerWholeGPU(ctrDevs, nodeDevs, physFail)
		assert.Equal(t, got, indeterminate)
		assert.Equal(t, cause, causeRegistryMiss)
	})

	t.Run("MIG instance allocation below the instance memory is not whole", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 4000}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Mode: nv.MigMode}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})

	t.Run("MIG instance does not depend on reading physical memory", func(t *testing.T) {
		// The registry already carries the instance's own memory, so an NVML read
		// failure must not leave the verdict pending.
		physFail := func(string) (int64, bool) { return 0, false }
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Mode: nv.MigMode}}
		got, cause := evaluateContainerWholeGPU(ctrDevs, nodeDevs, physFail)
		assert.Equal(t, got, confirmedWholeGPU)
		assert.Equal(t, cause, causeNotIndeterminate)
	})

	t.Run("nil physical probe classifies without NVML instead of panicking", func(t *testing.T) {
		// The dry-run report classifies before touching NVML and passes no probe.
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 8000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}
		got, cause := evaluateContainerWholeGPU(ctrDevs, nodeDevs, nil)
		assert.Equal(t, got, confirmedWholeGPU)
		assert.Equal(t, cause, causeNotIndeterminate)
	})

	t.Run("nil physical probe cannot detect memory scaling", func(t *testing.T) {
		// Accepted trade-off of going probe-free: without a physical reading an
		// over-subscribed registry is indistinguishable from a whole card. The
		// same fixture is rejected above once physOK can see the real memory.
		ctrDevs := device.ContainerDevices{{UUID: "GPU-1", Usedmem: 12000, Usedcores: 100}}
		nodeDevs := map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 12000, Devcore: 100, Mode: ""}}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, nil), confirmedWholeGPU)
	})

	t.Run("a shared device beside a MIG instance keeps the container not whole", func(t *testing.T) {
		ctrDevs := device.ContainerDevices{
			{UUID: "GPU-1", Usedmem: 8000},
			{UUID: "GPU-2", Usedmem: 2000, Usedcores: 100},
		}
		nodeDevs := map[string]*device.DeviceInfo{
			"GPU-1": {ID: "GPU-1", Devmem: 8000, Mode: nv.MigMode},
			"GPU-2": {ID: "GPU-2", Devmem: 8000, Devcore: 100, Mode: ""},
		}
		assert.Equal(t, verdict(ctrDevs, nodeDevs, physOK), notWholeGPU)
	})
}

func Test_wholeGPUUsage_deviceMethods(t *testing.T) {
	newHandle := func(mem nvml.Memory, memRet nvml.Return, utilization nvml.Utilization, utilRet nvml.Return) *mock.Device {
		return &mock.Device{
			GetMemoryInfoFunc:       func() (nvml.Memory, nvml.Return) { return mem, memRet },
			GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return utilization, utilRet },
			// DeviceSmUtil probes MIG ownership on every call, so the mock must
			// answer it. false keeps these cases on the plain utilization path.
			IsMigDeviceHandleFunc: func() (bool, nvml.Return) { return false, nvml.SUCCESS },
		}
	}

	t.Run("DeviceMax and DeviceNum report the UUID count", func(t *testing.T) {
		u := &wholeGPUUsage{uuids: []string{"a", "b", "c"}}
		assert.Equal(t, u.DeviceMax(), 3)
		assert.Equal(t, u.DeviceNum(), 3)
	})

	t.Run("unsupported metrics are always zero", func(t *testing.T) {
		u := &wholeGPUUsage{uuids: []string{"GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}}
		assert.Equal(t, u.DeviceMemoryContextSize(0), uint64(0))
		assert.Equal(t, u.DeviceMemoryModuleSize(0), uint64(0))
		assert.Equal(t, u.DeviceMemoryBufferSize(0), uint64(0))
		assert.Equal(t, u.DeviceMemoryOffset(0), uint64(0))
		assert.Equal(t, u.LastKernelTime(), int64(0))
		assert.Equal(t, u.GetPriority(), 0)
		assert.Equal(t, u.GetRecentKernel(), int32(0))
		assert.Equal(t, u.GetUtilizationSwitch(), int32(0))
	})

	t.Run("setters are no-ops and never panic", func(t *testing.T) {
		u := &wholeGPUUsage{}
		u.SetDeviceSmLimit(123)
		u.SetDeviceMemoryLimit(456)
		u.SetRecentKernel(1)
		u.SetUtilizationSwitch(1)
	})

	t.Run("IsValidUUID checks length and bounds", func(t *testing.T) {
		u := &wholeGPUUsage{uuids: []string{"GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "short"}}
		assert.Assert(t, u.IsValidUUID(0))
		assert.Assert(t, !u.IsValidUUID(1))
		assert.Assert(t, !u.IsValidUUID(-1))
		assert.Assert(t, !u.IsValidUUID(2))
	})

	t.Run("DeviceUUID returns the uuid or empty string out of range", func(t *testing.T) {
		u := &wholeGPUUsage{uuids: []string{"GPU-1"}}
		assert.Equal(t, u.DeviceUUID(0), "GPU-1")
		assert.Equal(t, u.DeviceUUID(-1), "")
		assert.Equal(t, u.DeviceUUID(1), "")
	})

	t.Run("DeviceMemoryTotal reports bytes used, DeviceMemoryLimit reports capacity", func(t *testing.T) {
		u := &wholeGPUUsage{
			uuids: []string{"GPU-1"},
			nvmllib: &mock.Interface{
				DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
					return newHandle(nvml.Memory{Used: 4096, Total: 8192}, nvml.SUCCESS, nvml.Utilization{}, nvml.SUCCESS), nvml.SUCCESS
				},
			},
		}
		assert.Equal(t, u.DeviceMemoryTotal(0), uint64(4096))
		assert.Equal(t, u.DeviceMemoryLimit(0), uint64(8192))
	})

	t.Run("DeviceSmUtil reports GPU utilization percentage", func(t *testing.T) {
		u := &wholeGPUUsage{
			uuids: []string{"GPU-1"},
			nvmllib: &mock.Interface{
				DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
					return newHandle(nvml.Memory{}, nvml.SUCCESS, nvml.Utilization{Gpu: 42}, nvml.SUCCESS), nvml.SUCCESS
				},
			},
		}
		assert.Equal(t, u.DeviceSmUtil(0), uint64(42))
	})

	t.Run("handle lookup failure yields zero values, not a panic", func(t *testing.T) {
		u := &wholeGPUUsage{
			uuids: []string{"GPU-1"},
			nvmllib: &mock.Interface{
				DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
					return nil, nvml.ERROR_NOT_SUPPORTED
				},
			},
		}
		assert.Equal(t, u.DeviceMemoryTotal(0), uint64(0))
		assert.Equal(t, u.DeviceMemoryLimit(0), uint64(0))
		assert.Equal(t, u.DeviceSmUtil(0), uint64(0))
	})

	t.Run("memory and utilization query failure yields zero", func(t *testing.T) {
		u := &wholeGPUUsage{
			uuids: []string{"GPU-1"},
			nvmllib: &mock.Interface{
				DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
					return newHandle(nvml.Memory{Used: 999, Total: 999}, nvml.ERROR_NOT_SUPPORTED, nvml.Utilization{Gpu: 99}, nvml.ERROR_NOT_SUPPORTED), nvml.SUCCESS
				},
			},
		}
		assert.Equal(t, u.DeviceMemoryTotal(0), uint64(0))
		assert.Equal(t, u.DeviceMemoryLimit(0), uint64(0))
		assert.Equal(t, u.DeviceSmUtil(0), uint64(0))
	})

	t.Run("out of range index never touches NVML", func(t *testing.T) {
		u := &wholeGPUUsage{uuids: []string{"GPU-1"}}
		assert.Equal(t, u.DeviceMemoryTotal(5), uint64(0))
		assert.Equal(t, u.DeviceMemoryLimit(-1), uint64(0))
		assert.Equal(t, u.DeviceSmUtil(5), uint64(0))
	})

	// migUsage wraps handle in a usage view whose only device is a MIG
	// instance. collector may be nil to model DCGM being unavailable.
	migUsage := func(handle nvml.Device, collector *dcgmWholeGPUCollector) *wholeGPUUsage {
		return &wholeGPUUsage{
			uuids:   []string{"MIG-GPU-parent/3/0"},
			nvmllib: &mock.Interface{DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return handle, nvml.SUCCESS }},
			dcgm:    collector,
		}
	}
	// A collector that is already initialized, so no case brings up a real
	// embedded host engine.
	migCollector := func() *dcgmWholeGPUCollector { return newMigTestCollector(nil) }

	t.Run("MIG utilization comes from DCGM at instance granularity", func(t *testing.T) {
		parent := &mock.Device{GetUUIDFunc: func() (string, nvml.Return) { return "GPU-parent", nvml.SUCCESS }}
		handle := &mock.Device{
			IsMigDeviceHandleFunc:                  func() (bool, nvml.Return) { return true, nvml.SUCCESS },
			GetGpuInstanceIdFunc:                   func() (int, nvml.Return) { return 3, nvml.SUCCESS },
			GetDeviceHandleFromMigDeviceHandleFunc: func() (nvml.Device, nvml.Return) { return parent, nvml.SUCCESS },
			// The MIG path must never fall back to whole-device NVML rates,
			// which would report the parent card's usage for one instance.
			GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{Gpu: 99}, nvml.SUCCESS },
		}
		collector := newMigTestCollector(&fakeLatestValuesQuerier{vals: []dcgm.FieldValue_v1{
			{FieldID: dcgm.DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO, FieldType: dcgm.DCGM_FT_DOUBLE, Status: 0, Value: dcgmDoubleBytes(0.42)},
		}})
		seedMigHierarchy(collector, "GPU-parent", 3, 11)
		assert.Equal(t, migUsage(handle, collector).DeviceSmUtil(0), uint64(42))
	})

	t.Run("MIG device with no DCGM collector yields zero", func(t *testing.T) {
		handle := &mock.Device{IsMigDeviceHandleFunc: func() (bool, nvml.Return) { return true, nvml.SUCCESS }}
		assert.Equal(t, migUsage(handle, nil).DeviceSmUtil(0), uint64(0))
	})

	t.Run("MIG instance id lookup failure yields zero", func(t *testing.T) {
		handle := &mock.Device{
			IsMigDeviceHandleFunc: func() (bool, nvml.Return) { return true, nvml.SUCCESS },
			GetGpuInstanceIdFunc:  func() (int, nvml.Return) { return 0, nvml.ERROR_NOT_SUPPORTED },
		}
		assert.Equal(t, migUsage(handle, migCollector()).DeviceSmUtil(0), uint64(0))
	})

	t.Run("MIG parent handle lookup failure yields zero", func(t *testing.T) {
		handle := &mock.Device{
			IsMigDeviceHandleFunc:                  func() (bool, nvml.Return) { return true, nvml.SUCCESS },
			GetGpuInstanceIdFunc:                   func() (int, nvml.Return) { return 3, nvml.SUCCESS },
			GetDeviceHandleFromMigDeviceHandleFunc: func() (nvml.Device, nvml.Return) { return nil, nvml.ERROR_NOT_SUPPORTED },
		}
		assert.Equal(t, migUsage(handle, migCollector()).DeviceSmUtil(0), uint64(0))
	})

	t.Run("MIG parent UUID failure yields zero", func(t *testing.T) {
		parent := &mock.Device{GetUUIDFunc: func() (string, nvml.Return) { return "", nvml.ERROR_NOT_SUPPORTED }}
		handle := &mock.Device{
			IsMigDeviceHandleFunc:                  func() (bool, nvml.Return) { return true, nvml.SUCCESS },
			GetGpuInstanceIdFunc:                   func() (int, nvml.Return) { return 3, nvml.SUCCESS },
			GetDeviceHandleFromMigDeviceHandleFunc: func() (nvml.Device, nvml.Return) { return parent, nvml.SUCCESS },
		}
		assert.Equal(t, migUsage(handle, migCollector()).DeviceSmUtil(0), uint64(0))
	})

	t.Run("an unsupported MIG probe falls back to NVML utilization", func(t *testing.T) {
		// Old drivers reject IsMigDeviceHandle outright; the device is then
		// treated as a plain GPU rather than silently reporting zero.
		handle := &mock.Device{
			IsMigDeviceHandleFunc:   func() (bool, nvml.Return) { return false, nvml.ERROR_NOT_SUPPORTED },
			GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{Gpu: 42}, nvml.SUCCESS },
		}
		assert.Equal(t, migUsage(handle, migCollector()).DeviceSmUtil(0), uint64(42))
	})
}

func TestContainerUsageForPod(t *testing.T) {
	const used, limit = 6000, 8000
	card := &mock.Device{
		GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
			return nvml.Memory{Used: used, Total: limit}, nvml.SUCCESS
		},
		IsMigDeviceHandleFunc:   func() (bool, nvml.Return) { return false, nvml.SUCCESS },
		GetUtilizationRatesFunc: func() (nvml.Utilization, nvml.Return) { return nvml.Utilization{Gpu: 90}, nvml.SUCCESS },
	}
	lib := &mock.Interface{DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) { return card, nvml.SUCCESS }}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	waiting := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}
	terminated := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}

	tests := []struct {
		name              string
		status            corev1.PodStatus
		initUses, appUses bool
	}{
		{"init container runs", corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", State: running}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "app", State: waiting}},
		}, true, false},
		{"app runs after the init container", corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", State: terminated}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "app", State: running}},
		}, false, true},
		{"no status yet", corev1.PodStatus{}, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: tc.status}
			for name, counts := range map[string]bool{"init": tc.initUses, "app": tc.appUses} {
				c := &ContainerUsage{ContainerName: name, Info: NewWholeGPUUsageForTest(lib, "GPU-1")}
				got := c.ForPod(pod).Info
				wantUsed, wantUtil := uint64(0), uint64(0)
				if counts {
					wantUsed, wantUtil = used, 90
				}
				assert.Equal(t, got.DeviceMemoryTotal(0), wantUsed, name)
				assert.Equal(t, got.DeviceSmUtil(0), wantUtil, name)
				assert.Equal(t, got.DeviceMemoryLimit(0), uint64(limit), name)
				assert.Equal(t, c.Info.DeviceMemoryTotal(0), uint64(used), "the listed usage must not change")
			}
		})
	}

	t.Run("a container with a HAMi-core cache is left as it is", func(t *testing.T) {
		c := &ContainerUsage{ContainerName: "init", Info: v1.CastSpec(make([]byte, v1.MinSize()))}
		pod := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", State: terminated}}}}
		assert.Equal(t, c.ForPod(pod), c)
	})
}

func Test_reconcileWholeGPU_addsSynthesizedEntry(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p", Namespace: "default", UID: "uid1",
			Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
	}
	l := &ContainerLister{
		containers: map[string]*ContainerUsage{},
		wholeGPU: &wholeGPUState{
			nvmllib:         &mock.Interface{},
			nvmlInitialized: true,
			verdicts:        make(map[string]wholeGPUVerdict),
			firstSeenAt:     make(map[string]time.Time),
			physTotalMiB:    func(string) (int64, bool) { return 8000, true },
			getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
				return map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}, nil
			},
		},
	}

	l.reconcileWholeGPU([]*corev1.Pod{pod})

	got, ok := l.containers["uid1_ctr"]
	assert.Equal(t, ok, true)
	_, owned := l.wholeGPU.ownedContainerKeys["uid1_ctr"]
	assert.Equal(t, owned, true)
	assert.Equal(t, got.PodUID, "uid1")
	assert.Equal(t, got.ContainerName, "ctr")
	assert.Assert(t, got.data == nil)
	usage, ok := got.Info.(*wholeGPUUsage)
	assert.Assert(t, ok)
	assert.Equal(t, len(usage.uuids), 1)
	assert.Equal(t, usage.uuids[0], "GPU-1")
	assert.Equal(t, l.wholeGPU.verdicts["uid1_ctr"], confirmedWholeGPU)
}

func Test_reconcileWholeGPU_replacesRealShmEntry(t *testing.T) {
	dir := t.TempDir()
	writeCacheFile(t, dir, "x.cache", headerBytes(v1CacheFileSize, SharedRegionMagicFlag, 1, 0))
	existing, err := loadCache(dir)
	assert.NilError(t, err)
	assert.Assert(t, existing.data != nil)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p", Namespace: "default", UID: "uid2",
			Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
	}
	key := "uid2_ctr"
	l := &ContainerLister{
		containers: map[string]*ContainerUsage{key: existing},
		wholeGPU: &wholeGPUState{
			nvmllib:         &mock.Interface{},
			nvmlInitialized: true,
			verdicts:        make(map[string]wholeGPUVerdict),
			firstSeenAt:     make(map[string]time.Time),
			physTotalMiB:    func(string) (int64, bool) { return 8000, true },
			getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
				return map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}, nil
			},
		},
	}

	l.reconcileWholeGPU([]*corev1.Pod{pod})

	got, ok := l.containers[key]
	assert.Equal(t, ok, true)
	assert.Assert(t, got != existing)
	_, owned := l.wholeGPU.ownedContainerKeys[key]
	assert.Equal(t, owned, true)
	assert.Assert(t, got.data == nil)
}

func Test_reconcileWholeGPU_prunesOnPodDeletion(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p", Namespace: "default", UID: "uid3",
			Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
	}
	l := &ContainerLister{
		containers: map[string]*ContainerUsage{},
		wholeGPU: &wholeGPUState{
			nvmllib:         &mock.Interface{},
			nvmlInitialized: true,
			verdicts:        make(map[string]wholeGPUVerdict),
			firstSeenAt:     make(map[string]time.Time),
			physTotalMiB:    func(string) (int64, bool) { return 8000, true },
			getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
				return map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}, nil
			},
		},
	}
	l.reconcileWholeGPU([]*corev1.Pod{pod})
	_, ok := l.containers["uid3_ctr"]
	assert.Equal(t, ok, true)

	l.reconcileWholeGPU([]*corev1.Pod{})

	_, ok = l.containers["uid3_ctr"]
	assert.Equal(t, ok, false)
	_, cached := l.wholeGPU.verdicts["uid3_ctr"]
	assert.Equal(t, cached, false)
	_, owned := l.wholeGPU.ownedContainerKeys["uid3_ctr"]
	assert.Equal(t, owned, false)
}

func Test_reconcileWholeGPU_verdictCached_noNodeGet(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p", Namespace: "default", UID: "uid4",
			// Fractional allocation: evaluateContainerWholeGPU returns a
			// terminal notWholeGPU verdict, which must also be cached.
			Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 2000}}),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
	}
	calls := 0
	l := &ContainerLister{
		containers: map[string]*ContainerUsage{},
		wholeGPU: &wholeGPUState{
			nvmllib:         &mock.Interface{},
			nvmlInitialized: true,
			verdicts:        make(map[string]wholeGPUVerdict),
			firstSeenAt:     make(map[string]time.Time),
			physTotalMiB:    func(string) (int64, bool) { return 8000, true },
			getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
				calls++
				return map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}, nil
			},
		},
	}

	l.reconcileWholeGPU([]*corev1.Pod{pod})
	assert.Equal(t, calls, 1)
	assert.Equal(t, l.wholeGPU.verdicts["uid4_ctr"], notWholeGPU)

	l.reconcileWholeGPU([]*corev1.Pod{pod})
	l.reconcileWholeGPU([]*corev1.Pod{pod})
	assert.Equal(t, calls, 1)
}

func Test_reconcileWholeGPU_noFlapOnNodeTableFailure(t *testing.T) {
	newLister := func(fail *bool) (*ContainerLister, *corev1.Pod) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p", Namespace: "default", UID: "uid5",
				Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
		}
		l := &ContainerLister{
			containers: map[string]*ContainerUsage{},
			wholeGPU: &wholeGPUState{
				nvmllib:         &mock.Interface{},
				nvmlInitialized: true,
				verdicts:        make(map[string]wholeGPUVerdict),
				firstSeenAt:     make(map[string]time.Time),
				physTotalMiB:    func(string) (int64, bool) { return 8000, true },
				getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
					if *fail {
						return nil, errors.New("apiserver unavailable")
					}
					return map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}, nil
				},
			},
		}
		return l, pod
	}

	t.Run("a brand new candidate is skipped, not misclassified, during an outage", func(t *testing.T) {
		fail := true
		l, pod := newLister(&fail)
		l.reconcileWholeGPU([]*corev1.Pod{pod})

		_, ok := l.containers["uid5_ctr"]
		assert.Equal(t, ok, false)
		_, cached := l.wholeGPU.verdicts["uid5_ctr"]
		assert.Equal(t, cached, false)
	})

	t.Run("an already-confirmed entry survives an outage untouched", func(t *testing.T) {
		fail := false
		l, pod := newLister(&fail)
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		before := l.containers["uid5_ctr"]
		assert.Assert(t, before != nil)

		fail = true
		l.reconcileWholeGPU([]*corev1.Pod{pod})

		after, ok := l.containers["uid5_ctr"]
		assert.Equal(t, ok, true)
		assert.Assert(t, after == before)
	})
}

func Test_reconcileWholeGPU_retryWindow(t *testing.T) {
	// newLister builds a lister whose verdict for "uid6_ctr" has supposedly
	// been pending since firstSeen, with the device optionally present in
	// the node registry.
	newLister := func(registered bool, phys func(string) (int64, bool), firstSeen time.Time) (*ContainerLister, *corev1.Pod) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p", Namespace: "default", UID: "uid6",
				Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
		}
		nodeDevs := map[string]*device.DeviceInfo{}
		if registered {
			nodeDevs["GPU-1"] = &device.DeviceInfo{ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}
		}
		l := &ContainerLister{
			containers: map[string]*ContainerUsage{},
			wholeGPU: &wholeGPUState{
				nvmllib:         &mock.Interface{},
				nvmlInitialized: true,
				verdicts:        make(map[string]wholeGPUVerdict),
				firstSeenAt:     map[string]time.Time{"uid6_ctr": firstSeen},
				physTotalMiB:    phys,
				getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
					return nodeDevs, nil
				},
			},
		}
		return l, pod
	}
	past := time.Now().Add(-indeterminateRetryWindow - time.Minute)

	t.Run("registry miss past the window locks to notWholeGPU", func(t *testing.T) {
		l, pod := newLister(false, func(string) (int64, bool) { return 8000, true }, past)
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		assert.Equal(t, l.wholeGPU.verdicts["uid6_ctr"], notWholeGPU)
		_, ok := l.containers["uid6_ctr"]
		assert.Equal(t, ok, false)
	})

	t.Run("unreadable physical memory never ages out of retry", func(t *testing.T) {
		l, pod := newLister(true, func(string) (int64, bool) { return 0, false }, past)
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		_, cached := l.wholeGPU.verdicts["uid6_ctr"]
		assert.Equal(t, cached, false)
	})

	t.Run("physical memory readable again later still confirms", func(t *testing.T) {
		failing := true
		l, pod := newLister(true, func(string) (int64, bool) {
			if failing {
				return 0, false
			}
			return 8000, true
		}, past)
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		_, cached := l.wholeGPU.verdicts["uid6_ctr"]
		assert.Equal(t, cached, false)

		failing = false
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		assert.Equal(t, l.wholeGPU.verdicts["uid6_ctr"], confirmedWholeGPU)
		_, ok := l.containers["uid6_ctr"]
		assert.Equal(t, ok, true)
		// A terminal verdict also clears any leftover window bookkeeping.
		_, seen := l.wholeGPU.firstSeenAt["uid6_ctr"]
		assert.Equal(t, seen, false)
	})
}

// wholeGPUTestPod returns a pod whose first container claims GPU-1 in full.
func wholeGPUTestPod(uid string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p", Namespace: "default", UID: types.UID(uid),
			Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
	}
}

// newWholeGPUTestLister builds a ContainerLister with whole-GPU stubs that
// confirm GPU-1 on the first reconcile.
func newWholeGPUTestLister(dir string, pods ...*corev1.Pod) *ContainerLister {
	return &ContainerLister{
		containerPath: dir,
		containers:    map[string]*ContainerUsage{},
		podLister:     newTestPodLister(pods...),
		wholeGPU: &wholeGPUState{
			nvmllib:         &mock.Interface{},
			nvmlInitialized: true,
			verdicts:        make(map[string]wholeGPUVerdict),
			firstSeenAt:     make(map[string]time.Time),
			physTotalMiB:    func(string) (int64, bool) { return 8000, true },
			getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
				return map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}, nil
			},
		},
	}
}

func Test_ContainerLister_Update_WholeGPU(t *testing.T) {
	originalEnabled := wholeGPUDisableHAMiCore
	t.Cleanup(func() { wholeGPUDisableHAMiCore = originalEnabled })

	t.Run("disabled: annotated pod is left alone, matching current behavior", func(t *testing.T) {
		wholeGPUDisableHAMiCore = false
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p", Namespace: "default", UID: "uid7",
				Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
		}
		l := &ContainerLister{
			containerPath: t.TempDir(),
			containers:    map[string]*ContainerUsage{},
			podLister:     newTestPodLister(pod),
		}
		assert.NilError(t, l.Update())
		assert.Equal(t, len(l.containers), 0)
		assert.Assert(t, l.wholeGPU == nil)
	})

	t.Run("enabled: annotated pod gets a synthesized entry through Update", func(t *testing.T) {
		wholeGPUDisableHAMiCore = true
		defer func() { wholeGPUDisableHAMiCore = false }()

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "p", Namespace: "default", UID: "uid8",
				Annotations: wholeGPUAnnotation(device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "ctr"}}},
		}
		l := &ContainerLister{
			containerPath: t.TempDir(),
			containers:    map[string]*ContainerUsage{},
			podLister:     newTestPodLister(pod),
			wholeGPU: &wholeGPUState{
				nvmllib:         &mock.Interface{},
				nvmlInitialized: true,
				verdicts:        make(map[string]wholeGPUVerdict),
				firstSeenAt:     make(map[string]time.Time),
				physTotalMiB:    func(string) (int64, bool) { return 8000, true },
				getNodeDevices: func() (map[string]*device.DeviceInfo, error) {
					return map[string]*device.DeviceInfo{"GPU-1": {ID: "GPU-1", Devmem: 8000, Devcore: 100, Mode: ""}}, nil
				},
			},
		}
		assert.NilError(t, l.Update())

		_, ok := l.containers["uid8_ctr"]
		assert.Equal(t, ok, true)
		_, owned := l.wholeGPU.ownedContainerKeys["uid8_ctr"]
		assert.Equal(t, owned, true)
	})

	t.Run("enabled: the device plugin's empty cache directory keeps the synthesized entry", func(t *testing.T) {
		wholeGPUDisableHAMiCore = true
		defer func() { wholeGPUDisableHAMiCore = false }()

		dir := t.TempDir()
		pod := wholeGPUTestPod("uid9")
		// The device plugin creates this directory even for whole-GPU
		// allocations, where it stays empty.
		assert.NilError(t, os.Mkdir(filepath.Join(dir, "uid9_ctr"), 0755))
		l := newWholeGPUTestLister(dir, pod)
		assert.NilError(t, l.Update())

		got, ok := l.containers["uid9_ctr"]
		assert.Equal(t, ok, true)
		_, synthesized := got.Info.(*wholeGPUUsage)
		assert.Assert(t, synthesized)
		_, owned := l.wholeGPU.ownedContainerKeys["uid9_ctr"]
		assert.Equal(t, owned, true)
	})

	t.Run("enabled: libvgpu.so without a cache file keeps the synthesized entry", func(t *testing.T) {
		wholeGPUDisableHAMiCore = true
		defer func() { wholeGPUDisableHAMiCore = false }()

		dir := t.TempDir()
		pod := wholeGPUTestPod("uid10")
		ctrDir := filepath.Join(dir, "uid10_ctr")
		assert.NilError(t, os.Mkdir(ctrDir, 0755))
		writeCacheFile(t, ctrDir, "libvgpu.so", []byte("x"))
		l := newWholeGPUTestLister(dir, pod)
		assert.NilError(t, l.Update())

		got, ok := l.containers["uid10_ctr"]
		assert.Equal(t, ok, true)
		_, synthesized := got.Info.(*wholeGPUUsage)
		assert.Assert(t, synthesized)
		_, owned := l.wholeGPU.ownedContainerKeys["uid10_ctr"]
		assert.Equal(t, owned, true)
	})

	t.Run("enabled: a corrupt cache file keeps the synthesized entry", func(t *testing.T) {
		wholeGPUDisableHAMiCore = true
		defer func() { wholeGPUDisableHAMiCore = false }()

		dir := t.TempDir()
		pod := wholeGPUTestPod("uid14")
		ctrDir := filepath.Join(dir, "uid14_ctr")
		assert.NilError(t, os.Mkdir(ctrDir, 0755))
		// Bad magic makes loadCache fail on this directory; the entry must
		// stay synthesized rather than be replaced or dropped.
		writeCacheFile(t, ctrDir, "x.cache", headerBytes(v1CacheFileSize, 0, 1, 0))
		l := newWholeGPUTestLister(dir, pod)
		assert.NilError(t, l.Update())

		got, ok := l.containers["uid14_ctr"]
		assert.Equal(t, ok, true)
		_, synthesized := got.Info.(*wholeGPUUsage)
		assert.Assert(t, synthesized)
		_, owned := l.wholeGPU.ownedContainerKeys["uid14_ctr"]
		assert.Equal(t, owned, true)
	})

	t.Run("enabled: a real cache file hands the entry back to disk monitoring", func(t *testing.T) {
		wholeGPUDisableHAMiCore = true
		defer func() { wholeGPUDisableHAMiCore = false }()

		dir := t.TempDir()
		pod := wholeGPUTestPod("uid11")
		ctrDir := filepath.Join(dir, "uid11_ctr")
		assert.NilError(t, os.Mkdir(ctrDir, 0755))
		writeCacheFile(t, ctrDir, "x.cache", headerBytes(v1CacheFileSize, SharedRegionMagicFlag, 1, 0))
		l := newWholeGPUTestLister(dir, pod)
		assert.NilError(t, l.Update())

		got, ok := l.containers["uid11_ctr"]
		assert.Equal(t, ok, true)
		_, synthesized := got.Info.(*wholeGPUUsage)
		assert.Assert(t, !synthesized)
		assert.Equal(t, got.PodUID, "uid11")
		assert.Equal(t, got.ContainerName, "ctr")
		_, owned := l.wholeGPU.ownedContainerKeys["uid11_ctr"]
		assert.Equal(t, owned, false)

		// Once handed back, the disk-driven lifecycle owns the entry: losing
		// the directory releases the mapping like any other cache file.
		assert.NilError(t, os.RemoveAll(ctrDir))
		assert.NilError(t, l.Update())
		_, ok = l.containers["uid11_ctr"]
		assert.Equal(t, ok, false)
	})

	t.Run("enabled: shared-pod cache sweep leaves the synthesized whole-GPU entry intact", func(t *testing.T) {
		wholeGPUDisableHAMiCore = true
		defer func() { wholeGPUDisableHAMiCore = false }()

		dir := t.TempDir()
		wholePod := wholeGPUTestPod("uid12")
		assert.NilError(t, os.Mkdir(filepath.Join(dir, "uid12_ctr"), 0755))
		sharedPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "default", UID: "uid13"}}
		sharedDir := filepath.Join(dir, "uid13_ctr")
		assert.NilError(t, os.Mkdir(sharedDir, 0755))
		writeCacheFile(t, sharedDir, "x.cache", headerBytes(v1CacheFileSize, SharedRegionMagicFlag, 1, 0))

		l := newWholeGPUTestLister(dir, wholePod, sharedPod)
		assert.NilError(t, l.Update())
		assert.Equal(t, len(l.containers), 2)

		assert.NilError(t, os.RemoveAll(sharedDir))
		assert.NilError(t, l.Update())

		_, ok := l.containers["uid13_ctr"]
		assert.Equal(t, ok, false)
		got, ok := l.containers["uid12_ctr"]
		assert.Equal(t, ok, true)
		_, synthesized := got.Info.(*wholeGPUUsage)
		assert.Assert(t, synthesized)
		_, owned := l.wholeGPU.ownedContainerKeys["uid12_ctr"]
		assert.Equal(t, owned, true)
	})
}

// newListerForHTTP points a ContainerLister at a stub apiserver.
func newListerForHTTP(t *testing.T, handler http.Handler) *ContainerLister {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	assert.NilError(t, err)
	return &ContainerLister{clientset: clientset, nodeName: "node-a"}
}

// serveNodeForTest answers node GETs with a Node carrying the given
// annotations (or the given status code).
func serveNodeForTest(t *testing.T, status int, annotations map[string]string) *ContainerLister {
	t.Helper()
	return newListerForHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		body, err := json.Marshal(&corev1.Node{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
			ObjectMeta: metav1.ObjectMeta{Name: "node-a", Annotations: annotations},
		})
		assert.NilError(t, err)
		_, _ = w.Write(body)
	}))
}

func Test_fetchNodeDevices(t *testing.T) {
	registered := map[string]string{nv.RegisterAnnos: device.MarshalNodeDevices([]*device.DeviceInfo{
		{ID: "GPU-1", Devmem: 8000, Devcore: 100},
	})}

	t.Run("registered devices come back keyed by UUID", func(t *testing.T) {
		devs, err := serveNodeForTest(t, http.StatusOK, registered).fetchNodeDevices()
		assert.NilError(t, err)
		assert.Equal(t, len(devs), 1)
		assert.Equal(t, devs["GPU-1"].Devmem, int64(8000))
	})

	t.Run("node without a register annotation yields an empty registry", func(t *testing.T) {
		devs, err := serveNodeForTest(t, http.StatusOK, nil).fetchNodeDevices()
		assert.NilError(t, err)
		assert.Equal(t, len(devs), 0)
	})

	t.Run("undecodable register annotation is an error", func(t *testing.T) {
		_, err := serveNodeForTest(t, http.StatusOK, map[string]string{nv.RegisterAnnos: "not-json"}).fetchNodeDevices()
		assert.ErrorContains(t, err, "failed to unmarshal")
	})

	t.Run("node get failure is an error", func(t *testing.T) {
		_, err := serveNodeForTest(t, http.StatusNotFound, nil).fetchNodeDevices()
		assert.ErrorContains(t, err, "failed to get node")
	})
}

func Test_physTotalMiB(t *testing.T) {
	t.Run("handle lookup failure", func(t *testing.T) {
		lib := &mock.Interface{DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
			return nil, nvml.ERROR_UNKNOWN
		}}
		_, ok := physTotalMiB(lib, "GPU-1")
		assert.Equal(t, ok, false)
	})

	t.Run("memory query failure", func(t *testing.T) {
		lib := &mock.Interface{DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
			return &mock.Device{GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
				return nvml.Memory{}, nvml.ERROR_UNKNOWN
			}}, nvml.SUCCESS
		}}
		_, ok := physTotalMiB(lib, "GPU-1")
		assert.Equal(t, ok, false)
	})

	t.Run("physical bytes are converted to MiB", func(t *testing.T) {
		lib := &mock.Interface{DeviceGetHandleByUUIDFunc: func(string) (nvml.Device, nvml.Return) {
			return &mock.Device{GetMemoryInfoFunc: func() (nvml.Memory, nvml.Return) {
				return nvml.Memory{Total: 8000 * 1024 * 1024}, nvml.SUCCESS
			}}, nvml.SUCCESS
		}}
		got, ok := physTotalMiB(lib, "GPU-1")
		assert.Equal(t, ok, true)
		assert.Equal(t, got, int64(8000))
	})
}

func Test_reconcileWholeGPU_degradedPaths(t *testing.T) {
	t.Run("nvml init failure defers everything without caching verdicts", func(t *testing.T) {
		pod := wholeGPUTestPod("uid-init")
		initCalls := 0
		l := newWholeGPUTestLister(t.TempDir(), pod)
		l.wholeGPU.nvmlInitialized = false
		l.wholeGPU.nvmllib = &mock.Interface{InitFunc: func() nvml.Return { initCalls++; return nvml.ERROR_UNKNOWN }}
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		assert.Equal(t, initCalls, 1)
		assert.Equal(t, l.wholeGPU.nvmlInitialized, false)
		assert.Equal(t, len(l.wholeGPU.verdicts), 0)
		assert.Equal(t, len(l.containers), 0)
	})

	t.Run("node registry error skips new candidates without caching", func(t *testing.T) {
		pod := wholeGPUTestPod("uid-reg")
		l := newWholeGPUTestLister(t.TempDir(), pod)
		l.wholeGPU.getNodeDevices = func() (map[string]*device.DeviceInfo, error) { return nil, errors.New("boom") }
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		assert.Equal(t, len(l.wholeGPU.verdicts), 0)
		assert.Equal(t, len(l.containers), 0)
	})

	t.Run("undecodable pod annotation is skipped", func(t *testing.T) {
		pod := wholeGPUTestPod("uid-bad")
		pod.Annotations = map[string]string{nv.AllocatedDevicesAnnotation: "not-json"}
		l := newWholeGPUTestLister(t.TempDir(), pod)
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		assert.Equal(t, len(l.wholeGPU.verdicts), 0)
	})

	t.Run("allocation slots beyond the container list are skipped", func(t *testing.T) {
		pod := wholeGPUTestPod("uid-idx")
		full := device.ContainerDevices{{UUID: "GPU-1", Type: nv.NvidiaGPUDevice, Usedmem: 8000, Usedcores: 100}}
		pod.Annotations = wholeGPUAnnotation(full, full)
		l := newWholeGPUTestLister(t.TempDir(), pod)
		l.reconcileWholeGPU([]*corev1.Pod{pod})
		assert.Equal(t, l.wholeGPU.verdicts["uid-idx_ctr"], confirmedWholeGPU)
		assert.Equal(t, len(l.wholeGPU.verdicts), 1)
	})
}
