/*
Copyright 2024 The HAMi Authors.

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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestResolveCgroupStartup(t *testing.T) {
	tests := []struct {
		name     string
		major    int
		compute  string
		fallback bool
		wantMode string
		wantComp string
		wantWhy  string
		wantErr  string
	}{
		{
			name:     "time-slicing before r620 falls back and still reports the error",
			major:    615,
			compute:  CgroupComputeTimeSlicing,
			fallback: true,
			wantMode: HamiCoreMode,
			wantComp: HamiCoreMode,
			wantWhy:  "driver-before-620",
			wantErr:  "requires NVIDIA driver r620 or newer, got r615",
		},
		{
			name:     "time-slicing before r620 without fallback does not advertise a mode",
			major:    614,
			compute:  CgroupComputeTimeSlicing,
			fallback: false,
			wantErr:  "got r614",
		},
		{
			name:     "time-slicing on r620 stays on cgroup",
			major:    620,
			compute:  CgroupComputeTimeSlicing,
			fallback: true,
			wantMode: CgroupMode,
			wantComp: CgroupComputeTimeSlicing,
		},
		{
			name:     "empty compute mode defaults to time-slicing",
			major:    620,
			fallback: true,
			wantMode: CgroupMode,
			wantComp: CgroupComputeTimeSlicing,
		},
		{
			name:     "mps-v3 on r620 stays on cgroup",
			major:    620,
			compute:  CgroupComputeMPSV3,
			fallback: true,
			wantMode: CgroupMode,
			wantComp: CgroupComputeMPSV3,
		},
		{
			name:     "mps-v3 after r620 stays on cgroup",
			major:    625,
			compute:  CgroupComputeMPSV3,
			fallback: false,
			wantMode: CgroupMode,
			wantComp: CgroupComputeMPSV3,
		},
		{
			name:     "mps-v3 before r620 falls back",
			major:    616,
			compute:  CgroupComputeMPSV3,
			fallback: true,
			wantMode: HamiCoreMode,
			wantComp: HamiCoreMode,
			wantWhy:  "driver-before-620",
			wantErr:  "requires NVIDIA driver r620 or newer, got r616",
		},
		{
			name:     "mps-v3 before r620 without fallback stops",
			major:    616,
			compute:  CgroupComputeMPSV3,
			fallback: false,
			wantErr:  "got r616",
		},
		{
			name:     "removed memory-only name is a config error",
			major:    620,
			compute:  "memory-only",
			fallback: true,
			wantErr:  `unknown cgroup computeMode "memory-only"`,
		},
		{
			name:     "unknown compute mode is a config error and does not fall back",
			major:    580,
			compute:  "quota",
			fallback: true,
			wantErr:  `unknown cgroup computeMode "quota"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveCgroupStartup(tt.major, tt.compute, tt.fallback)
			assert.Equal(t, tt.wantMode, got.Mode)
			assert.Equal(t, tt.wantComp, got.Compute)
			assert.Equal(t, tt.wantWhy, got.FallbackReason)
			if tt.wantErr == "" {
				assert.NoError(t, got.Err)
				return
			}
			require.Error(t, got.Err)
			assert.Contains(t, got.Err.Error(), tt.wantErr)
		})
	}
}

func TestCgroupFallbackEnabledDefaultsToFalse(t *testing.T) {
	assert.False(t, CgroupFallbackEnabled(nil))
	assert.False(t, CgroupFallbackEnabled(&CgroupNodeConfig{}))
	off := false
	assert.False(t, CgroupFallbackEnabled(&CgroupNodeConfig{FallbackToHamiCore: &off}))
	on := true
	assert.True(t, CgroupFallbackEnabled(&CgroupNodeConfig{FallbackToHamiCore: &on}))
}

func TestDriverMajor(t *testing.T) {
	major, err := DriverMajor("620.73.04")
	require.NoError(t, err)
	assert.Equal(t, 620, major)
	_, err = DriverMajor("not-a-driver")
	require.Error(t, err)
}

func TestCgroupMemoryControllerReady(t *testing.T) {
	require.NoError(t, CgroupMemoryControllerReady("cpuset cpu io memory hugetlb pids rdma misc"))
	require.NoError(t, CgroupMemoryControllerReady("cpu memory dmem"))
	err := CgroupMemoryControllerReady("cpu memory")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "misc")
}

func TestCgroupHardLimitEnv(t *testing.T) {
	env, err := CgroupHardLimitEnv([]int64{4096, 4096})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{CgroupMemoryLimitEnv: "4096", CgroupMemoryRequestEnv: "0"}, env)
	_, ok := env["CUDA_DEVICE_SM_LIMIT"]
	assert.False(t, ok)
	_, ok = env["CUDA_MPS_PIPE_DIRECTORY"]
	assert.False(t, ok)

	_, err = CgroupHardLimitEnv(nil)
	require.Error(t, err)
	_, err = CgroupHardLimitEnv([]int64{0})
	require.Error(t, err)
	_, err = CgroupHardLimitEnv([]int64{4096, 2048})
	require.Error(t, err)
}

func TestFitCgroupTimeSlicingIgnoresCores(t *testing.T) {
	dev := InitNvidiaDevice(NvidiaConfig{
		ResourceCountName:            "nvidia.com/gpu",
		ResourceMemoryName:           "nvidia.com/gpumem",
		ResourceCoreName:             "nvidia.com/gpucores",
		ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
	})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "slice", Namespace: "default"}}
	inUse := []*device.DeviceUsage{{
		ID: "GPU-1", Index: 0, Count: 10, Totalmem: 8000, Totalcore: 100,
		Used: 1, Usedmem: 1000, Usedcores: 0, Health: true, Type: NvidiaGPUDevice,
		Mode: CgroupMode,
	}}
	req := device.ContainerDeviceRequest{Nums: 1, Type: NvidiaGPUDevice, Memreq: 1000, Coresreq: 100}
	ok, allocated, _ := dev.Fit(inUse, req, pod, &device.NodeInfo{}, &device.PodDevices{})
	require.True(t, ok)
	got := allocated[NvidiaGPUDevice]
	require.Len(t, got, 1)
	assert.Equal(t, int64(0), got[0].Usedcores)
	assert.Equal(t, int64(1000), got[0].Usedmem)

	overCores := req
	overCores.Coresreq = 150
	ok, _, _ = dev.Fit(inUse, overCores, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.True(t, ok, "a core request above 100 is not a quota on the cgroup backend")

	overMem := req
	overMem.Memreq = 7001
	ok, _, reason := dev.Fit(inUse, overMem, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.False(t, ok)
	assert.Contains(t, reason, "CardInsufficientMemory")
}

func TestFitCgroupTimeSlicingRequiresEqualMemory(t *testing.T) {
	gpus := func(ids ...string) []*device.DeviceUsage {
		var devices []*device.DeviceUsage
		for _, id := range ids {
			memory := int64(24 * 1024)
			if id == "GPU-c" {
				memory *= 2
			}
			devices = append(devices, &device.DeviceUsage{ID: id, Type: NvidiaGPUDevice, Mode: CgroupMode, Health: true, Count: 10, Totalcore: 100, Totalmem: memory})
		}
		return devices
	}
	request := device.ContainerDeviceRequest{Nums: 2, Type: NvidiaGPUDevice, MemPercentagereq: 50}

	t.Run("retries a compatible memory group", func(t *testing.T) {
		ok, result, reason := (&NvidiaGPUDevices{}).Fit(gpus("GPU-a", "GPU-b", "GPU-c"), request, &corev1.Pod{}, &device.NodeInfo{}, nil)
		require.True(t, ok, reason)
		require.Len(t, result[NvidiaGPUDevice], 2)
		for _, selected := range result[NvidiaGPUDevice] {
			assert.Equal(t, int64(12*1024), selected.Usedmem)
		}
	})

	t.Run("rejects unequal limits", func(t *testing.T) {
		ok, _, reason := (&NvidiaGPUDevices{}).Fit(gpus("GPU-a", "GPU-c"), request, &corev1.Pod{}, &device.NodeInfo{}, nil)
		assert.False(t, ok)
		assert.Contains(t, reason, "CardCgroupMemoryMismatch")
	})

	t.Run("topology skips unequal pairs", func(t *testing.T) {
		node := &device.NodeInfo{Devices: map[string][]device.DeviceInfo{NvidiaGPUDevice: {
			{ID: "GPU-a", DevicePairScore: device.DevicePairScore{Scores: map[string]int{"GPU-b": 10, "GPU-c": 100}}},
			{ID: "GPU-b", DevicePairScore: device.DevicePairScore{Scores: map[string]int{"GPU-a": 10, "GPU-c": 100}}},
			{ID: "GPU-c", DevicePairScore: device.DevicePairScore{Scores: map[string]int{"GPU-a": 100, "GPU-b": 100}}},
		}}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyTopology.String(),
		}}}
		ok, result, reason := (&NvidiaGPUDevices{}).Fit(gpus("GPU-a", "GPU-b", "GPU-c"), request, pod, node, nil)
		require.True(t, ok, reason)
		var ids []string
		for _, selected := range result[NvidiaGPUDevice] {
			ids = append(ids, selected.UUID)
		}
		assert.ElementsMatch(t, []string{"GPU-a", "GPU-b"}, ids)
	})

	t.Run("topology reports unequal memory", func(t *testing.T) {
		node := &device.NodeInfo{Devices: map[string][]device.DeviceInfo{NvidiaGPUDevice: {
			{ID: "GPU-a", DevicePairScore: device.DevicePairScore{Scores: map[string]int{"GPU-c": 100}}},
			{ID: "GPU-c", DevicePairScore: device.DevicePairScore{Scores: map[string]int{"GPU-a": 100}}},
		}}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyTopology.String(),
		}}}
		ok, _, reason := (&NvidiaGPUDevices{}).Fit(gpus("GPU-a", "GPU-c"), request, pod, node, nil)
		assert.False(t, ok)
		assert.Contains(t, reason, "CardCgroupMemoryMismatch")
		assert.NotContains(t, reason, "ResourceQuotaNotFit")
	})
}

func TestFitCgroupMPSV3ChargesCores(t *testing.T) {
	dev := InitNvidiaDevice(NvidiaConfig{
		ResourceCountName:            "nvidia.com/gpu",
		ResourceMemoryName:           "nvidia.com/gpumem",
		ResourceCoreName:             "nvidia.com/gpucores",
		ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
	})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mps", Namespace: "default"}}
	inUse := []*device.DeviceUsage{{
		ID: "GPU-1", Index: 0, Count: 10, Totalmem: 8000, Totalcore: 100,
		Health: true, Type: NvidiaGPUDevice, Mode: CgroupMode,
		CustomInfo: map[string]any{
			CgroupComputeModeKey: CgroupComputeMPSV3,
			MPSV3ComputeModeKey:  MPSV3NamespaceCap,
		},
	}}
	req := device.ContainerDeviceRequest{Nums: 1, Type: NvidiaGPUDevice, Memreq: 1000, Coresreq: 30}
	ok, allocated, _ := dev.Fit(inUse, req, pod, &device.NodeInfo{}, &device.PodDevices{})
	require.True(t, ok)
	got := allocated[NvidiaGPUDevice]
	require.Len(t, got, 1)
	assert.Equal(t, int64(30), got[0].Usedcores)
	assert.Equal(t, int64(1000), got[0].Usedmem)

	overCores := req
	overCores.Coresreq = 150
	ok, _, reason := dev.Fit(inUse, overCores, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.False(t, ok)
	assert.Contains(t, reason, "CardInsufficientCore")
}

func TestMinQuotaCores(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		cores       int64
		want        int64
	}{
		{name: "no annotation", cores: 60, want: 60},
		{name: "hami-core", annotations: map[string]string{AllocateMode: HamiCoreMode}, cores: 60, want: 60},
		{name: "cgroup", annotations: map[string]string{AllocateMode: CgroupMode}, cores: 60, want: 0},
		{name: "hami-core or cgroup", annotations: map[string]string{AllocateMode: HamiCoreMode + ", " + CgroupMode}, cores: 60, want: 0},
		{name: "mig", annotations: map[string]string{AllocateMode: MigMode}, cores: 60, want: 1},
		{name: "mig without cores", annotations: map[string]string{AllocateMode: MigMode}, cores: 0, want: 0},
		{name: "static SM count", annotations: map[string]string{MPSV3SMCountAnnotation: "16"}, cores: 60, want: 1},
		{
			name:        "MPS compute mode with cgroup",
			annotations: map[string]string{MPSV3ComputeModeAnnotation: MPSV3NamespaceCap, AllocateMode: CgroupMode},
			cores:       60,
			want:        60,
		},
		{
			name:        "invalid MPS compute mode with cgroup",
			annotations: map[string]string{MPSV3ComputeModeAnnotation: "invalid", AllocateMode: CgroupMode},
			cores:       60,
			want:        60,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, MinQuotaCores(tt.annotations, tt.cores))
		})
	}
}
