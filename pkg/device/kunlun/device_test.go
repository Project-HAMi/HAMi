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

package kunlun

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
)

func Test_KunlunDevices_CheckHealth(t *testing.T) {
	KunlunResourceCount = "kunlunxin.com/xpu"
	dev := &KunlunDevices{}

	node := func(name string, allocatable, capacity int64) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{},
				Capacity:    corev1.ResourceList{},
			},
		}
		if allocatable > 0 {
			n.Status.Allocatable[corev1.ResourceName(KunlunResourceCount)] = *resource.NewQuantity(allocatable, resource.DecimalSI)
		}
		if capacity > 0 {
			n.Status.Capacity[corev1.ResourceName(KunlunResourceCount)] = *resource.NewQuantity(capacity, resource.DecimalSI)
		}
		return n
	}

	healthy, needUpdate := dev.CheckHealth(KunlunGPUCommonWord, node("kunlun-health-absent", 0, 8))
	assert.Equal(t, healthy, false)
	assert.Equal(t, needUpdate, false)

	present := node("kunlun-health-present", 8, 8)
	healthy, needUpdate = dev.CheckHealth(KunlunGPUCommonWord, present)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, true)
	healthy, needUpdate = dev.CheckHealth(KunlunGPUCommonWord, present)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, false)

	// Allocatable is unchanged, but Capacity is what the device list is built from.
	resized := node("kunlun-health-present", 8, 4)
	healthy, needUpdate = dev.CheckHealth(KunlunGPUCommonWord, resized)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, true)
}

func Test_KunlunDevices_GenerateResourceRequests(t *testing.T) {
	KunlunResourceCount = "kunlunxin.com/xpu"

	tests := []struct {
		name string
		args *corev1.Container
		want device.ContainerDeviceRequest
	}{
		{
			name: "nothing requested",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{},
					Requests: corev1.ResourceList{},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "valid positive count",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(KunlunResourceCount): resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             KunlunGPUDevice,
				Memreq:           0,
				MemPercentagereq: 100,
				Coresreq:         0,
			},
		},
		{
			name: "zero count must not silently bypass quota",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(KunlunResourceCount): resource.MustParse("0"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "negative count must be rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(KunlunResourceCount): resource.MustParse("-1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "count no topology can place is rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(KunlunResourceCount): resource.MustParse("2147483647"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := KunlunDevices{}
			result, _ := dev.GenerateResourceRequests(test.args)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

func TestKunlunVDevices_Fit_Mutex(t *testing.T) {
	dev := &KunlunVDevices{}
	// 8 shareable VXPU devices, each already used but memory-matching, so
	// FitVXPU would accept them for sharing.
	devices := make([]*device.DeviceUsage, 8)
	for i := range devices {
		devices[i] = &device.DeviceUsage{Index: uint(i), Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}
	}
	req := device.ContainerDeviceRequest{Nums: 1, Memreq: 24576}
	nodeInfo := &device.NodeInfo{}
	allocated := &device.PodDevices{}

	// Default policy shares a used device.
	fit, _, _ := dev.Fit(devices, req, &corev1.Pod{}, nodeInfo, allocated)
	assert.Equal(t, fit, true)

	// Mutex policy has no idle device to use, so it must be rejected.
	mutexPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{"hami.io/gpu-scheduler-policy": "mutex"},
	}}
	fit, _, reason := dev.Fit(devices, req, mutexPod, nodeInfo, allocated)
	assert.Equal(t, fit, false)
	assert.Equal(t, reason, "8/8 "+common.ExclusiveDeviceAllocateConflict)
}

func TestKunlunFitFailureReasons(t *testing.T) {
	eight := func(health bool, used, usedmem int64, free ...int) []*device.DeviceUsage {
		ds := make([]*device.DeviceUsage, 8)
		for i := range ds {
			ds[i] = &device.DeviceUsage{ID: fmt.Sprintf("xpu-%d", i), Index: uint(i), Health: health, Used: used, Usedmem: usedmem, Totalmem: KunlunMaxMemory}
		}
		for _, i := range free {
			ds[i].Used, ds[i].Usedmem = 0, 0
		}
		return ds
	}
	single := func(health bool, used, usedmem int64) []*device.DeviceUsage {
		return []*device.DeviceUsage{{ID: "xpu-0", Index: 0, Health: health, Used: used, Usedmem: usedmem, Totalmem: KunlunMaxMemory}}
	}

	for _, c := range []struct {
		name       string
		dev        device.Devices
		devs       []*device.DeviceUsage
		req        device.ContainerDeviceRequest
		pod        *corev1.Pod
		wantFit    bool
		wantReason string
	}{
		{
			name:       "VXPU all cards unhealthy",
			dev:        &KunlunVDevices{},
			devs:       eight(false, 0, 0),
			req:        device.ContainerDeviceRequest{Nums: 1, Memreq: 24576},
			wantReason: "8/8 " + common.CardNotHealth,
		},
		{
			name:       "VXPU unhealthy card that is also used reports health",
			dev:        &KunlunVDevices{},
			devs:       single(false, 1, 24576),
			req:        device.ContainerDeviceRequest{Nums: 1, Memreq: 24576},
			wantReason: "1/1 " + common.CardNotHealth,
		},
		{
			name:       "XPU all cards in use",
			dev:        &KunlunDevices{},
			devs:       eight(true, 1, 0),
			req:        device.ContainerDeviceRequest{Nums: 1, Type: KunlunGPUDevice},
			wantReason: "8/8 " + common.CardTimeSlicingExhausted,
		},
		{
			name:       "VXPU card memory full",
			dev:        &KunlunVDevices{},
			devs:       eight(true, 4, KunlunMaxMemory),
			req:        device.ContainerDeviceRequest{Nums: 1, Memreq: 24576},
			wantReason: "8/8 " + common.CardInsufficientMemory,
		},
		{
			name:       "VXPU free memory but a different sharing profile",
			dev:        &KunlunVDevices{},
			devs:       single(true, 1, 24576),
			req:        device.ContainerDeviceRequest{Nums: 1, Memreq: 49152},
			wantReason: "1/1 " + common.CardMemoryProfileMismatch,
		},
		{
			name:       "XPU enough free cards split across wings is a NUMA failure",
			dev:        &KunlunDevices{},
			devs:       eight(true, 1, 0, 0, 5),
			req:        device.ContainerDeviceRequest{Nums: 2, Type: KunlunGPUDevice},
			wantReason: "1/8 " + common.NumaNotFit,
		},
		{
			name:       "VXPU enough free cards split across wings is a NUMA failure",
			dev:        &KunlunVDevices{},
			devs:       eight(true, 4, KunlunMaxMemory, 0, 5),
			req:        device.ContainerDeviceRequest{Nums: 2, Memreq: 24576},
			wantReason: "1/8 " + common.NumaNotFit,
		},
		{
			name:    "XPU free cards in one wing fit",
			dev:     &KunlunDevices{},
			devs:    eight(true, 1, 0, 0, 4),
			req:     device.ContainerDeviceRequest{Nums: 2, Type: KunlunGPUDevice},
			wantFit: true,
		},
		{
			name: "VXPU mutex policy with no-use uuid",
			dev:  &KunlunVDevices{},
			devs: eight(true, 1, 24576),
			req:  device.ContainerDeviceRequest{Nums: 1, Memreq: 24576},
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				"hami.io/gpu-scheduler-policy": "mutex",
				NoUseUUIDAnno:                  "xpu-0",
			}}},
			wantReason: "1/8 " + common.CardUUIDMismatch + ", 7/8 " + common.ExclusiveDeviceAllocateConflict,
		},
		{
			name: "VXPU mutex all cards full reports conflict",
			dev:  &KunlunVDevices{},
			devs: eight(true, 4, KunlunMaxMemory),
			req:  device.ContainerDeviceRequest{Nums: 1, Memreq: 24576},
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				"hami.io/gpu-scheduler-policy": "mutex",
			}}},
			wantReason: "8/8 " + common.ExclusiveDeviceAllocateConflict,
		},
		{
			name: "VXPU mutex different sharing profile reports conflict",
			dev:  &KunlunVDevices{},
			devs: single(true, 1, 24576),
			req:  device.ContainerDeviceRequest{Nums: 1, Memreq: 49152},
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				"hami.io/gpu-scheduler-policy": "mutex",
			}}},
			wantReason: "1/1 " + common.ExclusiveDeviceAllocateConflict,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			pod := c.pod
			if pod == nil {
				pod = &corev1.Pod{}
			}
			fit, _, reason := c.dev.Fit(c.devs, c.req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, fit, c.wantFit)
			assert.Equal(t, reason, c.wantReason)
		})
	}
}

func Test_graphSelect(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			d []*device.DeviceUsage
			c device.ContainerDeviceRequest
		}
		want1 []int
	}{
		{
			name: "full allocate",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 0, Health: true},
					{Index: 3, Used: 0, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 0, Health: true},
					{Index: 6, Used: 0, Health: true},
					{Index: 7, Used: 0, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 8},
			},
			want1: []int{0, 1, 2, 3, 4, 5, 6, 7},
		},
		{
			name: "full allocate not success",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 0, Health: true},
					{Index: 3, Used: 0, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 1, Health: true},
					{Index: 6, Used: 0, Health: true},
					{Index: 7, Used: 0, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 8},
			},
			want1: []int{},
		},
		{
			name: "allocate 2 cards",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 0, Health: true},
					{Index: 3, Used: 0, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 1, Health: true},
					{Index: 6, Used: 0, Health: true},
					{Index: 7, Used: 0, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 2},
			},
			want1: []int{4, 6},
		},
		{
			name: "allocate 1 card",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 0, Health: true},
					{Index: 3, Used: 0, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 1, Health: true},
					{Index: 6, Used: 0, Health: true},
					{Index: 7, Used: 0, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 1},
			},
			want1: []int{4},
		},
		{
			name: "allocate 1 card",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 0, Health: true},
					{Index: 3, Used: 0, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 0, Health: true},
					{Index: 6, Used: 1, Health: true},
					{Index: 7, Used: 1, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 1},
			},
			want1: []int{4},
		},
		{
			name: "allocate 2 card according to interconnect",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 1, Health: true},
					{Index: 1, Used: 1, Health: true},
					{Index: 2, Used: 1, Health: true},
					{Index: 3, Used: 0, Health: true},
					{Index: 4, Used: 1, Health: true},
					{Index: 5, Used: 1, Health: true},
					{Index: 6, Used: 1, Health: true},
					{Index: 7, Used: 0, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 2},
			},
			want1: []int{3, 7},
		},
		{
			name: "allocate 4 cards according to interconnect when have 5 cards",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 1, Health: true},
					{Index: 3, Used: 1, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 0, Health: true},
					{Index: 6, Used: 0, Health: true},
					{Index: 7, Used: 1, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 4},
			},
			want1: []int{0, 1, 4, 5},
		},
		{
			name: "allocate 4 cards according to interconnect when have 6 cards, leave 2 cards unconnected",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 0, Health: true},
					{Index: 3, Used: 1, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 0, Health: true},
					{Index: 6, Used: 1, Health: true},
					{Index: 7, Used: 0, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 4},
			},
			want1: []int{0, 1, 4, 5},
		},
		{
			name: "allocate 4 cards according to interconnect when have 6 cards, leave 2 cards connected",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Health: true},
					{Index: 1, Used: 0, Health: true},
					{Index: 2, Used: 1, Health: true},
					{Index: 3, Used: 0, Health: true},
					{Index: 4, Used: 0, Health: true},
					{Index: 5, Used: 0, Health: true},
					{Index: 6, Used: 1, Health: true},
					{Index: 7, Used: 0, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 4},
			},
			want1: []int{0, 1, 4, 5},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result1 := graghSelect(test.args.d, test.args.c, FitXPU)
			assert.DeepEqual(t, result1, test.want1)
		})
	}
}

func Test_graphSelectVXPU(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			d []*device.DeviceUsage
			c device.ContainerDeviceRequest
		}
		want1 []int
	}{
		{
			name: "full allocate with unused devices",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 1, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 2, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 3, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 4, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 5, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 6, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 7, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 8, Memreq: 24576},
			},
			want1: []int{0, 1, 2, 3, 4, 5, 6, 7},
		},
		{
			name: "allocate with matching memory requirements",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 1, Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 2, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 3, Used: 2, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 4, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 5, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 6, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 7, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 4, Memreq: 24576},
			},
			want1: []int{0, 1, 2, 3},
		},
		{
			name: "allocate with mixed memory requirements",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 1, Used: 2, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 2, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 3, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 4, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 5, Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 6, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 7, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 4, Memreq: 24576},
			},
			want1: []int{4, 5, 6, 7}, // select 4 devices starting from index 4
		},
		{
			name: "no suitable devices due to memory mismatch",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 1, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 2, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 3, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 4, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 5, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 6, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 7, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
				},
				c: device.ContainerDeviceRequest{Nums: 2, Memreq: 24576},
			},
			want1: []int{},
		},
		{
			name: "allocate 1 card with matching memory",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 1, Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 2, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 3, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 4, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 5, Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 6, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 7, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 1, Memreq: 24576},
			},
			want1: []int{0},
		},
		{
			name: "allocate 2 cards with different memory requirements",
			args: struct {
				d []*device.DeviceUsage
				c device.ContainerDeviceRequest
			}{
				d: []*device.DeviceUsage{
					{Index: 0, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 1, Used: 2, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 2, Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 3, Used: 1, Usedmem: 49152, Totalmem: 98304, Health: true}, // avgMem = 49152, doesn't match request
					{Index: 4, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 5, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
					{Index: 6, Used: 1, Usedmem: 24576, Totalmem: 98304, Health: true}, // avgMem = 24576, matches request
					{Index: 7, Used: 0, Usedmem: 0, Totalmem: 98304, Health: true},
				},
				c: device.ContainerDeviceRequest{Nums: 2, Memreq: 24576},
			},
			want1: []int{0, 1},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result1 := graghSelect(test.args.d, test.args.c, FitVXPU)
			assert.DeepEqual(t, result1, test.want1)
		})
	}
}

func Test_ScoreNode(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			node       *corev1.Node
			podDevices device.PodSingleDevice
			usage      []*device.DeviceUsage
			policy     string
		}
		want float32
	}{
		{
			name: "Scenario 1",
			args: struct {
				node       *corev1.Node
				podDevices device.PodSingleDevice
				usage      []*device.DeviceUsage
				policy     string
			}{
				node: &corev1.Node{},
				podDevices: device.PodSingleDevice{
					device.ContainerDevices{
						{
							Idx:  int(0),
							Type: KunlunGPUDevice,
						},
						{
							Idx:  int(1),
							Type: KunlunGPUDevice,
						},
						{
							Idx:  int(2),
							Type: KunlunGPUDevice,
						},
						{
							Idx:  int(3),
							Type: KunlunGPUDevice,
						},
						{
							Idx:  int(4),
							Type: KunlunGPUDevice,
						},
						{
							Idx:  int(5),
							Type: KunlunGPUDevice,
						},
						{
							Idx:  int(6),
							Type: KunlunGPUDevice,
						},
						{
							Idx:  int(7),
							Type: KunlunGPUDevice,
						},
					},
				},
				usage: []*device.DeviceUsage{
					{Index: 0, Used: 1, Type: KunlunGPUDevice},
					{Index: 1, Used: 1, Type: KunlunGPUDevice},
					{Index: 2, Used: 1, Type: KunlunGPUDevice},
					{Index: 3, Used: 1, Type: KunlunGPUDevice},
				},
				policy: "binpack",
			},
			want: float32(3000),
		},
		{
			name: "Scenario 2",
			args: struct {
				node       *corev1.Node
				podDevices device.PodSingleDevice
				usage      []*device.DeviceUsage
				policy     string
			}{
				node: &corev1.Node{},
				podDevices: device.PodSingleDevice{
					device.ContainerDevices{
						{
							Idx:  int(0),
							Type: KunlunGPUDevice,
						},
					},
				},
				usage:  []*device.DeviceUsage{},
				policy: "spread",
			},
			want: float32(0),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := KunlunDevices{}
			result := dev.ScoreNode(test.args.node, test.args.podDevices, test.args.usage, test.args.policy)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

// hami.io/use-kunlun-uuid and nouse-kunlun-uuid were defined but never consulted, so
// a pod asking for a specific XPU was scheduled onto any of them.
func TestKunlunDevices_Fit_UseUUID(t *testing.T) {
	dev := &KunlunDevices{}
	devices := make([]*device.DeviceUsage, 8)
	for i := range devices {
		devices[i] = &device.DeviceUsage{
			Index:     uint(i),
			ID:        fmt.Sprintf("xpu-%d", i),
			Count:     1,
			Totalmem:  KunlunMaxMemory,
			Totalcore: 100,
			Health:    true,
		}
	}
	req := device.ContainerDeviceRequest{Nums: 1, Type: KunlunGPUDevice}

	podWith := func(annos map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annos}}
	}

	// Test legacy annotation
	fit, res, _ := dev.Fit(devices, req, podWith(map[string]string{
		KunlunUseUUID: "xpu-5",
	}), &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true)
	assert.Equal(t, len(res[KunlunGPUDevice]), 1)
	assert.Equal(t, res[KunlunGPUDevice][0].UUID, "xpu-5")

	// Test new standard annotation
	fit, res, _ = dev.Fit(devices, req, podWith(map[string]string{
		UseUUIDAnno: "xpu-3",
	}), &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true)
	assert.Equal(t, len(res[KunlunGPUDevice]), 1)
	assert.Equal(t, res[KunlunGPUDevice][0].UUID, "xpu-3")

	// the literal key, so a rename of the constant cannot silently stop the
	// physical path from reading what vdevice.go documents.
	fit, res, _ = dev.Fit(devices, req, podWith(map[string]string{
		"hami.io/use-xpu-uuid": "xpu-6",
	}), &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true)
	assert.Equal(t, len(res[KunlunGPUDevice]), 1)
	assert.Equal(t, res[KunlunGPUDevice][0].UUID, "xpu-6")

	// asking for a card that is not on the node must not fall back to another
	fit, _, reason := dev.Fit(devices, req, podWith(map[string]string{
		UseUUIDAnno: "xpu-99",
	}), &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, strings.Contains(reason, common.CardUUIDMismatch))
}

func TestKunlunDevices_Fit_NoUseUUID(t *testing.T) {
	dev := &KunlunDevices{}
	devices := make([]*device.DeviceUsage, 8)
	for i := range devices {
		devices[i] = &device.DeviceUsage{
			Index:     uint(i),
			ID:        fmt.Sprintf("xpu-%d", i),
			Count:     1,
			Totalmem:  KunlunMaxMemory,
			Totalcore: 100,
			Health:    true,
		}
	}
	req := device.ContainerDeviceRequest{Nums: 1, Type: KunlunGPUDevice}

	// exclude every card and nothing should be allocatable (using legacy annotation)
	all := make([]string, 0, 8)
	for i := range devices {
		all = append(all, fmt.Sprintf("xpu-%d", i))
	}
	fit, _, reason := dev.Fit(devices, req, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			KunlunNoUseUUID: strings.Join(all, ","),
		}},
	}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, strings.Contains(reason, common.CardUUIDMismatch))

	// exclude every card and nothing should be allocatable (using new standard annotation)
	fit, _, reason = dev.Fit(devices, req, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			NoUseUUIDAnno: strings.Join(all, ","),
		}},
	}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, strings.Contains(reason, common.CardUUIDMismatch))
}

func TestKunlunVDevices_Fit_UUIDAnnotations(t *testing.T) {
	dev := &KunlunVDevices{}
	devices := make([]*device.DeviceUsage, 8)
	for i := range devices {
		devices[i] = &device.DeviceUsage{
			Index:     uint(i),
			ID:        fmt.Sprintf("xpu-%d", i),
			Count:     10,
			Totalmem:  KunlunMaxMemory,
			Totalcore: 100,
			Health:    true,
		}
	}
	req := device.ContainerDeviceRequest{Nums: 1, Type: XPUDevice, Memreq: KunlunMaxMemory}

	// Test standard hami annotation
	fit, res, _ := dev.Fit(devices, req, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{UseUUIDAnno: "xpu-3"}},
	}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true)
	assert.Equal(t, res[XPUDevice][0].UUID, "xpu-3")

	// Test legacy baidu annotation (backward compatibility)
	fit, res, _ = dev.Fit(devices, req, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{KunlunUseUUID: "xpu-2"}},
	}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true)
	assert.Equal(t, res[XPUDevice][0].UUID, "xpu-2")

	// Test standard hami nouse annotation
	fit, _, reason := dev.Fit(devices, req, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{NoUseUUIDAnno: "xpu-0,xpu-1,xpu-2,xpu-3,xpu-4,xpu-5,xpu-6,xpu-7"}},
	}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, strings.Contains(reason, common.CardUUIDMismatch))

	// Test legacy baidu nouse annotation
	fit, _, reason = dev.Fit(devices, req, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{KunlunNoUseUUID: "xpu-0,xpu-1,xpu-2,xpu-3,xpu-4,xpu-5,xpu-6,xpu-7"}},
	}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, strings.Contains(reason, common.CardUUIDMismatch))
}

func TestKunlunDevices_GetNodeDevices(t *testing.T) {
	prev := KunlunResourceCount
	t.Cleanup(func() { KunlunResourceCount = prev })

	dev := InitKunlunDevice(KunlunConfig{ResourceCountName: "kunlunxin.com/xpu"})

	t.Run("missing capacity returns error", func(t *testing.T) {
		node := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-empty"},
			Status:     corev1.NodeStatus{Capacity: corev1.ResourceList{}},
		}
		got, err := dev.GetNodeDevices(node)
		assert.ErrorContains(t, err, "device not found")
		assert.Equal(t, len(got), 0)
	})

	t.Run("zero capacity returns error", func(t *testing.T) {
		node := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-zero"},
			Status: corev1.NodeStatus{
				Capacity: corev1.ResourceList{
					corev1.ResourceName(KunlunResourceCount): *resource.NewQuantity(0, resource.DecimalSI),
				},
			},
		}
		got, err := dev.GetNodeDevices(node)
		assert.ErrorContains(t, err, "device not found")
		assert.Equal(t, len(got), 0)
	})

	t.Run("even card count splits evenly across NUMA 0 and 1", func(t *testing.T) {
		node := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-4"},
			Status: corev1.NodeStatus{
				Capacity: corev1.ResourceList{
					corev1.ResourceName(KunlunResourceCount): *resource.NewQuantity(4, resource.DecimalSI),
				},
			},
		}
		got, err := dev.GetNodeDevices(node)
		assert.NilError(t, err)
		assert.Equal(t, len(got), 4)

		wantNuma := []int{0, 0, 1, 1}
		for i, d := range got {
			assert.Equal(t, d.Index, uint(i))
			assert.Equal(t, d.ID, fmt.Sprintf("node-4-kunlun-%d", i))
			assert.Equal(t, d.Count, int64(100))
			assert.Equal(t, d.Devmem, int64(98304))
			assert.Equal(t, d.Devcore, int64(100))
			assert.Equal(t, d.Type, KunlunGPUDevice)
			assert.Equal(t, d.DeviceVendor, KunlunGPUCommonWord)
			assert.Equal(t, d.Health, true)
			assert.Equal(t, d.Numa, wantNuma[i])
		}
	})

	t.Run("odd card count assigns upper half to NUMA 1", func(t *testing.T) {
		node := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-3"},
			Status: corev1.NodeStatus{
				Capacity: corev1.ResourceList{
					corev1.ResourceName(KunlunResourceCount): *resource.NewQuantity(3, resource.DecimalSI),
				},
			},
		}
		got, err := dev.GetNodeDevices(node)
		assert.NilError(t, err)
		assert.Equal(t, len(got), 3)

		wantNuma := []int{0, 1, 1}
		for i, d := range got {
			assert.Equal(t, d.Numa, wantNuma[i])
		}
	})
}

func TestKunlunDevices_PatchAnnotations(t *testing.T) {
	prev := KunlunResourceCount
	t.Cleanup(func() { KunlunResourceCount = prev })

	dev := InitKunlunDevice(KunlunConfig{ResourceCountName: "kunlunxin.com/xpu"})

	t.Run("no kunlun entry leaves annotations unchanged", func(t *testing.T) {
		annos := map[string]string{"existing": "val"}
		got := dev.PatchAnnotations(&corev1.Pod{}, &annos, device.PodDevices{})
		assert.DeepEqual(t, got, map[string]string{"existing": "val"})
	})

	t.Run("empty kunlun slice leaves annotations unchanged", func(t *testing.T) {
		annos := map[string]string{"existing": "val"}
		pd := device.PodDevices{KunlunGPUDevice: device.PodSingleDevice{}}
		got := dev.PatchAnnotations(&corev1.Pod{}, &annos, pd)
		assert.DeepEqual(t, got, map[string]string{"existing": "val"})
	})

	t.Run("patches allocated devices and comma-separated selection indices", func(t *testing.T) {
		devlist := device.PodSingleDevice{
			{
				{Idx: 1, UUID: "node-kunlun-1", Type: KunlunGPUDevice, Usedmem: 98304, Usedcores: 100},
				{Idx: 3, UUID: "node-kunlun-3", Type: KunlunGPUDevice, Usedmem: 98304, Usedcores: 100},
			},
		}
		annos := map[string]string{}
		got := dev.PatchAnnotations(&corev1.Pod{}, &annos, device.PodDevices{KunlunGPUDevice: devlist})

		assert.Equal(t, got[device.SupportDevices[KunlunGPUDevice]], device.EncodePodSingleDevice(devlist))
		assert.Equal(t, got[KunlunDeviceSelection], "1,3")
	})

	t.Run("trailing empty container slice preserves prior selection annotation", func(t *testing.T) {
		devlist := device.PodSingleDevice{
			{
				{Idx: 2, UUID: "node-kunlun-2", Type: KunlunGPUDevice, Usedmem: 98304, Usedcores: 100},
			},
			{},
		}
		annos := map[string]string{}
		got := dev.PatchAnnotations(&corev1.Pod{}, &annos, device.PodDevices{KunlunGPUDevice: devlist})

		assert.Equal(t, got[device.SupportDevices[KunlunGPUDevice]], device.EncodePodSingleDevice(devlist))
		assert.Equal(t, got[KunlunDeviceSelection], "2")
	})
}

func TestKunlunDevices_MutateAdmission(t *testing.T) {
	prev := KunlunResourceCount
	t.Cleanup(func() { KunlunResourceCount = prev })

	dev := InitKunlunDevice(KunlunConfig{ResourceCountName: "kunlunxin.com/xpu"})

	tests := []struct {
		name string
		ctr  *corev1.Container
		want bool
	}{
		{
			name: "limit present returns true",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(KunlunResourceCount): resource.MustParse("1"),
					},
				},
			},
			want: true,
		},
		{
			name: "limit absent returns false",
			ctr: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceName(KunlunResourceCount): resource.MustParse("1"),
					},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := dev.MutateAdmission(tt.ctr, &corev1.Pod{})
			assert.NilError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}

// The topology selection only allocates 1, 2, 4 or 8 whole cards, so any other
// count is refused when the pod is admitted and when its request is read,
// instead of staying pending with a NumaNotFit reason.
func TestKunlunDevices_RejectsUnsupportedXPUCount(t *testing.T) {
	prev := KunlunResourceCount
	t.Cleanup(func() { KunlunResourceCount = prev })
	dev := InitKunlunDevice(KunlunConfig{ResourceCountName: "kunlunxin.com/xpu"})

	for count, supported := range map[int64]bool{
		1: true, 2: true, 3: false, 4: true, 5: false, 6: false, 7: false, 8: true, 9: false, 16: false,
	} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctr := &corev1.Container{
				Name: "train",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(KunlunResourceCount): *resource.NewQuantity(count, resource.DecimalSI),
					},
				},
			}

			found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
			assert.Assert(t, found)
			req, reqErr := dev.GenerateResourceRequests(ctr)
			if supported {
				assert.NilError(t, err)
				assert.NilError(t, reqErr)
				assert.Equal(t, req.Nums, count)
				return
			}
			assert.ErrorContains(t, err, "must be 1, 2, 4 or 8")
			var invalid *device.ErrInvalidDeviceRequest
			assert.Assert(t, errors.As(reqErr, &invalid), "got %v", reqErr)
			assert.Equal(t, req.Nums, int64(0))
		})
	}

	// A zero count still asks for no card.
	zero := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceName(KunlunResourceCount): resource.MustParse("0"),
	}}}
	_, err := dev.MutateAdmission(zero, &corev1.Pod{})
	assert.NilError(t, err)
	req, err := dev.GenerateResourceRequests(zero)
	assert.NilError(t, err)
	assert.Equal(t, req.Nums, int64(0))
}

func TestKunlunDevices_CheckType(t *testing.T) {
	dev := &KunlunDevices{}

	matched, numa := dev.CheckType(nil, device.DeviceUsage{}, device.ContainerDeviceRequest{Type: KunlunGPUDevice})
	assert.Equal(t, matched, true)
	assert.Equal(t, numa, false)

	matched, numa = dev.CheckType(nil, device.DeviceUsage{}, device.ContainerDeviceRequest{Type: "OtherDevice"})
	assert.Equal(t, matched, false)
	assert.Equal(t, numa, false)
}

func TestKunlunDevices_AddResourceUsage(t *testing.T) {
	dev := &KunlunDevices{}
	usage := &device.DeviceUsage{ID: "node-kunlun-0", Used: 2}

	err := dev.AddResourceUsage(&corev1.Pod{}, usage, &device.ContainerDevice{UUID: "node-kunlun-0"})
	assert.NilError(t, err)
	assert.Equal(t, usage.Used, int64(3))
}

func TestKunlunScoreIgnoresUnrelatedInventory(t *testing.T) {
	dev := &KunlunDevices{}
	node := &corev1.Node{}
	var previous []*device.DeviceUsage
	for i := range 8 {
		card := &device.DeviceUsage{Index: uint(i), Type: KunlunGPUDevice, DeviceVendor: KunlunGPUCommonWord, Health: true}
		if i < 2 {
			card.Used = 1
		}
		previous = append(previous, card)
	}
	allocated := device.PodSingleDevice{{{Idx: 2, Type: KunlunGPUDevice}, {Idx: 3, Type: KunlunGPUDevice}}}
	want := dev.ScoreNode(node, allocated, previous, "binpack")
	assert.Assert(t, want > 0)
	previous = append(previous, &device.DeviceUsage{Type: "NVIDIA-A100", DeviceVendor: "NVIDIA", Health: true})
	assert.Equal(t, dev.ScoreNode(node, allocated, previous, "binpack"), want)
}

// The score is the change in fragmentation once the pod is placed, so the cards
// already in use count on both sides.
func TestScoreNodeComparesUsageBeforeAndAfterPlacement(t *testing.T) {
	for _, tc := range []struct {
		name      string
		used      []uint
		allocated []int
		want      float32
	}{
		{"one card on an empty node", nil, []int{0}, 0},
		{"one card fills a wing", []uint{0, 1, 2}, []int{3}, 3000},
		{"one card pairs up with a used one", []uint{0}, []int{1}, 3000},
		{"one card breaks a free pair", []uint{0, 1, 4, 5}, []int{2}, 2000},
		{"one card breaks a free wing", []uint{0, 1, 2, 3}, []int{4}, 1000},
		{"two cards fill a wing", []uint{0, 1}, []int{2, 3}, 3000},
		{"two cards break a free wing", []uint{0, 1, 2}, []int{4, 5}, 2000},
		{"four cards fill the node", []uint{0, 1, 2, 3}, []int{4, 5, 6, 7}, 3000},
		{"two cards fill both wings", []uint{0, 1, 2, 4, 5, 6}, []int{3, 7}, 3000},
		{"two cards break both free wings", nil, []int{0, 4}, 0},
		{"eight cards on an empty node", nil, []int{0, 1, 2, 3, 4, 5, 6, 7}, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var previous []*device.DeviceUsage
			for i := range uint(8) {
				card := &device.DeviceUsage{Index: i, Type: KunlunGPUDevice}
				if slices.Contains(tc.used, i) {
					card.Used = 1
				}
				previous = append(previous, card)
			}
			var container device.ContainerDevices
			for _, idx := range tc.allocated {
				container = append(container, device.ContainerDevice{Idx: idx, Type: KunlunGPUDevice})
			}
			got := (&KunlunDevices{}).ScoreNode(&corev1.Node{}, device.PodSingleDevice{container}, previous, "binpack")
			assert.Equal(t, got, tc.want)
		})
	}
}
