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

package mthreads

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/api/resource"
)

func Test_MutateAdmission(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			ctr *corev1.Container
			p   *corev1.Pod
		}
		want    bool
		wantErr bool
	}{
		{
			name: "set to resources limit",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/vgpu":        *resource.NewQuantity(2, resource.DecimalSI),
							"mthreads.com/sgpu-memory": *resource.NewQuantity(2, resource.DecimalSI),
							"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want: true,
		},
		{
			name: "count over one without pod annotations",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/vgpu": *resource.NewQuantity(2, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{},
			},
			want: true,
		},
		{
			name: "count over one requested without limits",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"mthreads.com/vgpu": *resource.NewQuantity(2, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{},
					},
				},
			},
			want: true,
		},
		{
			name: "count one requested without limits",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"mthreads.com/vgpu": *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{},
					},
				},
			},
			want: true,
		},
		{
			name: "don't set to count limit",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/sgpu-memory": *resource.NewQuantity(2, resource.DecimalSI),
							"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want: false,
		},
		{
			name: "don't set to memory limit",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/vgpu":      *resource.NewQuantity(1, resource.DecimalSI),
							"mthreads.com/sgpu-core": *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want: true,
		},
		{
			name: "count less than one",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/vgpu":        *resource.NewQuantity(1, resource.DecimalSI),
							"mthreads.com/sgpu-memory": *resource.NewQuantity(2, resource.DecimalSI),
							"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want: true,
		},
		{
			name: "memory no exist legalMemoryslices",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/vgpu":        *resource.NewQuantity(1, resource.DecimalSI),
							"mthreads.com/sgpu-memory": *resource.NewQuantity(3, resource.DecimalSI),
							"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want:    true,
			wantErr: true,
		},
		{
			name: "count set to zero is rejected",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/vgpu":        *resource.NewQuantity(0, resource.DecimalSI),
							"mthreads.com/sgpu-memory": *resource.NewQuantity(2, resource.DecimalSI),
							"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want:    false,
			wantErr: true,
		},
		{
			name: "count set to negative is rejected",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"mthreads.com/vgpu":        *resource.NewQuantity(-1, resource.DecimalSI),
							"mthreads.com/sgpu-memory": *resource.NewQuantity(2, resource.DecimalSI),
							"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want:    false,
			wantErr: true,
		},
		{
			name: "request-only count set to zero is rejected",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"mthreads.com/vgpu":        *resource.NewQuantity(0, resource.DecimalSI),
							"mthreads.com/sgpu-memory": *resource.NewQuantity(2, resource.DecimalSI),
							"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							"mthreads.com/request-gpu-num": "test123",
						},
					},
				},
			},
			want:    false,
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := MthreadsConfig{
				ResourceCountName:  "mthreads.com/vgpu",
				ResourceMemoryName: "mthreads.com/sgpu-memory",
				ResourceCoreName:   "mthreads.com/sgpu-core",
			}
			InitMthreadsDevice(config)
			dev := MthreadsDevices{}
			result, err := dev.MutateAdmission(test.args.ctr, test.args.p)
			assert.Equal(t, result, test.want)
			assert.Equal(t, err != nil, test.wantErr)
		})
	}
}

func Test_GetNodeDevices(t *testing.T) {
	tests := []struct {
		name            string
		args            corev1.Node
		want            []*device.DeviceInfo
		wantErr         bool
		wantErrContains string
	}{
		{
			name: "get node device",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
				Status: corev1.NodeStatus{
					Capacity: corev1.ResourceList{
						"mthreads.com/sgpu-memory": *resource.NewQuantity(1, resource.DecimalSI),
						"mthreads.com/sgpu-core":   *resource.NewQuantity(1, resource.DecimalSI),
					},
				},
			},
			want: []*device.DeviceInfo{
				{
					Index:        uint(0),
					ID:           "test-mthreads-0",
					Count:        int64(100),
					Devmem:       int64(8192),
					Devcore:      int64(16),
					Type:         MthreadsGPUDevice,
					Numa:         0,
					Health:       true,
					DeviceVendor: MthreadsGPUCommonWord,
				},
			},
		},
		{
			name: "get node devices from sgpu.cores label",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test",
					Labels: map[string]string{"mthreads.com/sgpu.cores": "0-2-3"},
				},
				Status: corev1.NodeStatus{
					Capacity: corev1.ResourceList{
						"mthreads.com/sgpu-memory": *resource.NewQuantity(480, resource.DecimalSI),
						"mthreads.com/sgpu-core":   *resource.NewQuantity(48, resource.DecimalSI),
					},
				},
			},
			want: []*device.DeviceInfo{
				{Index: uint(0), ID: "test-mthreads-0", Count: 100, Devmem: 81920, Devcore: 16, Type: MthreadsGPUDevice, Numa: 0, Health: true, DeviceVendor: MthreadsGPUCommonWord},
				{Index: uint(2), ID: "test-mthreads-2", Count: 100, Devmem: 81920, Devcore: 16, Type: MthreadsGPUDevice, Numa: 0, Health: true, DeviceVendor: MthreadsGPUCommonWord},
				{Index: uint(3), ID: "test-mthreads-3", Count: 100, Devmem: 81920, Devcore: 16, Type: MthreadsGPUDevice, Numa: 0, Health: true, DeviceVendor: MthreadsGPUCommonWord},
			},
		},
		{
			name: "label capacity mismatch is an error",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test",
					Labels: map[string]string{"mthreads.com/sgpu.cores": "0-2-3"},
				},
				Status: corev1.NodeStatus{
					Capacity: corev1.ResourceList{
						"mthreads.com/sgpu-memory": *resource.NewQuantity(160, resource.DecimalSI),
						"mthreads.com/sgpu-core":   *resource.NewQuantity(16, resource.DecimalSI),
					},
				},
			},
			wantErr: true,
			// The compared value is the core capacity; the message must name
			// the core resource, not the memory resource.
			wantErrContains: "mthreads.com/sgpu-core=16 units is not 3 x 16 per card",
		},
		{
			name: "out-of-range card id is dropped",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "test",
					Labels: map[string]string{"mthreads.com/sgpu.cores": "0-4294967296"},
				},
				Status: corev1.NodeStatus{
					Capacity: corev1.ResourceList{
						"mthreads.com/sgpu-memory": *resource.NewQuantity(160, resource.DecimalSI),
						"mthreads.com/sgpu-core":   *resource.NewQuantity(16, resource.DecimalSI),
					},
				},
			},
			want: []*device.DeviceInfo{
				{Index: uint(0), ID: "test-mthreads-0", Count: 100, Devmem: 81920, Devcore: 16, Type: MthreadsGPUDevice, Numa: 0, Health: true, DeviceVendor: MthreadsGPUCommonWord},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := MthreadsDevices{}
			resetResourceNames()
			result, err := dev.GetNodeDevices(test.args)
			if test.wantErr {
				if err == nil {
					t.Fatalf("expected capacity mismatch error")
				}
				if test.wantErrContains != "" {
					assert.Assert(t, strings.Contains(err.Error(), test.wantErrContains),
						"error %q must contain %q", err.Error(), test.wantErrContains)
				}
				return
			}
			assert.NilError(t, err)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

func Test_CheckHealth(t *testing.T) {
	MthreadsResourceCores = "mthreads.com/sgpu-core"
	MthreadsResourceMemory = "mthreads.com/sgpu-memory"
	dev := &MthreadsDevices{}

	node := func(name string, allocatableCores, capacityCores, memory int64, label string) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{},
				Capacity:    corev1.ResourceList{},
			},
		}
		if label != "" {
			n.Labels[SGPUCoresLabel] = label
		}
		if allocatableCores > 0 {
			n.Status.Allocatable[corev1.ResourceName(MthreadsResourceCores)] = *resource.NewQuantity(allocatableCores, resource.DecimalSI)
		}
		if capacityCores > 0 {
			n.Status.Capacity[corev1.ResourceName(MthreadsResourceCores)] = *resource.NewQuantity(capacityCores, resource.DecimalSI)
		}
		if memory > 0 {
			n.Status.Capacity[corev1.ResourceName(MthreadsResourceMemory)] = *resource.NewQuantity(memory, resource.DecimalSI)
		}
		return n
	}

	healthy, needUpdate := dev.CheckHealth(MthreadsGPUCommonWord, node("mthreads-health-absent", 0, 32, 160, "0-1"))
	assert.Equal(t, healthy, false)
	assert.Equal(t, needUpdate, false)

	present := node("mthreads-health-present", 32, 32, 160, "0-1")
	healthy, needUpdate = dev.CheckHealth(MthreadsGPUCommonWord, present)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, true)
	healthy, needUpdate = dev.CheckHealth(MthreadsGPUCommonWord, present)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, false)

	relabelled := node("mthreads-health-present", 32, 32, 160, "0-2")
	healthy, needUpdate = dev.CheckHealth(MthreadsGPUCommonWord, relabelled)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, true)
}

func Test_parseSGPUCoresLabelBounds(t *testing.T) {
	// 2^32 exceeds the uint32 card-id range and must be dropped, not narrowed.
	assert.DeepEqual(t, parseSGPUCoresLabel("0-4294967296-3"), []uint{0, 3})
	assert.DeepEqual(t, parseSGPUCoresLabel("0-4294967295"), []uint{0, 4294967295})
	assert.DeepEqual(t, parseSGPUCoresLabel("1,2-4"), []uint{1, 2, 4})
}

func Test_PatchAnnotations(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			annoinput *map[string]string
			pd        device.PodDevices
		}
		want map[string]string
	}{
		{
			name: "exist device",
			args: struct {
				annoinput *map[string]string
				pd        device.PodDevices
			}{
				annoinput: &map[string]string{},
				pd: device.PodDevices{
					MthreadsGPUDevice: device.PodSingleDevice{
						device.ContainerDevices{
							{
								Idx:       0,
								UUID:      "test1",
								Type:      MthreadsGPUDevice,
								Usedmem:   int64(1000),
								Usedcores: int64(1),
							},
						},
					},
				},
			},
			want: map[string]string{
				device.SupportDevices[MthreadsGPUDevice]: "test1,Mthreads,1000,1:;",
				"mthreads.com/gpu-index":                 "0",
				"mthreads.com/predicate-node":            "",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := MthreadsDevices{}
			result := dev.PatchAnnotations(&corev1.Pod{}, test.args.annoinput, test.args.pd)
			assert.Equal(t, result[dev.CommonWord()], test.want[dev.CommonWord()])
			assert.Equal(t, result["mthreads.com/gpu-index"], test.want["mthreads.com/gpu-index"])
			assert.Equal(t, result["mthreads.com/predicate-node"], test.want["mthreads.com/predicate-node"])
		})
	}
}

func Test_checkType(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			annos map[string]string
			d     device.DeviceUsage
			n     device.ContainerDeviceRequest
		}
		want1 bool
		want2 bool
		want3 bool
	}{
		{
			name: "the same type",
			args: struct {
				annos map[string]string
				d     device.DeviceUsage
				n     device.ContainerDeviceRequest
			}{
				annos: map[string]string{},
				d:     device.DeviceUsage{},
				n: device.ContainerDeviceRequest{
					Type: MthreadsGPUDevice,
				},
			},
			want1: true,
			want2: true,
			want3: false,
		},
		{
			name: "the different type",
			args: struct {
				annos map[string]string
				d     device.DeviceUsage
				n     device.ContainerDeviceRequest
			}{
				annos: map[string]string{},
				d:     device.DeviceUsage{},
				n: device.ContainerDeviceRequest{
					Type: "test111",
				},
			},
			want1: false,
			want2: false,
			want3: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := MthreadsDevices{}
			result1, result2, result3 := dev.checkType(test.args.annos, test.args.d, test.args.n)
			assert.Equal(t, result1, test.want1)
			assert.Equal(t, result2, test.want2)
			assert.Equal(t, result3, test.want3)
		})
	}
}

func Test_GenerateResourceRequests(t *testing.T) {
	tests := []struct {
		name string
		args *corev1.Container
		want device.ContainerDeviceRequest
	}{
		{
			name: "all resources set to limit and request",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("1"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("1"),
					},
					Requests: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("1"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             MthreadsGPUDevice,
				Memreq:           int64(512000),
				MemPercentagereq: int64(0),
				Coresreq:         int64(1),
			},
		},
		{
			name: "cores 16 accepted",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("1"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("16"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             MthreadsGPUDevice,
				Memreq:           int64(512000),
				MemPercentagereq: int64(0),
				Coresreq:         int64(16),
			},
		},
		{
			name: "cores 17 rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("1"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("17"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "cores 100 rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("1"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("100"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "cores 0 accepted",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("1"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("0"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             MthreadsGPUDevice,
				Memreq:           int64(512000),
				MemPercentagereq: int64(0),
				Coresreq:         int64(0),
			},
		},
		{
			name: "cores 101 rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":      resource.MustParse("1"),
						"mthreads.com/sgpu-core": resource.MustParse("101"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "cores 150 rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":      resource.MustParse("1"),
						"mthreads.com/sgpu-core": resource.MustParse("150"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "cores 200 rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":      resource.MustParse("1"),
						"mthreads.com/sgpu-core": resource.MustParse("200"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "negative cores -1 rejected",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":      resource.MustParse("1"),
						"mthreads.com/sgpu-core": resource.MustParse("-1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "all resources don't set to limit,count don't set to request",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{},
					Requests: corev1.ResourceList{
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "all resources don't set to limit,cores and memory don't set to request",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{},
					Requests: corev1.ResourceList{
						"mthreads.com/vgpu": resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             MthreadsGPUDevice,
				Memreq:           int64(0),
				MemPercentagereq: int64(100),
				Coresreq:         int64(0),
			},
		},
		{
			name: "count set to zero with memory and cores",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("0"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "count set to negative with memory and cores",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("-1"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "count overflowing int64 with memory and cores",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"mthreads.com/vgpu":        resource.MustParse("4294967296"),
						"mthreads.com/sgpu-memory": resource.MustParse("1000"),
						"mthreads.com/sgpu-core":   resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := MthreadsConfig{
				ResourceCountName:  "mthreads.com/vgpu",
				ResourceMemoryName: "mthreads.com/sgpu-memory",
				ResourceCoreName:   "mthreads.com/sgpu-core",
			}
			InitMthreadsDevice(config)
			dev := MthreadsDevices{}
			result, _ := dev.GenerateResourceRequests(test.args)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

func Test_CustomFilterRule(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			allocated  *device.PodDevices
			request    device.ContainerDeviceRequest
			toAllocate device.ContainerDevices
			device     *device.DeviceUsage
		}
		want bool
	}{
		{
			name: "allocate device",
			args: struct {
				allocated  *device.PodDevices
				request    device.ContainerDeviceRequest
				toAllocate device.ContainerDevices
				device     *device.DeviceUsage
			}{
				allocated: &device.PodDevices{
					MthreadsGPUDevice: device.PodSingleDevice{
						device.ContainerDevices{
							{
								UUID: "test123",
							},
						},
					},
				},
				request:    device.ContainerDeviceRequest{},
				toAllocate: device.ContainerDevices{},
				device: &device.DeviceUsage{
					ID:   "test123",
					Type: MthreadsGPUDevice,
				},
			},
			want: true,
		},
		{
			name: "don't allocate device",
			args: struct {
				allocated  *device.PodDevices
				request    device.ContainerDeviceRequest
				toAllocate device.ContainerDevices
				device     *device.DeviceUsage
			}{
				allocated: &device.PodDevices{
					MthreadsGPUDevice: device.PodSingleDevice{
						device.ContainerDevices{
							{
								UUID: "test456",
							},
						},
					},
				},
				request:    device.ContainerDeviceRequest{},
				toAllocate: device.ContainerDevices{},
				device: &device.DeviceUsage{
					ID:   "test123",
					Type: MthreadsGPUDevice,
				},
			},
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := MthreadsDevices{}
			result := dev.customFilterRule(test.args.allocated, test.args.request, test.args.toAllocate, test.args.device)
			assert.Equal(t, result, test.want)
		})
	}
}

func TestDevices_Fit(t *testing.T) {
	config := MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	dev := InitMthreadsDevice(config)

	tests := []struct {
		name       string
		devices    []*device.DeviceUsage
		request    device.ContainerDeviceRequest
		annos      map[string]string
		wantFit    bool
		wantLen    int
		wantDevIDs []string
		wantReason string
	}{
		{
			name: "fit success",
			devices: []*device.DeviceUsage{
				{
					ID:        "dev-0",
					Index:     0,
					Used:      0,
					Count:     100,
					Usedmem:   0,
					Totalmem:  128,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MthreadsGPUDevice,
					Health:    true,
				},
				{
					ID:        "dev-1",
					Index:     0,
					Used:      0,
					Count:     100,
					Usedmem:   0,
					Totalmem:  128,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MthreadsGPUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    1,
			wantDevIDs: []string{"dev-1"},
			wantReason: "",
		},
		{
			name: "fit fail: memory not enough",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  128,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardInsufficientMemory",
		},
		{
			name: "fit fail: core not enough",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1024,
				Totalcore: 100,
				Usedcores: 100,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardInsufficientCore",
		},
		{
			name: "fit fail: type mismatch",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  128,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Health:    true,
				Type:      MthreadsGPUDevice,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             "OtherType",
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardTypeMismatch",
		},
		{
			name: "fit fail: user assign use uuid mismatch",
			devices: []*device.DeviceUsage{{
				ID:        "dev-1",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{MthreadsUseUUID: "dev-0"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUuidMismatch",
		},
		{
			name: "fit fail: user assign no use uuid match",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{MthreadsNoUseUUID: "dev-0"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUuidMismatch",
		},
		{
			name: "fit fail: card overused",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      100,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardTimeSlicingExhausted",
		},
		{
			name: "fit fail: core limit out of range",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         120,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "core limit out of range",
		},
		{
			name: "fit fail:  card exclusively",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         100,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "fit fail: exclusive core request on 16-core card",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      1,
				Count:     100,
				Usedmem:   4096,
				Totalmem:  49152,
				Totalcore: coresPerMthreadsGPU,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           4096,
				MemPercentagereq: 0,
				Coresreq:         coresPerMthreadsGPU,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "fit fail:  CardComputeUnitsExhausted",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 100,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         0,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardComputeUnitsExhausted",
		},
		{
			name: "fit fail:  AllocatedCardsInsufficientRequest",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 10,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         20,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    1,
			wantDevIDs: []string{},
			wantReason: "1/1 AllocatedCardsInsufficientRequest",
		},
		{
			name: "fit success:  memory percentage",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 10,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 10,
				Coresreq:         20,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    1,
			wantDevIDs: []string{"dev-0"},
			wantReason: "",
		},
		{
			name: "mutex policy rejects used device",
			devices: []*device.DeviceUsage{
				{
					ID:        "dev-0",
					Index:     0,
					Used:      1,
					Count:     2,
					Usedmem:   0,
					Totalmem:  128,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MthreadsGPUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{"hami.io/gpu-scheduler-policy": "mutex"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "fit fail: partial allocation AllocatedCardsInsufficientRequest for multiple cards",
			devices: []*device.DeviceUsage{
				{
					ID:        "dev-0",
					Index:     0,
					Used:      0,
					Count:     100,
					Usedmem:   0,
					Totalmem:  1280,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MthreadsGPUDevice,
					Health:    true,
				},
				{
					ID:        "dev-1",
					Index:     1,
					Used:      0,
					Count:     100,
					Usedmem:   0,
					Totalmem:  1280,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MthreadsGPUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             3,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         20,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    2,
			wantDevIDs: []string{},
			wantReason: "2/2 AllocatedCardsInsufficientRequest",
		},
		{
			name: "fit fail: CardNotHealth",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MthreadsGPUDevice,
				Health:    false,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MthreadsGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardNotHealth",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			allocated := &device.PodDevices{}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: test.annos,
				},
			}
			fit, result, reason := dev.Fit(test.devices, test.request, pod, &device.NodeInfo{}, allocated)
			if fit != test.wantFit {
				t.Errorf("Fit: got %v, want %v", fit, test.wantFit)
			}
			if len(result[MthreadsGPUDevice]) != test.wantLen {
				t.Errorf("expected len: %d, got len %d", test.wantLen, len(result[MthreadsGPUDevice]))
			}
			if test.wantFit {
				for idx, id := range test.wantDevIDs {
					if id != result[MthreadsGPUDevice][idx].UUID {
						t.Errorf("expected device id: %s, got device id %s", id, result[MthreadsGPUDevice][idx].UUID)
					}
				}
			}

			if reason != test.wantReason {
				t.Errorf("expected reason: %s, got reason: %s", test.wantReason, reason)
			}
		})
	}
}

func TestDevices_AddResourceUsage(t *testing.T) {
	tests := []struct {
		name        string
		deviceUsage *device.DeviceUsage
		ctr         *device.ContainerDevice
		wantErr     bool
		wantUsage   *device.DeviceUsage
	}{
		{
			name: "test add resource usage",
			deviceUsage: &device.DeviceUsage{
				ID:        "dev-0",
				Used:      0,
				Usedcores: 15,
				Usedmem:   2000,
			},
			ctr: &device.ContainerDevice{
				UUID:      "dev-0",
				Usedcores: 50,
				Usedmem:   1024,
			},
			wantUsage: &device.DeviceUsage{
				ID:        "dev-0",
				Used:      1,
				Usedcores: 65,
				Usedmem:   3024,
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := &MthreadsDevices{}
			if err := dev.AddResourceUsage(&corev1.Pod{}, tt.deviceUsage, tt.ctr); (err != nil) != tt.wantErr {
				t.Errorf("AddResourceUsage() error=%v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if tt.deviceUsage.Usedcores != tt.wantUsage.Usedcores {
					t.Errorf("expected used cores: %d, got used cores %d", tt.wantUsage.Usedcores, tt.deviceUsage.Usedcores)
				}
				if tt.deviceUsage.Usedmem != tt.wantUsage.Usedmem {
					t.Errorf("expected used mem: %d, got used mem %d", tt.wantUsage.Usedmem, tt.deviceUsage.Usedmem)
				}
				if tt.deviceUsage.Used != tt.wantUsage.Used {
					t.Errorf("expected used: %d, got used %d", tt.wantUsage.Used, tt.deviceUsage.Used)
				}
			}
		})
	}
}

func TestFit_CoresValidation(t *testing.T) {
	dev := &MthreadsDevices{}
	devices := []*device.DeviceUsage{
		{
			ID:        "dev-0",
			Index:     0,
			Count:     10,
			Totalmem:  8000,
			Totalcore: 100,
			Used:      0,
			Usedmem:   0,
			Usedcores: 0,
			Health:    true,
			Type:      MthreadsGPUDevice,
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
	}

	tests := []struct {
		name     string
		coresreq int64
		wantOk   bool
	}{
		{
			name:     "cores 0 is accepted",
			coresreq: 0,
			wantOk:   true,
		},
		{
			name:     "cores 50 is accepted",
			coresreq: 50,
			wantOk:   true,
		},
		{
			name:     "cores 100 is accepted",
			coresreq: 100,
			wantOk:   true,
		},
		{
			name:     "cores 101 is rejected",
			coresreq: 101,
			wantOk:   false,
		},
		{
			name:     "cores 150 is rejected and not converted to 100",
			coresreq: 150,
			wantOk:   false,
		},
		{
			name:     "cores 200 is rejected",
			coresreq: 200,
			wantOk:   false,
		},
		{
			name:     "negative cores -1 is rejected",
			coresreq: -1,
			wantOk:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := device.ContainerDeviceRequest{
				Nums:     1,
				Type:     MthreadsGPUDevice,
				Memreq:   1000,
				Coresreq: tt.coresreq,
			}
			ok, _, _ := dev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, ok, tt.wantOk)
		})
	}

	t.Run("empty devices with invalid coresreq returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{
			Nums:     1,
			Type:     MthreadsGPUDevice,
			Memreq:   1000,
			Coresreq: 150,
		}
		ok, _, reason := dev.Fit([]*device.DeviceUsage{}, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, ok, false)
		assert.Equal(t, reason, "core limit out of range")
	})

	t.Run("mismatched device type with invalid coresreq returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{
			Nums:     1,
			Type:     MthreadsGPUDevice,
			Memreq:   1000,
			Coresreq: -1,
		}
		mismatchDevs := []*device.DeviceUsage{
			{ID: "other-0", Type: "OtherType", Health: true},
		}
		ok, _, reason := dev.Fit(mismatchDevs, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, ok, false)
		assert.Equal(t, reason, "core limit out of range")
	})
}

// The first container picks a card for the whole pod, the later ones join it.
func TestFit_WholePodOnOneCard(t *testing.T) {
	dev := InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})
	ctr := func(cards, mem, cores string) corev1.Container {
		return corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"mthreads.com/vgpu":        resource.MustParse(cards),
			"mthreads.com/sgpu-memory": resource.MustParse(mem),
			"mthreads.com/sgpu-core":   resource.MustParse(cores),
		}}}
	}
	always := corev1.ContainerRestartPolicyAlways
	sidecar := ctr("1", "8", "8")
	sidecar.RestartPolicy = &always
	noGPU := corev1.Container{Name: "no-gpu"}

	tests := []struct {
		name       string
		init, ctrs []corev1.Container
		used       device.DeviceUsage // of card 1, card 0 is idle
		mutex      bool
		held       bool // an earlier container holds card 1
		want       string
	}{
		{name: "both containers fit card 1", ctrs: []corev1.Container{ctr("1", "8", "4"), noGPU, ctr("1", "8", "4")}, used: device.DeviceUsage{Used: 1, Usedcores: 8, Usedmem: 4096}, want: "card-1"},
		{name: "cores of the pod do not fit card 1", ctrs: []corev1.Container{ctr("1", "8", "8"), ctr("1", "8", "8")}, used: device.DeviceUsage{Used: 1, Usedcores: 8, Usedmem: 4096}, want: "card-0"},
		{name: "memory of the pod does not fit card 1", ctrs: []corev1.Container{ctr("1", "8", "4"), ctr("1", "8", "4")}, used: device.DeviceUsage{Used: 1, Usedcores: 4, Usedmem: 10240}, want: "card-0"},
		{name: "init container gives its cores back", init: []corev1.Container{ctr("1", "8", "8")}, ctrs: []corev1.Container{ctr("1", "8", "8")}, used: device.DeviceUsage{Used: 1, Usedcores: 8, Usedmem: 4096}, want: "card-1"},
		{name: "sidecar keeps its cores", init: []corev1.Container{sidecar}, ctrs: []corev1.Container{ctr("1", "8", "8")}, used: device.DeviceUsage{Used: 1, Usedcores: 8, Usedmem: 4096}, want: "card-0"},
		{name: "slots of the pod do not fit card 1", ctrs: []corev1.Container{ctr("1", "8", "4"), ctr("1", "8", "4")}, used: device.DeviceUsage{Used: 9}, want: "card-0"},
		{name: "slots of the pod just fit card 1", ctrs: []corev1.Container{ctr("1", "8", "4"), ctr("1", "8", "4")}, used: device.DeviceUsage{Used: 8}, want: "card-1"},
		{name: "init container gives its slot back", init: []corev1.Container{ctr("1", "8", "4")}, ctrs: []corev1.Container{ctr("1", "8", "4")}, used: device.DeviceUsage{Used: 9}, want: "card-1"},
		{name: "a later container needs card 1 alone", ctrs: []corev1.Container{ctr("1", "8", "0"), ctr("1", "8", "16")}, used: device.DeviceUsage{Used: 1}, want: "card-0"},
		{name: "a two card container is not summed up", ctrs: []corev1.Container{ctr("1", "8", "8"), ctr("2", "16", "16")}, used: device.DeviceUsage{Used: 1, Usedcores: 8, Usedmem: 4096}, want: "card-1"},
		{name: "mutex joins the card of the pod", ctrs: []corev1.Container{ctr("1", "8", "8"), ctr("1", "8", "8")}, used: device.DeviceUsage{Used: 1, Usedcores: 8, Usedmem: 4096}, mutex: true, held: true, want: "card-1"},
		{name: "mutex avoids the card of another pod", ctrs: []corev1.Container{ctr("1", "8", "8")}, used: device.DeviceUsage{Used: 1, Usedcores: 8, Usedmem: 4096}, mutex: true, want: "card-0"},
		{name: "no cores joins the pod's full card", ctrs: []corev1.Container{ctr("1", "8", "0")}, used: device.DeviceUsage{Used: 1, Usedcores: 16, Usedmem: 4096}, held: true, want: "card-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: tt.init, Containers: tt.ctrs}}
			if tt.mutex {
				pod.Annotations = map[string]string{util.GPUSchedulerPolicyAnnotationKey: "mutex"}
			}
			idle, used := device.DeviceUsage{}, tt.used
			cards := []*device.DeviceUsage{&idle, &used}
			for i, card := range cards {
				card.ID, card.Index, card.Count, card.Health = fmt.Sprintf("card-%d", i), uint(i), 10, true
				card.Totalmem, card.Totalcore, card.Type = 16384, 16, MthreadsGPUDevice
			}
			allocated := &device.PodDevices{}
			if tt.held {
				(*allocated)[MthreadsGPUDevice] = device.PodSingleDevice{{{UUID: "card-1", Type: MthreadsGPUDevice}}}
			}
			first := slices.Concat(tt.init, tt.ctrs)[0]
			req, err := dev.GenerateResourceRequests(&first)
			assert.NilError(t, err)
			ok, got, reason := dev.Fit(cards, req, pod, &device.NodeInfo{}, allocated)
			assert.Assert(t, ok, reason)
			assert.Equal(t, got[MthreadsGPUDevice][0].UUID, tt.want)
		})
	}
}

// TestGenerateResourceRequests_MultiCardCoresDivision covers the case from
// issue #2987: MutateAdmission rewrites the core limit to count*16 when more
// than one device is requested, and GenerateResourceRequests has to divide it
// back to the per card value instead of silently dropping or misreporting it.
func TestGenerateResourceRequests_MultiCardCoresDivision(t *testing.T) {
	config := MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	InitMthreadsDevice(config)
	dev := MthreadsDevices{}

	ctr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"mthreads.com/vgpu": resource.MustParse("7"),
			},
		},
	}
	// What MutateAdmission writes for a 7 card request without explicit
	// per card cores.
	mutated, err := dev.MutateAdmission(ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Assert(t, mutated)
	mutatedCore := ctr.Resources.Limits["mthreads.com/sgpu-core"]
	assert.Equal(t, mutatedCore.Value(), int64(112))

	result, err := dev.GenerateResourceRequests(ctr)
	assert.NilError(t, err)
	assert.Equal(t, result.Nums, int64(7))
	assert.Equal(t, result.Coresreq, int64(16))
}

// TestGenerateResourceRequests_UnevenCoresFailsClosed makes sure a core total
// that does not divide evenly across the requested cards is rejected instead
// of producing a device-less pod.
func TestGenerateResourceRequests_UnevenCoresFailsClosed(t *testing.T) {
	config := MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	InitMthreadsDevice(config)
	dev := MthreadsDevices{}

	ctr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"mthreads.com/vgpu":      resource.MustParse("3"),
				"mthreads.com/sgpu-core": resource.MustParse("130"),
			},
		},
	}
	result, err := dev.GenerateResourceRequests(ctr)
	assert.DeepEqual(t, device.ContainerDeviceRequest{}, result)
	assert.ErrorContains(t, err, "does not divide evenly")
}

// TestGenerateResourceRequests_MultiCardCoresPerCard makes sure that with
// multiple devices every core total, including ones at or below 100 that
// MutateAdmission can produce (count*16), is divided back to the per card
// value and checked against the per card limit.
func TestGenerateResourceRequests_MultiCardCoresPerCard(t *testing.T) {
	config := MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	InitMthreadsDevice(config)
	dev := MthreadsDevices{}

	for cards := int64(2); cards <= 6; cards++ {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"mthreads.com/vgpu":      resource.MustParse(fmt.Sprint(cards)),
					"mthreads.com/sgpu-core": resource.MustParse(fmt.Sprint(cards * 16)),
				},
			},
		}
		result, err := dev.GenerateResourceRequests(ctr)
		assert.NilError(t, err)
		assert.Equal(t, result.Nums, cards)
		assert.Equal(t, result.Coresreq, int64(16))
	}
}

// TestGenerateResourceRequests_MultiCardCoresAreAlwaysATotal pins why the
// division above is unconditional for n > 1 rather than gated on a value above
// 100 the way the iluvatar backend gates it.
//
// A user-supplied per card value cannot survive to GenerateResourceRequests
// when more than one card is requested: MutateAdmission overwrites the core
// limit with count*16 first. So a spec asking for 2 cards at 60 cores each is
// rewritten to a total of 32 and read back as 16 per card, and the "60 becomes
// 30" reading never arises. Gating the division on a value above 100 would
// instead leave the count*16 totals for 2 to 6 cards (32 to 96) undivided.
func TestGenerateResourceRequests_MultiCardCoresAreAlwaysATotal(t *testing.T) {
	config := MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	InitMthreadsDevice(config)
	dev := MthreadsDevices{}

	ctr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"mthreads.com/vgpu":      resource.MustParse("2"),
				"mthreads.com/sgpu-core": resource.MustParse("60"),
			},
		},
	}

	mutated, err := dev.MutateAdmission(ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Assert(t, mutated)

	// The per card 60 is gone by the time the request is generated.
	rewritten := ctr.Resources.Limits["mthreads.com/sgpu-core"]
	assert.Equal(t, rewritten.Value(), int64(32))

	result, err := dev.GenerateResourceRequests(ctr)
	assert.NilError(t, err)
	assert.Equal(t, result.Nums, int64(2))
	assert.Equal(t, result.Coresreq, int64(16))
}

// TestGenerateResourceRequests_CoresAboveACard makes sure a single card request
// for more cores than a card has is rejected. Fit compares the request against
// the card's 16 cores, so such a pod would otherwise stay Pending on every node.
func TestGenerateResourceRequests_CoresAboveACard(t *testing.T) {
	config := MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	InitMthreadsDevice(config)
	dev := MthreadsDevices{}

	for cores, wantErr := range map[int64]bool{8: false, 16: false, 17: true, 50: true, 100: true} {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"mthreads.com/vgpu":        resource.MustParse("1"),
					"mthreads.com/sgpu-memory": resource.MustParse("8"),
					"mthreads.com/sgpu-core":   resource.MustParse(fmt.Sprint(cores)),
				},
			},
		}
		mutated, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Assert(t, mutated)
		result, err := dev.GenerateResourceRequests(ctr)
		if wantErr {
			assert.ErrorContains(t, err, "exceeds the per card limit of 16", "cores %d", cores)
			continue
		}
		assert.NilError(t, err, "cores %d", cores)
		assert.Equal(t, result.Coresreq, cores)
	}
}

func TestBuildLegalMemorySlices(t *testing.T) {
	tests := []struct {
		name          string
		memoryPerCard int64
		want          []int64
	}{
		{
			// MTT S4000 (48GiB): matches the historical hardcoded list.
			name:          "s4000-96-units",
			memoryPerCard: 96,
			want:          []int64{2, 4, 8, 16, 32, 64, 96},
		},
		{
			// MTT S5000 (80GiB): powers of two plus the exact card capacity.
			name:          "s5000-160-units",
			memoryPerCard: 160,
			want:          []int64{2, 4, 8, 16, 32, 64, 128, 160},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildLegalMemorySlices(tt.memoryPerCard)
			assert.DeepEqual(t, tt.want, got)
		})
	}
}

func Test_InitMthreadsDeviceMemoryPerCard(t *testing.T) {
	// Unset config keeps the S4000 default (96 units).
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})
	assert.DeepEqual(t, []int64{2, 4, 8, 16, 32, 64, 96}, legalMemoryslices)

	// MTT S5000 (80GiB) configuration widens the accepted-request set.
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
		MemoryPerCard:      []int64{160},
	})
	assert.DeepEqual(t, []int64{2, 4, 8, 16, 32, 64, 128, 160}, legalMemoryslices)

	// A mixed S4000/S5000 fleet accepts the union of both models' requests.
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
		MemoryPerCard:      []int64{96, 160},
	})
	assert.DeepEqual(t, []int64{2, 4, 8, 16, 32, 64, 96, 128, 160}, legalMemoryslices)
}

func Test_MutateAdmissionDerivedMemory(t *testing.T) {
	dev := &MthreadsDevices{}
	newCtr := func(limits map[string]string) *corev1.Container {
		rl := corev1.ResourceList{}
		for k, v := range limits {
			rl[corev1.ResourceName(k)] = resource.MustParse(v)
		}
		return &corev1.Container{Resources: corev1.ResourceRequirements{Limits: rl}}
	}
	config := func(cards ...int64) MthreadsConfig {
		return MthreadsConfig{
			ResourceCountName:  "mthreads.com/vgpu",
			ResourceMemoryName: "mthreads.com/sgpu-memory",
			ResourceCoreName:   "mthreads.com/sgpu-core",
			MemoryPerCard:      cards,
		}
	}
	mem := corev1.ResourceName(MthreadsResourceMemory)
	cores := corev1.ResourceName(MthreadsResourceCores)

	// S4000-only config: an S5000-sized 160-unit explicit request is rejected.
	InitMthreadsDevice(config())
	if _, err := dev.MutateAdmission(newCtr(map[string]string{
		"mthreads.com/vgpu":        "1",
		"mthreads.com/sgpu-memory": "160",
	}), &corev1.Pod{}); err == nil {
		t.Fatalf("expected a 160-unit request to be rejected with only the S4000 default configured")
	}

	// Mixed S4000/S5000 config: the same request is accepted.
	InitMthreadsDevice(config(96, 160))
	ctr := newCtr(map[string]string{
		"mthreads.com/vgpu":        "1",
		"mthreads.com/sgpu-memory": "160",
	})
	if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err != nil {
		t.Fatalf("expected a 160-unit request to be accepted on a mixed fleet, got %v", err)
	}

	// A slice request without sgpu-memory gets cores only: never a fixed
	// memory, so the scheduler sizes it from the selected node's real card.
	ctr = newCtr(map[string]string{"mthreads.com/vgpu": "1"})
	if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := ctr.Resources.Limits[mem]; ok {
		t.Fatalf("admission must not inject a fixed sgpu-memory; the scheduler derives it per node")
	}
	if _, ok := ctr.Resources.Limits[cores]; !ok {
		t.Fatalf("admission must inject the sGPU cores for a slice request")
	}

	// A multi-card request is pinned to full cores per card but, again, gets
	// no fixed memory so mixed-model nodes are sized correctly.
	ctr = newCtr(map[string]string{"mthreads.com/vgpu": "2"})
	if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := ctr.Resources.Limits[mem]; ok {
		t.Fatalf("admission must not inject a fixed sgpu-memory for multi-card requests")
	}
	coreQty := ctr.Resources.Limits[cores]
	assert.Equal(t, "32", coreQty.String())
}

func Test_MutateAdmissionMixedDelivery(t *testing.T) {
	dev := &MthreadsDevices{}
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})

	newContainer := func(limits map[string]string) *corev1.Container {
		rl := corev1.ResourceList{}
		for k, v := range limits {
			q := resource.MustParse(v)
			rl[corev1.ResourceName(k)] = q
		}
		return &corev1.Container{Resources: corev1.ResourceRequirements{Limits: rl}}
	}

	// A zero whole-card limit requests no whole card and can accompany a slice.
	zeroWhole := newContainer(map[string]string{
		"mthreads.com/gpu":         "0",
		"mthreads.com/vgpu":        "1",
		"mthreads.com/sgpu-memory": "32",
	})
	zeroWhole.Resources.Requests = zeroWhole.Resources.Limits.DeepCopy()
	found, err := dev.MutateAdmission(zeroWhole, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, true, found)
	_, limitPresent := zeroWhole.Resources.Limits[corev1.ResourceName(MthreadsWholeGPUResource)]
	_, requestPresent := zeroWhole.Resources.Requests[corev1.ResourceName(MthreadsWholeGPUResource)]
	assert.Equal(t, false, limitPresent)
	assert.Equal(t, false, requestPresent)

	// Whole card + slice request must be rejected.
	ctr := newContainer(map[string]string{
		"mthreads.com/gpu":         "1",
		"mthreads.com/vgpu":        "1",
		"mthreads.com/sgpu-memory": "32",
	})
	_, err = dev.MutateAdmission(ctr, &corev1.Pod{})
	if err == nil {
		t.Fatalf("expected mixed whole-card/slice request to be rejected")
	}

	// Whole card + cores only must also be rejected.
	ctr = newContainer(map[string]string{
		"mthreads.com/gpu":       "1",
		"mthreads.com/sgpu-core": "8",
	})
	if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err == nil {
		t.Fatalf("expected mixed whole-card/core request to be rejected")
	}

	// A zero slice-core quantity does not make a whole-card request mixed.
	ctr = newContainer(map[string]string{
		"mthreads.com/gpu":         "1",
		"mthreads.com/vgpu":        "0",
		"mthreads.com/sgpu-memory": "0",
		"mthreads.com/sgpu-core":   "0",
	})
	ctr.Resources.Requests = ctr.Resources.Limits.DeepCopy()
	found, err = dev.MutateAdmission(ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, false, found)
	for _, list := range []corev1.ResourceList{ctr.Resources.Limits, ctr.Resources.Requests} {
		for _, name := range []string{MthreadsResourceCount, MthreadsResourceMemory, MthreadsResourceCores} {
			_, present := list[corev1.ResourceName(name)]
			assert.Equal(t, false, present)
		}
		whole := list[corev1.ResourceName(MthreadsWholeGPUResource)]
		assert.Equal(t, "1", whole.String())
	}

	// Whole card alone must pass through untouched.
	ctr = newContainer(map[string]string{"mthreads.com/gpu": "1"})
	found, err = dev.MutateAdmission(ctr, &corev1.Pod{})
	assert.Equal(t, false, found)
	assert.NilError(t, err)
	whole := ctr.Resources.Limits[corev1.ResourceName(MthreadsWholeGPUResource)]
	assert.Equal(t, "1", whole.String())

	ctr = newContainer(map[string]string{"mthreads.com/gpu": "0"})
	ctr.Resources.Requests = ctr.Resources.Limits.DeepCopy()
	found, err = dev.MutateAdmission(ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, false, found)
	_, limitPresent = ctr.Resources.Limits[corev1.ResourceName(MthreadsWholeGPUResource)]
	_, requestPresent = ctr.Resources.Requests[corev1.ResourceName(MthreadsWholeGPUResource)]
	assert.Equal(t, true, limitPresent)
	assert.Equal(t, true, requestPresent)
}

func TestBuildLegalMemorySlicesBoundaries(t *testing.T) {
	// math.MaxInt64 must terminate and end with the exact capacity.
	got := buildLegalMemorySlices(math.MaxInt64)
	if len(got) == 0 || got[len(got)-1] != math.MaxInt64 {
		t.Fatalf("expected the last slice to be memoryPerCard")
	}
	for i := 1; i < len(got)-1; i++ {
		if got[i] <= 0 || got[i] >= got[i+1] {
			t.Fatalf("slice list not strictly increasing: %v", got)
		}
	}
	if got[0] != 2 {
		t.Fatalf("expected the first power of two to be 2, got %d", got[0])
	}

	// Tiny capacities still end with the exact capacity.
	assert.DeepEqual(t, []int64{2}, buildLegalMemorySlices(2))
	assert.DeepEqual(t, []int64{2, 3}, buildLegalMemorySlices(3))
}

func Test_InitMthreadsDeviceReset(t *testing.T) {
	base := MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	// Apply an S5000 override first.
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  base.ResourceCountName,
		ResourceMemoryName: base.ResourceMemoryName,
		ResourceCoreName:   base.ResourceCoreName,
		MemoryPerCard:      []int64{160},
	})
	assert.DeepEqual(t, []int64{2, 4, 8, 16, 32, 64, 128, 160}, legalMemoryslices)

	// Re-initializing with an unset MemoryPerCard must reset to the
	// S4000 default instead of inheriting the previous override.
	InitMthreadsDevice(base)
	assert.DeepEqual(t, []int64{2, 4, 8, 16, 32, 64, 96}, legalMemoryslices)
}

func Test_MutateAdmissionMixedDeliveryCrossList(t *testing.T) {
	dev := &MthreadsDevices{}
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})

	res := func(limits, requests map[string]string) *corev1.Container {
		c := &corev1.Container{}
		if limits != nil {
			rl := corev1.ResourceList{}
			for k, v := range limits {
				rl[corev1.ResourceName(k)] = resource.MustParse(v)
			}
			c.Resources.Limits = rl
		}
		if requests != nil {
			rq := corev1.ResourceList{}
			for k, v := range requests {
				rq[corev1.ResourceName(k)] = resource.MustParse(v)
			}
			c.Resources.Requests = rq
		}
		return c
	}

	cases := []struct {
		name     string
		limits   map[string]string
		requests map[string]string
		wantErr  bool
	}{
		{
			name:     "whole in limits, slice in requests",
			limits:   map[string]string{"mthreads.com/gpu": "1"},
			requests: map[string]string{"mthreads.com/vgpu": "1"},
			wantErr:  true,
		},
		{
			name:     "slice in limits, whole in requests",
			limits:   map[string]string{"mthreads.com/vgpu": "1", "mthreads.com/sgpu-memory": "32"},
			requests: map[string]string{"mthreads.com/gpu": "1"},
			wantErr:  true,
		},
		{
			name:     "cores in limits, whole in requests",
			limits:   map[string]string{"mthreads.com/sgpu-core": "8"},
			requests: map[string]string{"mthreads.com/gpu": "1"},
			wantErr:  true,
		},
		{
			name:     "whole alone in requests",
			requests: map[string]string{"mthreads.com/gpu": "1"},
			wantErr:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := dev.MutateAdmission(res(tc.limits, tc.requests), &corev1.Pod{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("wantErr=%v, got error: %v", tc.wantErr, err)
			}
		})
	}
}

// Admission rewrites the sGPU core limit, and extended resources must have
// equal requests and limits. The API server's defaulting does not overwrite a
// request that is already set, so the rewritten limit has to be mirrored into
// the request.
func Test_MutateAdmissionKeepsCoreRequestInSync(t *testing.T) {
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})
	dev := &MthreadsDevices{}
	cores := corev1.ResourceName(MthreadsResourceCores)
	newCtr := func(resources map[string]string) *corev1.Container {
		rl := corev1.ResourceList{}
		for k, v := range resources {
			rl[corev1.ResourceName(k)] = resource.MustParse(v)
		}
		return &corev1.Container{Resources: corev1.ResourceRequirements{
			Limits:   rl.DeepCopy(),
			Requests: rl.DeepCopy(),
		}}
	}

	// Two cards with an explicit core request: the limit is pinned to a full
	// card per slice, and the request must follow.
	ctr := newCtr(map[string]string{"mthreads.com/vgpu": "2", "mthreads.com/sgpu-core": "8"})
	if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err != nil {
		t.Fatalf("MutateAdmission() error = %v", err)
	}
	limit, request := ctr.Resources.Limits[cores], ctr.Resources.Requests[cores]
	assert.Equal(t, "32", limit.String())
	assert.Equal(t, limit.String(), request.String(), "core request must match the rewritten limit")

	// One card without sgpu-memory takes the same path for a single card.
	ctr = newCtr(map[string]string{"mthreads.com/vgpu": "1", "mthreads.com/sgpu-core": "8"})
	if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err != nil {
		t.Fatalf("MutateAdmission() error = %v", err)
	}
	limit, request = ctr.Resources.Limits[cores], ctr.Resources.Requests[cores]
	assert.Equal(t, "16", limit.String())
	assert.Equal(t, limit.String(), request.String(), "core request must match the rewritten limit")

	// Without a core request the API server defaults one from the new limit,
	// so admission must not invent one.
	ctr = newCtr(map[string]string{"mthreads.com/vgpu": "2"})
	if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err != nil {
		t.Fatalf("MutateAdmission() error = %v", err)
	}
	if _, ok := ctr.Resources.Requests[cores]; ok {
		t.Error("admission added a core request although the pod set none")
	}
}

func zeroCountContainer(limits, requests map[string]string) *corev1.Container {
	toList := func(m map[string]string) corev1.ResourceList {
		if m == nil {
			return nil
		}
		rl := corev1.ResourceList{}
		for k, v := range m {
			rl[corev1.ResourceName(k)] = resource.MustParse(v)
		}
		return rl
	}
	return &corev1.Container{Name: "ctr", Resources: corev1.ResourceRequirements{Limits: toList(limits), Requests: toList(requests)}}
}

type zeroCountCase struct {
	name             string
	limits, requests map[string]string
	wantErr          bool
}

func TestMutateAdmissionZeroCount(t *testing.T) {
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})
	dev := &MthreadsDevices{}
	tests := []zeroCountCase{
		{name: "zero count in limits", limits: map[string]string{"mthreads.com/vgpu": "0"}},
		{name: "zero count in requests", requests: map[string]string{"mthreads.com/vgpu": "0"}},
		{name: "zero count with zero memory and cores", limits: map[string]string{"mthreads.com/vgpu": "0", "mthreads.com/sgpu-memory": "0", "mthreads.com/sgpu-core": "0"}},
		{name: "zero count with memory is still rejected", limits: map[string]string{"mthreads.com/vgpu": "0", "mthreads.com/sgpu-memory": "2"}, wantErr: true},
		{name: "zero count with cores is still rejected", limits: map[string]string{"mthreads.com/vgpu": "0", "mthreads.com/sgpu-core": "1"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctr := zeroCountContainer(tt.limits, tt.requests)
			found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
			if tt.wantErr {
				if err == nil {
					t.Fatal("MutateAdmission() admitted the container, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("MutateAdmission() error = %v, want the container admitted", err)
			}
			if !found {
				t.Fatal("MutateAdmission() = false, want a zero count to route the pod like other backends")
			}
			// Admission must agree with how the scheduler reads the request.
			req, err := dev.GenerateResourceRequests(ctr)
			if err != nil || req.Nums != 0 {
				t.Fatalf("GenerateResourceRequests() = %+v, %v; want no device", req, err)
			}
		})
	}
}

func TestMutateAdmissionZeroMemory(t *testing.T) {
	InitMthreadsDevice(MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	})
	dev := &MthreadsDevices{}
	tests := []zeroCountCase{
		{name: "zero memory", limits: map[string]string{"mthreads.com/vgpu": "1", "mthreads.com/sgpu-memory": "0"}},
		{name: "zero memory with cores", limits: map[string]string{"mthreads.com/vgpu": "1", "mthreads.com/sgpu-memory": "0", "mthreads.com/sgpu-core": "8"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctr := zeroCountContainer(tt.limits, nil)
			if _, err := dev.MutateAdmission(ctr, &corev1.Pod{}); err != nil {
				t.Fatalf("MutateAdmission() error = %v, want the container admitted", err)
			}
			// The same request as with no memory set: one whole card.
			req, err := dev.GenerateResourceRequests(ctr)
			if err != nil {
				t.Fatalf("GenerateResourceRequests() error = %v", err)
			}
			assert.DeepEqual(t, device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MthreadsGPUDevice,
				MemPercentagereq: 100,
				Coresreq:         coresPerMthreadsGPU,
			}, req)
		})
	}
}

// resetResourceNames restores the default resource names another test may
// have changed through InitMthreadsDevice.
func resetResourceNames() {
	MthreadsResourceCount = "mthreads.com/vgpu"
	MthreadsResourceMemory = "mthreads.com/sgpu-memory"
	MthreadsResourceCores = "mthreads.com/sgpu-core"
}
