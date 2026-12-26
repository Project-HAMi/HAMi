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

package amd

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func Test_MutateAdmission(t *testing.T) {
	tests := []struct {
		name    string
		ctr     *corev1.Container
		want    bool
		wantErr string
	}{
		{
			name: "gpu count in limits",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu": *resource.NewQuantity(2, resource.DecimalSI),
					},
				},
			},
			want: true,
		},
		{
			name: "gpu memory in limits",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu-mem": *resource.NewQuantity(1024, resource.DecimalSI),
					},
				},
			},
			want: true,
		},
		{
			name: "core percentage in limits",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu-core-pct": *resource.NewQuantity(50, resource.DecimalSI),
					},
				},
			},
			want: true,
		},
		{
			name: "requests only (limits empty) -> false",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						"amd.com/gpu": *resource.NewQuantity(1, resource.DecimalSI),
					},
				},
			},
			want: false,
		},
		{
			name: "rejects zero core percentage",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu":          *resource.NewQuantity(1, resource.DecimalSI),
						"amd.com/gpu-core-pct": *resource.NewQuantity(0, resource.DecimalSI),
					},
				},
			},
			wantErr: "must be an integer percentage between 1 and 100",
		},
		{
			name: "rejects core percentage above 100",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu":          *resource.NewQuantity(1, resource.DecimalSI),
						"amd.com/gpu-core-pct": *resource.NewQuantity(101, resource.DecimalSI),
					},
				},
			},
			wantErr: "must be an integer percentage between 1 and 100",
		},
		{
			name: "rejects zero core percentage without gpu count",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu-core-pct": *resource.NewQuantity(0, resource.DecimalSI),
					},
				},
			},
			wantErr: "must be an integer percentage between 1 and 100",
		},
		{
			name: "rejects fractional core percentage in requests",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						"amd.com/gpu-core-pct": resource.MustParse("1.5"),
					},
				},
			},
			wantErr: "must be an integer percentage between 1 and 100",
		},
		{
			name: "rejects core percentage above 100 in requests with gpu count in limits",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu": *resource.NewQuantity(1, resource.DecimalSI),
					},
					Requests: corev1.ResourceList{
						"amd.com/gpu-core-pct": *resource.NewQuantity(101, resource.DecimalSI),
					},
				},
			},
			wantErr: "must be an integer percentage between 1 and 100",
		},
		{
			name: "accepts partial memory without a core percentage",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu":     *resource.NewQuantity(1, resource.DecimalSI),
						"amd.com/gpu-mem": *resource.NewQuantity(1024, resource.DecimalSI),
					},
				},
			},
			want: true,
		},
		{
			name: "no resources",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := InitAMDGPUDevice(AMDConfig{
				ResourceCountName:  "amd.com/gpu",
				ResourceMemoryName: "amd.com/gpu-mem",
				ResourceCoreName:   "amd.com/gpu-core-pct",
			})
			got, err := dev.MutateAdmission(tt.ctr, &corev1.Pod{})
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_GetNodeDevices(t *testing.T) {
	const registerJSON = `[{"id":"GPU-0","index":0,"count":1,"devmem":8192,"devcore":100,"type":"amd","numa":0,"health":true}]`

	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	node := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
			Annotations: map[string]string{
				RegisterAnnos: registerJSON,
			},
		},
	}

	got, err := dev.GetNodeDevices(node)
	assert.NilError(t, err)
	assert.Equal(t, 1, len(got))
	assert.Equal(t, "GPU-0", got[0].ID)
	assert.Equal(t, "amd", got[0].Type)
	assert.Equal(t, AMDCommonWord, got[0].DeviceVendor)

	_, err = dev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}})
	assert.ErrorContains(t, err, "annos not found")

	for _, encoded := range []string{"[]", "[null]"} {
		node.Annotations[RegisterAnnos] = encoded
		got, err = dev.GetNodeDevices(node)
		assert.NilError(t, err)
		assert.Equal(t, len(got), 0)
	}
	node.Annotations[RegisterAnnos] = "invalid"
	_, err = dev.GetNodeDevices(node)
	assert.Assert(t, err != nil)
}

// The scheduler matches a request to a node's devices by a substring of the
// registered type, so a registration without a type must read as the AMD type.
func Test_GetNodeDevicesEmptyTypeReadsAsAMD(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	node := func(registration string) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Annotations: map[string]string{RegisterAnnos: registration}}}
	}

	got, err := dev.GetNodeDevices(node(`[{"id":"GPU-0","index":0,"count":1,"devmem":8192,"devcore":100,"numa":0,"health":true}]`))
	assert.NilError(t, err)
	assert.Equal(t, AMDDevice, got[0].Type)

	got, err = dev.GetNodeDevices(node(`[{"id":"GPU-0","index":0,"count":1,"devmem":8192,"devcore":100,"type":"AMD Instinct MI325X","numa":0,"health":true}]`))
	assert.NilError(t, err)
	assert.Equal(t, "AMD Instinct MI325X", got[0].Type)
}

func Test_PatchAnnotations(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	pd := device.PodDevices{
		AMDDevice: device.PodSingleDevice{
			{
				{Idx: 0, UUID: "test1", Type: AMDDevice, Usedmem: 100, Usedcores: 3},
				{Idx: 1, UUID: "test2", Type: AMDDevice, Usedmem: 200, Usedcores: 4},
			},
		},
	}
	want := device.EncodePodSingleDevice(pd[AMDDevice])

	annos := map[string]string{}
	out := dev.PatchAnnotations(&corev1.Pod{}, &annos, pd)

	assert.Equal(t, want, out[device.InRequestDevices[AMDDevice]])
	assert.Equal(t, want, out[device.SupportDevices[AMDDevice]])
}

func Test_checkType(t *testing.T) {
	dev := AMDDevices{}
	ok, found, _ := dev.checkType(
		map[string]string{},
		device.DeviceUsage{Type: "AMD-MI300X"},
		device.ContainerDeviceRequest{Type: AMDDevice},
	)
	assert.Equal(t, true, ok)
	assert.Equal(t, true, found)

	_, found, _ = dev.checkType(
		map[string]string{AMDInUse: "MI250"},
		device.DeviceUsage{Type: "AMD-MI300X"},
		device.ContainerDeviceRequest{Type: AMDDevice},
	)
	assert.Equal(t, false, found)

	ok, _, _ = dev.checkType(
		map[string]string{},
		device.DeviceUsage{Type: "AMD-MI300X"},
		device.ContainerDeviceRequest{Type: "other"},
	)
	assert.Equal(t, false, ok)
}

func Test_GenerateResourceRequests(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{
		ResourceCountName:  "amd.com/gpu",
		ResourceMemoryName: "amd.com/gpu-mem",
		ResourceCoreName:   "amd.com/gpu-core-pct",
	})

	t.Run("parses limits only", func(t *testing.T) {
		ctr := &corev1.Container{
			Name: "c1",
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"amd.com/gpu":          *resource.NewQuantity(2, resource.DecimalSI),
					"amd.com/gpu-mem":      *resource.NewQuantity(4096, resource.DecimalSI),
					"amd.com/gpu-core-pct": *resource.NewQuantity(33, resource.DecimalSI),
				},
				Requests: corev1.ResourceList{
					// must be ignored
					"amd.com/gpu":          *resource.NewQuantity(99, resource.DecimalSI),
					"amd.com/gpu-mem":      *resource.NewQuantity(99, resource.DecimalSI),
					"amd.com/gpu-core-pct": *resource.NewQuantity(99, resource.DecimalSI),
				},
			},
		}
		got, _ := dev.GenerateResourceRequests(ctr)
		assert.DeepEqual(t, device.ContainerDeviceRequest{
			Nums:             2,
			Type:             AMDDevice,
			Memreq:           4096,
			MemPercentagereq: 0,
			Coresreq:         33,
		}, got)
	})

	t.Run("no gpu limits -> empty", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"amd.com/gpu-mem":      *resource.NewQuantity(4096, resource.DecimalSI),
					"amd.com/gpu-core-pct": *resource.NewQuantity(33, resource.DecimalSI),
				},
			},
		}
		got, _ := dev.GenerateResourceRequests(ctr)
		assert.DeepEqual(t, device.ContainerDeviceRequest{}, got)
	})

	t.Run("defaults an omitted core limit to 100 percent", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"amd.com/gpu":     *resource.NewQuantity(1, resource.DecimalSI),
					"amd.com/gpu-mem": *resource.NewQuantity(4096, resource.DecimalSI),
				},
			},
		}
		got, _ := dev.GenerateResourceRequests(ctr)
		assert.Equal(t, int64(100), got.Coresreq)
	})

	t.Run("uses core percentage from requests when limits omitted", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"amd.com/gpu": *resource.NewQuantity(1, resource.DecimalSI),
				},
				Requests: corev1.ResourceList{
					"amd.com/gpu-core-pct": *resource.NewQuantity(42, resource.DecimalSI),
				},
			},
		}
		got, _ := dev.GenerateResourceRequests(ctr)
		assert.Equal(t, int64(42), got.Coresreq)
	})

	t.Run("cores 1, 50, 100 accepted and out-of-range rejected", func(t *testing.T) {
		for _, cores := range []int64{1, 50, 100} {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu":          *resource.NewQuantity(1, resource.DecimalSI),
						"amd.com/gpu-core-pct": *resource.NewQuantity(cores, resource.DecimalSI),
					},
				},
			}
			got, _ := dev.GenerateResourceRequests(ctr)
			assert.Equal(t, cores, got.Coresreq)
		}
		for _, cores := range []int64{0, 101, 150, 200, -1} {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu":          *resource.NewQuantity(1, resource.DecimalSI),
						"amd.com/gpu-core-pct": *resource.NewQuantity(cores, resource.DecimalSI),
					},
				},
			}
			got, _ := dev.GenerateResourceRequests(ctr)
			assert.DeepEqual(t, device.ContainerDeviceRequest{}, got)
		}
		for _, rawCore := range []string{"50m", "99.1"} {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"amd.com/gpu":          *resource.NewQuantity(1, resource.DecimalSI),
						"amd.com/gpu-core-pct": resource.MustParse(rawCore),
					},
				},
			}
			got, _ := dev.GenerateResourceRequests(ctr)
			assert.DeepEqual(t, device.ContainerDeviceRequest{}, got)
		}
	})

	t.Run("zero count is device-less, not invalid", func(t *testing.T) {
		ctr := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"amd.com/gpu": *resource.NewQuantity(0, resource.DecimalSI),
		}}}
		got, err := dev.GenerateResourceRequests(ctr)
		assert.NilError(t, err)
		assert.DeepEqual(t, device.ContainerDeviceRequest{}, got)
	})

	for _, tc := range []struct {
		name     string
		resource corev1.ResourceName
		value    int64
	}{
		{name: "rejects negative memory", resource: "amd.com/gpu-mem", value: -1},
		{name: "rejects zero core percentage", resource: "amd.com/gpu-core-pct", value: 0},
		{name: "rejects excessive core percentage", resource: "amd.com/gpu-core-pct", value: 101},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := corev1.ResourceList{
				"amd.com/gpu": *resource.NewQuantity(1, resource.DecimalSI),
			}
			limits[tc.resource] = *resource.NewQuantity(tc.value, resource.DecimalSI)
			ctr := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: limits}}
			got, err := dev.GenerateResourceRequests(ctr)
			assert.DeepEqual(t, device.ContainerDeviceRequest{}, got)
			assert.ErrorContains(t, err, "out of range")
		})
	}
}

func TestDevices_Fit(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})

	t.Run("allocate two whole cards (memreq=0 uses totalmem; coresreq=0 uses totalcore when whole mem)", func(t *testing.T) {
		devices := []*device.DeviceUsage{
			{
				ID: "dev-0", Index: 0, Used: 0, Count: 2,
				Usedmem: 0, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
			{
				ID: "dev-1", Index: 1, Used: 0, Count: 12,
				Usedmem: 0, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 2, Type: AMDDevice}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, got, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok)
		assert.Equal(t, 2, len(got[AMDDevice]))
		// reverse iteration prefers higher-count card first
		assert.Equal(t, "dev-1", got[AMDDevice][0].UUID)
		assert.Equal(t, "dev-0", got[AMDDevice][1].UUID)
		assert.Equal(t, int64(1000), got[AMDDevice][0].Usedmem)
		assert.Equal(t, int64(100), got[AMDDevice][0].Usedcores)
		assert.Equal(t, "", reason)
	})

	t.Run("core percentage maps per device", func(t *testing.T) {
		devices := []*device.DeviceUsage{
			{
				ID: "dev-0", Index: 0, Used: 0, Count: 2,
				Usedmem: 0, Totalmem: 1000, Totalcore: 10, Usedcores: 0,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
			{
				ID: "dev-1", Index: 1, Used: 0, Count: 12,
				Usedmem: 0, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 500, MemPercentagereq: 0, Coresreq: 50}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, got, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok)
		assert.Equal(t, "dev-1", got[AMDDevice][0].UUID)
		assert.Equal(t, int64(500), got[AMDDevice][0].Usedmem)
		assert.Equal(t, int64(50), got[AMDDevice][0].Usedcores) // 50% of 100
		assert.Equal(t, "", reason)
	})

	t.Run("rounds cores up to whole WGPs on RDNA", func(t *testing.T) {
		for _, tc := range []struct {
			name                  string
			total, used, coresReq int64
			info                  map[string]any
			wantCores             int64
			wantOK                bool
		}{
			{"rdna odd cores", 64, 0, 5, map[string]any{"cuPerWGP": float64(2)}, 4, true},
			{"cdna keeps single cus", 64, 0, 5, map[string]any{}, 3, true},
			{"one-wgp apu", 2, 0, 50, map[string]any{"cuPerWGP": float64(2)}, 2, true},
			{"huge wgp size does not overflow", 4, 0, 75, map[string]any{"cuPerWGP": float64(math.MaxInt32)}, 4, true},
			{"fractional wgp size is ignored", 64, 0, 5, map[string]any{"cuPerWGP": 2.5}, 3, true},
			{"apu wgp already taken", 2, 2, 50, map[string]any{"cuPerWGP": float64(2)}, 0, false},
		} {
			devices := []*device.DeviceUsage{{
				ID: "dev-0", Count: 10, Totalmem: 1000, Totalcore: tc.total, Usedcores: tc.used,
				Type: AMDDevice, Health: true, CustomInfo: tc.info,
			}}
			req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, Coresreq: tc.coresReq}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			ok, got, _ := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, tc.wantOK, ok, tc.name)
			if tc.wantOK {
				assert.Equal(t, tc.wantCores, got[AMDDevice][0].Usedcores, tc.name)
			}
		}
	})

	t.Run("retains the registered product type in the allocation", func(t *testing.T) {
		const productType = "AMD_Instinct_MI300X_VF"
		devices := []*device.DeviceUsage{
			{
				ID: "dev-0", Index: 0, Used: 0, Count: 2,
				Usedmem: 0, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: productType, Health: true, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, Coresreq: 10}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, got, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok)
		assert.Equal(t, productType, got[AMDDevice][0].Type)
		assert.Equal(t, "", reason)
	})

	t.Run("clamps a positive percentage to at least one CU", func(t *testing.T) {
		devices := []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Count: 2, Totalmem: 1000, Totalcore: 64,
			Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
		}}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, Coresreq: 1}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, got, _ := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok)
		assert.Equal(t, int64(1), got[AMDDevice][0].Usedcores)
	})

	t.Run("rejects an out of range core request", func(t *testing.T) {
		devices := []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Count: 2, Totalmem: 1000, Totalcore: 64,
			Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
		}}
		for _, cores := range []int64{101, 150, 200, -1} {
			req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, Coresreq: cores}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

			ok, _, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, false, ok)
			assert.Equal(t, "core limit out of range", reason)
		}
	})

	t.Run("empty devices with invalid coresreq returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, Coresreq: 150}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
		ok, _, reason := dev.Fit([]*device.DeviceUsage{}, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Equal(t, "core limit out of range", reason)
	})

	t.Run("mismatched device type with invalid coresreq returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, Coresreq: -1}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
		mismatchDevs := []*device.DeviceUsage{
			{ID: "other-0", Type: "OtherType", Health: true},
		}
		ok, _, reason := dev.Fit(mismatchDevs, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Equal(t, "core limit out of range", reason)
	})

	t.Run("insufficient memory", func(t *testing.T) {
		devices := []*device.DeviceUsage{
			{
				ID: "dev-0", Index: 0, Used: 0, Count: 2,
				Usedmem: 900, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 500, MemPercentagereq: 0, Coresreq: 10}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, _, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.CardInsufficientMemory))
	})

	t.Run("insufficient core", func(t *testing.T) {
		devices := []*device.DeviceUsage{
			{
				ID: "dev-0", Index: 0, Used: 0, Count: 2,
				Usedmem: 0, Totalmem: 1000, Totalcore: 10, Usedcores: 9,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, MemPercentagereq: 0, Coresreq: 100}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, _, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.CardInsufficientCore))
	})

	t.Run("uuid mismatch (use)", func(t *testing.T) {
		devices := []*device.DeviceUsage{
			{
				ID: "dev-1", Index: 0, Used: 0, Count: 2,
				Usedmem: 0, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, MemPercentagereq: 0, Coresreq: 10}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AMDUseUUID: "dev-0"}}}

		ok, _, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.CardUUIDMismatch))
	})

	t.Run("time slicing exhausted", func(t *testing.T) {
		devices := []*device.DeviceUsage{
			{
				ID: "dev-0", Index: 0, Used: 2, Count: 2,
				Usedmem: 0, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, MemPercentagereq: 0, Coresreq: 10}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, _, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.CardTimeSlicingExhausted))
	})

	t.Run("unhealthy device is rejected", func(t *testing.T) {
		devices := []*device.DeviceUsage{
			{
				ID: "dev-0", Index: 0, Used: 0, Count: 2,
				Usedmem: 0, Totalmem: 1000, Totalcore: 100, Usedcores: 0,
				Type: AMDDevice, Health: false, CustomInfo: map[string]any{},
			},
		}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 100, MemPercentagereq: 0, Coresreq: 10}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}

		ok, _, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.CardNotHealth))
	})
}

func TestCheckAMDType(t *testing.T) {
	tests := []struct {
		name     string
		annos    map[string]string
		cardType string
		want     bool
	}{
		{"no annotations", map[string]string{}, "MI300X", true},
		{"matching use type", map[string]string{AMDInUse: "MI300"}, "MI300X", true},
		{"non-matching use type", map[string]string{AMDInUse: "MI250"}, "MI300X", false},
		{"matching nouse type excludes card", map[string]string{AMDNoUse: "MI300"}, "MI300X", false},
		{"non-matching nouse type keeps card", map[string]string{AMDNoUse: "MI250"}, "MI300X", true},
		// Regression: an empty nouse-gputype annotation must not exclude every card.
		{"empty nouse annotation keeps card", map[string]string{AMDNoUse: ""}, "MI300X", true},
		{"empty use annotation keeps card", map[string]string{AMDInUse: ""}, "MI300X", true},
		{"whitespace-only nouse annotation keeps card", map[string]string{AMDNoUse: "   "}, "MI300X", true},
		{"whitespace-only use annotation keeps card", map[string]string{AMDInUse: "   "}, "MI300X", true},
		// Regression: a trailing/leading empty member in a comma-separated list must not
		// match every card via strings.Contains(cardType, "").
		{"nouse with trailing comma only excludes named type", map[string]string{AMDNoUse: "MI250,"}, "MI300X", true},
		{"nouse with leading comma only excludes named type", map[string]string{AMDNoUse: ",MI250"}, "MI300X", true},
		{"nouse with blank member still excludes named type", map[string]string{AMDNoUse: " MI250 , "}, "MI250X", false},
		{"nouse with only commas keeps card", map[string]string{AMDNoUse: ", "}, "MI300X", true},
		{"use with trailing comma matches named type only", map[string]string{AMDInUse: "MI300,"}, "MI250X", false},
		{"use with only commas rejects card", map[string]string{AMDInUse: ", "}, "MI300X", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkAMDType(tt.annos, tt.cardType)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMemoryPercentage(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{
		ResourceCountName:            "amd.com/gpu",
		ResourceMemoryName:           "amd.com/gpumem",
		ResourceMemoryPercentageName: "amd.com/gpumem-percentage",
	})
	ctr := func(pct string) *corev1.Container {
		return &corev1.Container{
			Name: "c1",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"amd.com/gpu":               *resource.NewQuantity(1, resource.DecimalSI),
				"amd.com/gpumem-percentage": resource.MustParse(pct),
			}},
		}
	}

	t.Run("mutate admits a percentage-only container", func(t *testing.T) {
		c := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"amd.com/gpumem-percentage": *resource.NewQuantity(50, resource.DecimalSI),
		}}}
		ok, err := dev.MutateAdmission(c, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, true, ok)
		got, err := dev.GenerateResourceRequests(c)
		assert.NilError(t, err)
		assert.Equal(t, int64(1), got.Nums)
		assert.Equal(t, int64(50), got.MemPercentagereq)
	})

	t.Run("a percentage only in requests still gets one card", func(t *testing.T) {
		c := &corev1.Container{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			"amd.com/gpumem-percentage": *resource.NewQuantity(50, resource.DecimalSI),
		}}}
		ok, err := dev.MutateAdmission(c, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, true, ok)
		got, err := dev.GenerateResourceRequests(c)
		assert.NilError(t, err)
		assert.Equal(t, int64(1), got.Nums)
		assert.Equal(t, int64(50), got.MemPercentagereq)
	})

	for _, bad := range []string{"101", "-1", "1500m"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			_, err := dev.MutateAdmission(ctr(bad), &corev1.Pod{})
			assert.ErrorContains(t, err, "must be an integer between 0 and 100")
			c := ctr(bad)
			delete(c.Resources.Limits, "amd.com/gpu")
			_, err = dev.MutateAdmission(c, &corev1.Pod{})
			assert.ErrorContains(t, err, "must be an integer between 0 and 100")
			_, err = dev.GenerateResourceRequests(ctr(bad))
			assert.ErrorContains(t, err, "must be an integer between 0 and 100")
		})
	}

	t.Run("generate carries the percentage and ignores zero", func(t *testing.T) {
		got, err := dev.GenerateResourceRequests(ctr("40"))
		assert.NilError(t, err)
		assert.Equal(t, int64(40), got.MemPercentagereq)
		got, err = dev.GenerateResourceRequests(ctr("0"))
		assert.NilError(t, err)
		assert.Equal(t, int64(0), got.MemPercentagereq)
	})

	t.Run("fit converts the percentage to memory per card", func(t *testing.T) {
		devices := []*device.DeviceUsage{{
			ID: "dev-0", Count: 4, Totalmem: 16384, Totalcore: 100,
			Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
		}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, MemPercentagereq: 25, Coresreq: 50}
		ok, got, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, int64(4096), got[AMDDevice][0].Usedmem)

		// an absolute request wins over the percentage
		req.Memreq = 1024
		ok, got, reason = dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, int64(1024), got[AMDDevice][0].Usedmem)

		// 100% books the whole card
		req = device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, MemPercentagereq: 100, Coresreq: 50}
		_, got, _ = dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, int64(16384), got[AMDDevice][0].Usedmem)

		// not enough memory left on the only card
		devices[0].Usedmem = 14000
		req = device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, MemPercentagereq: 25, Coresreq: 50}
		ok, _, reason = dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.CardInsufficientMemory))
	})

	t.Run("tiny percentage on a small card still books memory", func(t *testing.T) {
		devices := []*device.DeviceUsage{{
			ID: "dev-0", Count: 4, Totalmem: 50, Totalcore: 100,
			Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
		}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, MemPercentagereq: 1, Coresreq: 50}
		_, got, _ := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, int64(1), got[AMDDevice][0].Usedmem)
	})
}

func TestFitNumaBind(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	gpus := func(numas ...int) []*device.DeviceUsage {
		var out []*device.DeviceUsage
		for i, n := range numas {
			out = append(out, &device.DeviceUsage{
				ID: fmt.Sprintf("dev-%d", i), Index: uint(i), Count: 2, Totalmem: 16000, Totalcore: 100,
				Numa: n, Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
			})
		}
		return out
	}
	pod := func(annos map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annos}}
	}
	numaOf := func(devices []*device.DeviceUsage, got device.ContainerDevices) []int {
		byID := map[string]int{}
		for _, d := range devices {
			byID[d.ID] = d.Numa
		}
		var out []int
		for _, c := range got {
			out = append(out, byID[c.UUID])
		}
		return out
	}
	req := device.ContainerDeviceRequest{Nums: 2, Type: AMDDevice, Memreq: 1000, Coresreq: 25}

	// With numa-bind the scheduler sorts the devices so each NUMA node is one run.
	t.Run("numa-bind puts both GPUs on one NUMA node", func(t *testing.T) {
		devices := gpus(0, 0, 1, 1)
		ok, got, reason := dev.Fit(devices, req, pod(map[string]string{AMDNumaBind: "true"}), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		numas := numaOf(devices, got[AMDDevice])
		assert.Equal(t, 2, len(numas))
		assert.Equal(t, numas[0], numas[1])
	})
	t.Run("without it the GPUs may span NUMA nodes", func(t *testing.T) {
		devices := gpus(0, 1, 0, 1)
		ok, got, reason := dev.Fit(devices, req, pod(nil), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		numas := numaOf(devices, got[AMDDevice])
		assert.Assert(t, numas[0] != numas[1])
	})
	t.Run("no NUMA node holds enough GPUs", func(t *testing.T) {
		ok, _, reason := dev.Fit(gpus(0, 1), req, pod(map[string]string{AMDNumaBind: "true"}), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.NumaNotFit), reason)
	})
	t.Run("a single GPU request ignores the bind", func(t *testing.T) {
		one := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 1000, Coresreq: 25}
		ok, got, reason := dev.Fit(gpus(0, 1), one, pod(map[string]string{AMDNumaBind: "true"}), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, 1, len(got[AMDDevice]))
	})
	t.Run("unknown NUMA (-1) on every GPU still fits", func(t *testing.T) {
		ok, _, reason := dev.Fit(gpus(-1, -1), req, pod(map[string]string{AMDNumaBind: "true"}), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
	})
	t.Run("a value that is not true leaves the bind off", func(t *testing.T) {
		devices := gpus(0, 1, 0, 1)
		ok, got, reason := dev.Fit(devices, req, pod(map[string]string{AMDNumaBind: "no"}), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		numas := numaOf(devices, got[AMDDevice])
		assert.Assert(t, numas[0] != numas[1])
	})
}

func TestDevices_Fit_ResourceQuota(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{
		ResourceCountName:  "amd.com/gpu",
		ResourceMemoryName: "amd.com/gpumem",
		ResourceCoreName:   "amd.com/gpucores",
	})
	original := device.DevicesMap
	device.DevicesMap = map[string]device.Devices{AMDDevice: dev}
	t.Cleanup(func() { device.DevicesMap = original })

	const ns = "amd-quota-test-ns"
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "amd-quota", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			"limits.amd.com/gpumem": resource.MustParse("6000"),
		}},
	}
	qm := device.NewQuotaManager()
	qm.AddQuota(quota)
	t.Cleanup(func() { qm.DelQuota(quota) })

	newDevices := func() []*device.DeviceUsage {
		return []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Count: 4, Totalmem: 16000, Totalcore: 100,
			Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
		}}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Annotations: map[string]string{}}}

	t.Run("a request inside the quota fits", func(t *testing.T) {
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 5000, Coresreq: 50}
		ok, _, reason := dev.Fit(newDevices(), req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
	})
	t.Run("an explicit request over the quota is denied", func(t *testing.T) {
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 7000, Coresreq: 50}
		ok, _, reason := dev.Fit(newDevices(), req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Equal(t, "1/1 ResourceQuotaNotFit", reason)
	})
	t.Run("a whole-card request is charged the whole card", func(t *testing.T) {
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Coresreq: 50}
		ok, _, reason := dev.Fit(newDevices(), req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Equal(t, "1/1 ResourceQuotaNotFit", reason)
	})
	t.Run("a percentage request is charged its resolved memory", func(t *testing.T) {
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, MemPercentagereq: 50, Coresreq: 50}
		ok, _, reason := dev.Fit(newDevices(), req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Equal(t, "1/1 ResourceQuotaNotFit", reason)
	})
	t.Run("memory already used in the namespace counts", func(t *testing.T) {
		qm.AddUsage(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}, device.PodDevices{
			AMDDevice: device.PodSingleDevice{{{UUID: "dev-0", Type: AMDDevice, Usedmem: 4000}}},
		})
		t.Cleanup(func() {
			qm.RmUsage(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}, device.PodDevices{
				AMDDevice: device.PodSingleDevice{{{UUID: "dev-0", Type: AMDDevice, Usedmem: 4000}}},
			})
		})
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 3000, Coresreq: 50}
		ok, _, reason := dev.Fit(newDevices(), req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Equal(t, "1/1 ResourceQuotaNotFit", reason)
	})
	t.Run("another namespace is not limited", func(t *testing.T) {
		other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Annotations: map[string]string{}}}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 7000, Coresreq: 50}
		ok, _, reason := dev.Fit(newDevices(), req, other, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
	})
	t.Run("the core quota counts the CUs of the card", func(t *testing.T) {
		const coreNS = "amd-core-quota-test-ns"
		corePod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: coreNS, Annotations: map[string]string{}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "earlier"}, {Name: "workload"}}},
		}
		// 50% of a card with 64 CUs next to the 32 CUs of the earlier container.
		allocated := device.PodDevices{AMDDevice: device.PodSingleDevice{
			{{UUID: "dev-0", Type: AMDDevice, Usedmem: 2000, Usedcores: 32}},
		}}
		req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 3000, Coresreq: 50}
		for limit, want := range map[string]bool{"64": true, "63": false} {
			coreQuota := &corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "amd-core-quota", Namespace: coreNS},
				Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits.amd.com/gpucores": resource.MustParse(limit)}},
			}
			qm.AddQuota(coreQuota)
			devices := newDevices()
			devices[0].Totalcore = 64
			ok, _, reason := dev.Fit(devices, req, corePod, &device.NodeInfo{}, &allocated)
			qm.DelQuota(coreQuota)
			assert.Equal(t, want, ok, reason)
			if !want {
				assert.Equal(t, "1/1 ResourceQuotaNotFit", reason)
			}
		}
	})
}

func TestCheckHealth(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	node := func(capacity, allocatable string) *corev1.Node {
		n := &corev1.Node{}
		if capacity != "" {
			n.Status.Capacity = corev1.ResourceList{"amd.com/gpu": resource.MustParse(capacity)}
		}
		if allocatable != "" {
			n.Status.Allocatable = corev1.ResourceList{"amd.com/gpu": resource.MustParse(allocatable)}
		}
		return n
	}

	t.Run("allocatable GPUs are healthy", func(t *testing.T) {
		health, update := dev.CheckHealth(AMDDevice, node("4", "4"))
		assert.Equal(t, true, health)
		assert.Equal(t, true, update)
	})
	t.Run("every GPU unhealthy: capacity stays, allocatable drops to zero", func(t *testing.T) {
		health, _ := dev.CheckHealth(AMDDevice, node("4", "0"))
		assert.Equal(t, false, health)
	})
	t.Run("allocatable missing is unhealthy", func(t *testing.T) {
		health, _ := dev.CheckHealth(AMDDevice, node("4", ""))
		assert.Equal(t, false, health)
	})
	t.Run("a node without the resource is unhealthy", func(t *testing.T) {
		health, _ := dev.CheckHealth(AMDDevice, &corev1.Node{})
		assert.Equal(t, false, health)
	})
	t.Run("part of the GPUs unhealthy keeps the node", func(t *testing.T) {
		health, _ := dev.CheckHealth(AMDDevice, node("4", "2"))
		assert.Equal(t, true, health)
	})
	t.Run("no resource name configured is always healthy", func(t *testing.T) {
		health, _ := InitAMDGPUDevice(AMDConfig{}).CheckHealth(AMDDevice, &corev1.Node{})
		assert.Equal(t, true, health)
	})
}

func TestMutateAdmissionRuntimeClass(t *testing.T) {
	gpu := func() *corev1.Container {
		return &corev1.Container{Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")},
		}}
	}
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu", RuntimeClassName: "amd"})

	t.Run("set when a GPU is requested", func(t *testing.T) {
		pod := &corev1.Pod{}
		ok, err := dev.MutateAdmission(gpu(), pod)
		assert.NilError(t, err)
		assert.Equal(t, true, ok)
		assert.Equal(t, "amd", *pod.Spec.RuntimeClassName)
	})
	t.Run("a runtime class chosen by the user is kept", func(t *testing.T) {
		own := "mine"
		pod := &corev1.Pod{Spec: corev1.PodSpec{RuntimeClassName: &own}}
		_, err := dev.MutateAdmission(gpu(), pod)
		assert.NilError(t, err)
		assert.Equal(t, "mine", *pod.Spec.RuntimeClassName)
	})
	t.Run("untouched for a zero GPU count", func(t *testing.T) {
		pod := &corev1.Pod{}
		ctr := &corev1.Container{Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"amd.com/gpu": resource.MustParse("0")},
		}}
		_, err := dev.MutateAdmission(ctr, pod)
		assert.NilError(t, err)
		assert.Assert(t, pod.Spec.RuntimeClassName == nil)
	})
	t.Run("untouched for a zero GPU count only in requests", func(t *testing.T) {
		// The webhook copies the count into the limits, so the check there sees it.
		memDev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu",
			ResourceMemoryName: "amd.com/gpumem", RuntimeClassName: "amd"})
		pod := &corev1.Pod{}
		ctr := &corev1.Container{Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{"amd.com/gpu": resource.MustParse("0")},
			Limits:   corev1.ResourceList{"amd.com/gpumem": resource.MustParse("1024")},
		}}
		ok, err := memDev.MutateAdmission(ctr, pod)
		assert.NilError(t, err)
		assert.Equal(t, true, ok)
		assert.Assert(t, pod.Spec.RuntimeClassName == nil)
	})
	t.Run("untouched without a GPU request", func(t *testing.T) {
		pod := &corev1.Pod{}
		ok, err := dev.MutateAdmission(&corev1.Container{}, pod)
		assert.NilError(t, err)
		assert.Equal(t, false, ok)
		assert.Assert(t, pod.Spec.RuntimeClassName == nil)
	})
	t.Run("untouched when not configured", func(t *testing.T) {
		pod := &corev1.Pod{}
		_, err := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"}).MutateAdmission(gpu(), pod)
		assert.NilError(t, err)
		assert.Assert(t, pod.Spec.RuntimeClassName == nil)
	})
}

func TestFitLinkBind(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	// Eight GPUs in two XGMI quads, {0,1,2,3} and {4,5,6,7} (the MI210 layout),
	// listed interleaved so a plain pass takes one GPU from each.
	bdf := func(i int) string { return fmt.Sprintf("0000:%02x:00.0", i+0x10) }
	quad := func(i int) []int {
		if i < 4 {
			return []int{0, 1, 2, 3}
		}
		return []int{4, 5, 6, 7}
	}
	gpus := func() []*device.DeviceUsage {
		var out []*device.DeviceUsage
		for _, i := range []int{0, 4, 1, 5, 2, 6, 3, 7} {
			var peers []any // what a JSON decode of the node annotation yields
			for _, j := range quad(i) {
				if j != i {
					peers = append(peers, bdf(j))
				}
			}
			out = append(out, &device.DeviceUsage{
				ID: fmt.Sprintf("dev-%d", i), Index: uint(i), Count: 2, Totalmem: 16000, Totalcore: 100,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{"pciBDF": bdf(i), "xgmiPeers": peers},
			})
		}
		return out
	}
	pod := func(annos map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annos}}
	}
	req := func(n int64) device.ContainerDeviceRequest {
		return device.ContainerDeviceRequest{Nums: n, Type: AMDDevice, Memreq: 1000, Coresreq: 25}
	}
	quadOf := func(got device.ContainerDevices) map[string]bool {
		out := map[string]bool{}
		for _, c := range got {
			var i int
			_, _ = fmt.Sscanf(c.UUID, "dev-%d", &i)
			out[fmt.Sprint(i/4)] = true
		}
		return out
	}
	bind := map[string]string{AMDLinkBind: "true"}

	t.Run("a linked group of 4 stays inside one quad", func(t *testing.T) {
		ok, got, reason := dev.Fit(gpus(), req(4), pod(bind), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, 4, len(got[AMDDevice]))
		assert.Equal(t, 1, len(quadOf(got[AMDDevice])))
	})
	t.Run("a linked pair is two GPUs of one quad", func(t *testing.T) {
		ok, got, reason := dev.Fit(gpus(), req(2), pod(bind), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, 1, len(quadOf(got[AMDDevice])))
	})
	t.Run("without the bind the same request crosses quads", func(t *testing.T) {
		ok, got, reason := dev.Fit(gpus(), req(4), pod(nil), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, 2, len(quadOf(got[AMDDevice])))
	})
	t.Run("5 GPUs cannot be one clique", func(t *testing.T) {
		ok, _, reason := dev.Fit(gpus(), req(5), pod(bind), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.GPULinkNotFit), reason)
	})
	t.Run("a busy GPU in the first quad moves the pod to the other", func(t *testing.T) {
		devices := gpus()
		for _, d := range devices {
			if d.ID == "dev-1" {
				d.Used = d.Count
			}
		}
		ok, got, reason := dev.Fit(devices, req(4), pod(bind), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, true, quadOf(got[AMDDevice])["1"])
		assert.Equal(t, 1, len(quadOf(got[AMDDevice])))
	})
	t.Run("GPUs that publish no links cannot satisfy a bind", func(t *testing.T) {
		bare := []*device.DeviceUsage{}
		for _, d := range gpus()[:2] {
			d.CustomInfo = map[string]any{"pciBDF": d.CustomInfo["pciBDF"]}
			bare = append(bare, d)
		}
		ok, _, _ := dev.Fit(bare, req(2), pod(bind), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
	})
	t.Run("one GPU ignores the bind", func(t *testing.T) {
		ok, _, reason := dev.Fit(gpus(), req(1), pod(bind), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
	})
	t.Run("peers as a string slice work too", func(t *testing.T) {
		a := &device.DeviceUsage{CustomInfo: map[string]any{"pciBDF": "a", "xgmiPeers": []string{"b"}}}
		b := &device.DeviceUsage{CustomInfo: map[string]any{"pciBDF": "b", "xgmiPeers": []string{"a"}}}
		assert.Equal(t, true, xgmiLinked(a, b))
		b.CustomInfo["xgmiPeers"] = []string{}
		assert.Equal(t, false, xgmiLinked(a, b)) // both ends have to agree
	})
}

func TestFitTopologyAware(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	bdf := func(i int) string { return fmt.Sprintf("0000:%02x:00.0", i+0x10) }
	// Eight GPUs in two XGMI quads, {0..3} and {4..7}, listed interleaved. numaOf
	// maps a GPU index to its NUMA node.
	build := func(numaOf func(int) int, linked bool) []*device.DeviceUsage {
		var out []*device.DeviceUsage
		for _, i := range []int{0, 4, 1, 5, 2, 6, 3, 7} {
			info := map[string]any{"pciBDF": bdf(i)}
			if linked {
				var peers []any
				for j := i / 4 * 4; j < i/4*4+4; j++ {
					if j != i {
						peers = append(peers, bdf(j))
					}
				}
				info["xgmiPeers"] = peers
			}
			out = append(out, &device.DeviceUsage{
				ID: fmt.Sprintf("dev-%d", i), Index: uint(i), Count: 2, Totalmem: 16000, Totalcore: 100,
				Numa: numaOf(i), Type: AMDDevice, Health: true, CustomInfo: info,
			})
		}
		return out
	}
	sameNuma := func(int) int { return 0 }
	pod := func(annos map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annos}}
	}
	req := func(n int64) device.ContainerDeviceRequest {
		return device.ContainerDeviceRequest{Nums: n, Type: AMDDevice, Memreq: 1000, Coresreq: 25}
	}
	topo := map[string]string{util.GPUSchedulerPolicyAnnotationKey: string(util.GPUSchedulerPolicyTopology)}
	idxs := func(got device.ContainerDevices) []int {
		var out []int
		for _, c := range got {
			var i int
			_, _ = fmt.Sscanf(c.UUID, "dev-%d", &i)
			out = append(out, i)
		}
		slices.Sort(out)
		return out
	}

	t.Run("a group of 4 is one XGMI quad", func(t *testing.T) {
		ok, got, reason := dev.Fit(build(sameNuma, true), req(4), pod(topo), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		g := idxs(got[AMDDevice])
		assert.Assert(t, slices.Equal(g, []int{0, 1, 2, 3}) || slices.Equal(g, []int{4, 5, 6, 7}), "%v", g)
	})
	t.Run("without the policy the first GPUs are taken, across quads", func(t *testing.T) {
		ok, got, reason := dev.Fit(build(sameNuma, true), req(4), pod(nil), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		g := idxs(got[AMDDevice])
		assert.Assert(t, !slices.Equal(g, []int{0, 1, 2, 3}) && !slices.Equal(g, []int{4, 5, 6, 7}), "%v", g)
	})
	t.Run("5 GPUs still fit and contain a whole quad", func(t *testing.T) {
		ok, got, reason := dev.Fit(build(sameNuma, true), req(5), pod(topo), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		g := idxs(got[AMDDevice])
		assert.Equal(t, 5, len(g))
		inQuad := func(lo int) int {
			n := 0
			for _, i := range g {
				if i >= lo && i < lo+4 {
					n++
				}
			}
			return n
		}
		assert.Assert(t, inQuad(0) == 4 || inQuad(4) == 4, "%v", g)
	})
	t.Run("without links the NUMA node decides", func(t *testing.T) {
		numa := func(i int) int { return i % 2 } // even GPUs on NUMA 0, odd on NUMA 1
		ok, got, reason := dev.Fit(build(numa, false), req(2), pod(topo), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		g := idxs(got[AMDDevice])
		assert.Equal(t, g[0]%2, g[1]%2)
	})
	t.Run("numa-bind limits the choice to one NUMA node", func(t *testing.T) {
		numa := func(i int) int { return i % 2 }
		annos := map[string]string{util.GPUSchedulerPolicyAnnotationKey: string(util.GPUSchedulerPolicyTopology), AMDNumaBind: "true"}
		ok, got, reason := dev.Fit(build(numa, true), req(2), pod(annos), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		g := idxs(got[AMDDevice])
		assert.Equal(t, g[0]%2, g[1]%2)
		ok, _, reason = dev.Fit(build(numa, true), req(5), pod(annos), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.NumaNotFit), reason)
	})
	t.Run("link-bind still demands a clique", func(t *testing.T) {
		annos := map[string]string{util.GPUSchedulerPolicyAnnotationKey: string(util.GPUSchedulerPolicyTopology), AMDLinkBind: "true"}
		ok, _, reason := dev.Fit(build(sameNuma, true), req(5), pod(annos), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.GPULinkNotFit), reason)
	})
	t.Run("not enough free GPUs fails as before", func(t *testing.T) {
		ok, _, _ := dev.Fit(build(sameNuma, true)[:3], req(4), pod(topo), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
	})
	t.Run("a single GPU keeps the plain path", func(t *testing.T) {
		ok, got, reason := dev.Fit(build(sameNuma, true), req(1), pod(topo), &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		assert.Equal(t, 1, len(got[AMDDevice]))
	})
}

func TestFitTopologyQuotaAndNumaGroups(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem", ResourceCoreName: "amd.com/gpucores"})
	original := device.DevicesMap
	device.DevicesMap = map[string]device.Devices{AMDDevice: dev}
	t.Cleanup(func() { device.DevicesMap = original })

	bdf := func(i int) string { return fmt.Sprintf("0000:%02x:00.0", i+0x10) }
	// Eight GPUs in two XGMI quads, {0..3} and {4..7}, listed interleaved.
	gpus := func() []*device.DeviceUsage {
		var out []*device.DeviceUsage
		for _, i := range []int{0, 4, 1, 5, 2, 6, 3, 7} {
			var peers []any
			for j := i / 4 * 4; j < i/4*4+4; j++ {
				if j != i {
					peers = append(peers, bdf(j))
				}
			}
			out = append(out, &device.DeviceUsage{
				ID: fmt.Sprintf("dev-%d", i), Index: uint(i), Count: 2, Totalmem: 16000, Totalcore: 100,
				Type: AMDDevice, Health: true, CustomInfo: map[string]any{"pciBDF": bdf(i), "xgmiPeers": peers},
			})
		}
		return out
	}
	const ns = "amd-topology-quota-ns"
	setQuota := func(t *testing.T, mem string) {
		q := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "amd-quota", Namespace: ns},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits.amd.com/gpumem": resource.MustParse(mem)}},
		}
		qm := device.NewQuotaManager()
		qm.AddQuota(q)
		t.Cleanup(func() { qm.DelQuota(q) })
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Annotations: map[string]string{
		util.GPUSchedulerPolicyAnnotationKey: string(util.GPUSchedulerPolicyTopology),
	}}}
	req := device.ContainerDeviceRequest{Nums: 4, Type: AMDDevice, Memreq: 1000, Coresreq: 25}

	t.Run("a quota that covers the request does not cut the candidates", func(t *testing.T) {
		setQuota(t, "4000")
		ok, got, reason := dev.Fit(gpus(), req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
		quad := -1
		for _, c := range got[AMDDevice] {
			var i int
			_, _ = fmt.Sscanf(c.UUID, "dev-%d", &i)
			if quad < 0 {
				quad = i / 4
			}
			assert.Equal(t, quad, i/4, "the group is one XGMI quad, got %v", got[AMDDevice])
		}
	})
	t.Run("the chosen group as a whole must fit the quota", func(t *testing.T) {
		setQuota(t, "3000")
		ok, _, reason := dev.Fit(gpus(), req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, false, ok)
		assert.Assert(t, strings.Contains(reason, common.ResourceQuotaNotFit), reason)
	})

	t.Run("numa-bind searches each NUMA node on its own", func(t *testing.T) {
		var devices []*device.DeviceUsage
		var candidates device.ContainerDevices
		for i := range 40 {
			devices = append(devices, &device.DeviceUsage{ID: fmt.Sprintf("n-%d", i), Numa: i % 2, CustomInfo: map[string]any{"pciBDF": bdf(i)}})
			candidates = append(candidates, device.ContainerDevice{UUID: fmt.Sprintf("n-%d", i)})
		}
		start := time.Now()
		got, ok := bestLinkedCombination(devices, candidates, 8, true, nil)
		assert.Equal(t, true, ok)
		assert.Assert(t, time.Since(start) < time.Second, "40 candidates must not be searched exhaustively")
		numa := map[int]bool{}
		for _, c := range got {
			var i int
			_, _ = fmt.Sscanf(c.UUID, "n-%d", &i)
			numa[i%2] = true
		}
		assert.Equal(t, 1, len(numa), "every pick sits on one NUMA node")
	})
	t.Run("numa-bind keeps the best linked group inside a NUMA node", func(t *testing.T) {
		var devices []*device.DeviceUsage
		var candidates device.ContainerDevices
		// NUMA 0 holds 6 unlinked GPUs, NUMA 1 holds an XGMI quad and 4 loose ones
		for i := range 14 {
			numa := 0
			info := map[string]any{"pciBDF": bdf(i)}
			if i >= 6 {
				numa = 1
				if i < 10 {
					var peers []any
					for j := 6; j < 10; j++ {
						if j != i {
							peers = append(peers, bdf(j))
						}
					}
					info["xgmiPeers"] = peers
				}
			}
			devices = append(devices, &device.DeviceUsage{ID: fmt.Sprintf("g-%d", i), Numa: numa, CustomInfo: info})
			candidates = append(candidates, device.ContainerDevice{UUID: fmt.Sprintf("g-%d", i)})
		}
		got, ok := bestLinkedCombination(devices, candidates, 4, true, nil)
		assert.Equal(t, true, ok)
		for _, c := range got {
			var i int
			_, _ = fmt.Sscanf(c.UUID, "g-%d", &i)
			assert.Assert(t, i >= 6 && i < 10, "picked %v", got)
		}
	})
}

func TestMutateAdmissionDefaultsTheGPUCount(t *testing.T) {
	cfg := AMDConfig{
		ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem",
		ResourceMemoryPercentageName: "amd.com/gpumem-percentage", ResourceCoreName: "amd.com/gpucores",
	}
	ctr := func(limits, requests corev1.ResourceList) *corev1.Container {
		return &corev1.Container{Resources: corev1.ResourceRequirements{Limits: limits, Requests: requests}}
	}
	q := func(n int64) resource.Quantity { return *resource.NewQuantity(n, resource.DecimalSI) }
	countOf := func(c *corev1.Container) int64 {
		v, ok := c.Resources.Limits["amd.com/gpu"]
		if !ok {
			return -1
		}
		return v.Value()
	}

	for name, tc := range map[string]struct {
		c    *corev1.Container
		want int64
		ok   bool
	}{
		"memory alone":                 {ctr(corev1.ResourceList{"amd.com/gpumem": q(4096)}, nil), 1, true},
		"cores alone":                  {ctr(corev1.ResourceList{"amd.com/gpucores": q(25)}, nil), 1, true},
		"percentage alone":             {ctr(corev1.ResourceList{"amd.com/gpumem-percentage": q(50)}, nil), 1, true},
		"percentage in requests":       {ctr(nil, corev1.ResourceList{"amd.com/gpumem-percentage": q(50)}), 1, true},
		"an explicit count is kept":    {ctr(corev1.ResourceList{"amd.com/gpu": q(3), "amd.com/gpumem": q(4096)}, nil), 3, true},
		"a request-only count is kept": {ctr(corev1.ResourceList{"amd.com/gpumem": q(4096)}, corev1.ResourceList{"amd.com/gpu": q(3)}), 3, true},
		"no AMD resource":              {ctr(corev1.ResourceList{"cpu": q(1)}, nil), -1, false},
	} {
		t.Run(name, func(t *testing.T) {
			ok, err := InitAMDGPUDevice(cfg).MutateAdmission(tc.c, &corev1.Pod{})
			assert.NilError(t, err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, countOf(tc.c))
		})
	}

	t.Run("the default count is configurable", func(t *testing.T) {
		c := ctr(corev1.ResourceList{"amd.com/gpumem": q(4096)}, nil)
		cfg2 := cfg
		cfg2.DefaultGPUNum = 2
		ok, err := InitAMDGPUDevice(cfg2).MutateAdmission(c, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, true, ok)
		assert.Equal(t, int64(2), countOf(c))
	})
}

func TestGenerateResourceRequestsDefaults(t *testing.T) {
	q := func(n int64) resource.Quantity { return *resource.NewQuantity(n, resource.DecimalSI) }
	dev := InitAMDGPUDevice(AMDConfig{
		ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem",
		ResourceMemoryPercentageName: "amd.com/gpumem-percentage", ResourceCoreName: "amd.com/gpucores",
		DefaultMemory: 4096, DefaultCores: 40,
	})
	req := func(limits corev1.ResourceList) device.ContainerDeviceRequest {
		got, err := dev.GenerateResourceRequests(&corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits}})
		assert.NilError(t, err)
		return got
	}
	got := req(corev1.ResourceList{"amd.com/gpu": q(1)})
	assert.Equal(t, int64(4096), got.Memreq)
	assert.Equal(t, int64(40), got.Coresreq)

	got = req(corev1.ResourceList{"amd.com/gpu": q(1), "amd.com/gpumem": q(1000), "amd.com/gpucores": q(10)})
	assert.Equal(t, int64(1000), got.Memreq)
	assert.Equal(t, int64(10), got.Coresreq)

	// a percentage replaces the default memory
	got = req(corev1.ResourceList{"amd.com/gpu": q(1), "amd.com/gpumem-percentage": q(50)})
	assert.Equal(t, int64(0), got.Memreq)
	assert.Equal(t, int64(50), got.MemPercentagereq)

	// a memory request without a limit is read, and an explicit 0 keeps the whole GPU
	r, err := dev.GenerateResourceRequests(&corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{
		Limits: corev1.ResourceList{"amd.com/gpu": q(1)}, Requests: corev1.ResourceList{"amd.com/gpumem": q(2048)}}})
	assert.NilError(t, err)
	assert.Equal(t, int64(2048), r.Memreq)
	got = req(corev1.ResourceList{"amd.com/gpu": q(1), "amd.com/gpumem": q(0)})
	assert.Equal(t, int64(0), got.Memreq)
	got = req(corev1.ResourceList{"amd.com/gpu": q(1), "amd.com/gpumem-percentage": q(0)})
	assert.Equal(t, int64(0), got.Memreq)

	// no defaults configured: the whole GPU, all cores
	plain := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem", ResourceCoreName: "amd.com/gpucores"})
	got, err = plain.GenerateResourceRequests(&corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"amd.com/gpu": q(1)}}})
	assert.NilError(t, err)
	assert.Equal(t, int64(0), got.Memreq)
	assert.Equal(t, int64(100), got.Coresreq)
}

// With compute sharing a container without cores takes none, so a memory
// slice fits next to a pod that holds every CU, while cores and a whole GPU
// are counted as before.
func TestComputeSharing(t *testing.T) {
	q := func(n int64) resource.Quantity { return *resource.NewQuantity(n, resource.DecimalSI) }
	cfg := AMDConfig{ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem", ResourceCoreName: "amd.com/gpucores", DefaultCores: 40}
	fit := func(sharing bool, limits corev1.ResourceList) (bool, int64) {
		cfg.ComputeSharing = sharing
		dev := InitAMDGPUDevice(cfg)
		req, err := dev.GenerateResourceRequests(&corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits}})
		assert.NilError(t, err)
		busy := []*device.DeviceUsage{{
			ID: "dev-0", Count: 10, Used: 1, Totalmem: 16000, Usedmem: 4000, Totalcore: 64, Usedcores: 64,
			Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
		}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
		ok, got, _ := dev.Fit(busy, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		if !ok {
			return false, 0
		}
		return true, got[AMDDevice][0].Usedcores
	}
	slice := corev1.ResourceList{"amd.com/gpu": q(1), "amd.com/gpumem": q(4000)}
	ok, cores := fit(true, slice)
	assert.Assert(t, ok, "a memory slice shares the CUs")
	assert.Equal(t, int64(0), cores)
	ok, _ = fit(false, slice)
	assert.Assert(t, !ok, "without sharing it takes the default cores")
	ok, _ = fit(true, corev1.ResourceList{"amd.com/gpu": q(1), "amd.com/gpumem": q(4000), "amd.com/gpucores": q(50)})
	assert.Assert(t, !ok, "a core request keeps its own CUs")

	cfg.ComputeSharing = true
	idle := []*device.DeviceUsage{{
		ID: "dev-0", Count: 10, Totalmem: 16000, Totalcore: 64,
		Type: AMDDevice, Health: true, CustomInfo: map[string]any{},
	}}
	dev := InitAMDGPUDevice(cfg)
	req, err := dev.GenerateResourceRequests(&corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"amd.com/gpu": q(1)}}})
	assert.NilError(t, err)
	ok, got, _ := dev.Fit(idle, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Assert(t, ok)
	assert.Equal(t, int64(64), got[AMDDevice][0].Usedcores, "a whole GPU still takes every CU")
}

func TestFitSkipsCordonedDevices(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	devices := func() []*device.DeviceUsage {
		var out []*device.DeviceUsage
		for _, id := range []string{"dev-0", "dev-1"} {
			out = append(out, &device.DeviceUsage{ID: id, Count: 2, Totalmem: 16000, Totalcore: 100, Type: AMDDevice, Health: true, CustomInfo: map[string]any{}})
		}
		return out
	}
	node := func(annos map[string]string) *device.NodeInfo {
		return &device.NodeInfo{Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: annos}}}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
	req := device.ContainerDeviceRequest{Nums: 1, Type: AMDDevice, Memreq: 1000, Coresreq: 25}

	ok, got, reason := dev.Fit(devices(), req, pod, node(map[string]string{common.DeviceCordonAnnotation: "dev-1, other"}), &device.PodDevices{})
	assert.Equal(t, true, ok, reason)
	assert.Equal(t, "dev-0", got[AMDDevice][0].UUID)

	ok, _, reason = dev.Fit(devices(), req, pod, node(map[string]string{common.DeviceCordonAnnotation: "dev-0,dev-1"}), &device.PodDevices{})
	assert.Equal(t, false, ok)
	assert.Assert(t, strings.Contains(reason, common.CardCordoned), reason)

	// no annotation, an empty one, and no node info at all cordon nothing
	for _, n := range []*device.NodeInfo{node(nil), node(map[string]string{common.DeviceCordonAnnotation: " , "}), {}, nil} {
		ok, _, reason = dev.Fit(devices(), req, pod, n, &device.PodDevices{})
		assert.Equal(t, true, ok, reason)
	}
}

func TestFitRejectsCoreRequestWhenDeviceReportsNoCores(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{})
	devices := []*device.DeviceUsage{{ID: "gpu-0", Type: AMDDevice, Health: true, Count: 1, Totalmem: 1000}}
	request := device.ContainerDeviceRequest{Type: AMDDevice, Nums: 1, Memreq: 100, Coresreq: 10}
	ok, _, reason := dev.Fit(devices, request, &corev1.Pod{}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, ok, false)
	assert.Assert(t, strings.Contains(reason, common.CardInsufficientCore), "reason: %s", reason)
}

func TestRequestedCoresForPartialMemoryWithoutCoreLimit(t *testing.T) {
	dev := &device.DeviceUsage{Totalmem: 1000, Totalcore: 80}
	assert.Equal(t, requestedCores(dev, 500, 0), int64(0))
}

func TestScoringResourcesResolvesMemoryAndCores(t *testing.T) {
	backend := InitAMDGPUDevice(AMDConfig{})
	card := &device.DeviceUsage{Totalmem: 1000, Totalcore: 80}
	memory, cores := backend.ScoringResources(card, device.ContainerDeviceRequest{MemPercentagereq: 25, Coresreq: 50})
	assert.Equal(t, memory, int64(250))
	assert.Equal(t, cores, int64(40))
}

func TestAMDDevices_LockAndReleaseNodeLock(t *testing.T) {
	prevClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = prevClient })

	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu"})
	podWithoutDevice := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plain-pod", Namespace: "default"},
	}
	podWithDevice := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "amd-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"amd.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	t.Run("pod without device skips lock and release", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "amd-node-skip",
				Annotations: map[string]string{},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.LockNode(node, podWithoutDevice))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked := got.Annotations[NodeLockAMD]
		assert.Equal(t, locked, false)

		got.Annotations = map[string]string{NodeLockAMD: "ts,default,plain-pod"}
		_, err = client.KubeClient.CoreV1().Nodes().Update(context.Background(), got, metav1.UpdateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.ReleaseNodeLock(got, podWithoutDevice))
		got, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked = got.Annotations[NodeLockAMD]
		assert.Equal(t, locked, true)
	})

	t.Run("pod with device acquires and releases node lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "amd-node-lock",
				Annotations: map[string]string{},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.LockNode(node, podWithDevice))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked := got.Annotations[NodeLockAMD]
		assert.Equal(t, locked, true)

		assert.NilError(t, dev.ReleaseNodeLock(got, podWithDevice))
		got, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked = got.Annotations[NodeLockAMD]
		assert.Equal(t, locked, false)
	})

	t.Run("another pod owns the lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		otherLock := time.Now().Format(time.RFC3339) + ",default,other-pod"
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "amd-node-other-owner",
				Annotations: map[string]string{NodeLockAMD: otherLock},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		otherPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "other-pod", Namespace: "default"},
			Spec:       corev1.PodSpec{NodeName: node.Name},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		}
		_, err = client.KubeClient.CoreV1().Pods("default").Create(context.Background(), otherPod, metav1.CreateOptions{})
		assert.NilError(t, err)

		err = dev.LockNode(node, podWithDevice)
		assert.Assert(t, err != nil)

		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, got.Annotations[NodeLockAMD], otherLock)

		assert.NilError(t, dev.ReleaseNodeLock(got, podWithDevice))
		got, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, got.Annotations[NodeLockAMD], otherLock)
	})
}

func TestAMDDevices_NodeCleanUp(t *testing.T) {
	prevClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = prevClient })
	client.KubeClient = fake.NewClientset()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "amd-node-cleanup",
			Annotations: map[string]string{
				RegisterAnnos: "dev-0,2,16000,100,AMD,0,true:",
				"keep":        "yes",
			},
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	assert.NilError(t, err)

	dev := &AMDDevices{}
	assert.NilError(t, dev.NodeCleanUp(node.Name))

	got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	_, hasReg := got.Annotations[RegisterAnnos]
	assert.Equal(t, hasReg, false)
	assert.Equal(t, got.Annotations["keep"], "yes")
}

func TestAMDDevices_AddResourceUsage(t *testing.T) {
	dev := &AMDDevices{}
	usage := &device.DeviceUsage{
		ID:        "dev-0",
		Used:      1,
		Usedcores: 25,
		Usedmem:   4096,
	}
	ctr := &device.ContainerDevice{
		UUID:      "dev-0",
		Usedcores: 50,
		Usedmem:   2048,
	}

	assert.NilError(t, dev.AddResourceUsage(&corev1.Pod{}, usage, ctr))
	assert.Equal(t, usage.Used, int64(2))
	assert.Equal(t, usage.Usedcores, int64(75))
	assert.Equal(t, usage.Usedmem, int64(6144))
}

func TestAMDDevices_Fit_NumaBindingInsufficientCandidatesExcludesNumaNotFit(t *testing.T) {
	dev := &AMDDevices{}
	devices := []*device.DeviceUsage{
		{ID: "dev-0", Index: 0, Used: 1, Count: 10, Totalmem: 8192, Totalcore: 100, Type: AMDDevice, Health: true, Numa: 0},
		{ID: "dev-1", Index: 1, Used: 0, Count: 10, Totalmem: 8192, Totalcore: 100, Type: AMDDevice, Health: true, Numa: 1},
	}
	req := device.ContainerDeviceRequest{Nums: 2, Memreq: 1000, Coresreq: 25, Type: AMDDevice}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				AMDNumaBind:                          "true",
				util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyMutex.String(),
			},
		},
	}
	fit, _, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, !strings.Contains(reason, common.NumaNotFit), "unexpected NumaNotFit in reason: %s", reason)
	assert.Assert(t, strings.Contains(reason, common.ExclusiveDeviceAllocateConflict), "expected ExclusiveDeviceAllocateConflict in reason: %s", reason)
	assert.Assert(t, strings.Contains(reason, common.AllocatedCardsInsufficientRequest), "expected AllocatedCardsInsufficientRequest in reason: %s", reason)
}
