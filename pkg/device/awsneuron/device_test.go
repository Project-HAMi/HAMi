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

package awsneuron

import (
	"fmt"
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/device"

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
		want bool
		err  error
	}{
		{
			name: "set neuron number",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"aws.amazon.com/neuron": *resource.NewQuantity(2, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{},
				},
			},
			want: true,
		},
		{
			name: "set request-only neuron number",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"aws.amazon.com/neuron": *resource.NewQuantity(2, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{}},
			},
			want: true,
		},
		{
			name: "set neuron cores",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"aws.amazon.com/neuroncore": *resource.NewQuantity(2, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{},
				},
			},
			want: true,
		},
		{
			name: "accept three neuron cores for Inferentia1 placement",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"aws.amazon.com/neuroncore": *resource.NewQuantity(3, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{},
				},
			},
			want: true,
		},
		{
			name: "accept request-only three neuron cores for Inferentia1 placement",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							"aws.amazon.com/neuroncore": *resource.NewQuantity(3, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{}},
			},
			want: true,
		},
		{
			name: "reject zero neuron core count",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"aws.amazon.com/neuroncore": *resource.NewQuantity(0, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{}},
			},
			want: false,
			err:  fmt.Errorf("aws.amazon.com/neuroncore must be greater than 0"),
		},
		{
			name: "reject negative neuron core count",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"aws.amazon.com/neuroncore": *resource.NewQuantity(-2, resource.DecimalSI),
						},
					},
				},
				p: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{}},
			},
			want: false,
			err:  fmt.Errorf("aws.amazon.com/neuroncore must be greater than 0"),
		},
		{
			name: "no neuron devices",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{},
					},
				},
				p: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{},
				},
			},
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := AWSNeuronConfig{
				ResourceCountName: "aws.amazon.com/neuron",
				ResourceCoreName:  "aws.amazon.com/neuroncore",
			}
			dev := InitAWSNeuronDevice(config)
			result, err := dev.MutateAdmission(test.args.ctr, test.args.p)
			assert.Equal(t, result, test.want)
			if test.err == nil {
				assert.NilError(t, err)
			} else {
				assert.Error(t, err, test.err.Error())
			}
		})
	}
}

func Test_GetNodeDevices(t *testing.T) {
	tests := []struct {
		name string
		args corev1.Node
		want []*device.DeviceInfo
	}{
		{
			name: "get node device",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"node.kubernetes.io/instance-type": "inf2",
					},
					Name: "test",
				},
				Status: corev1.NodeStatus{
					Capacity: corev1.ResourceList{
						"aws.amazon.com/neuron":     *resource.NewQuantity(1, resource.DecimalSI),
						"aws.amazon.com/neuroncore": *resource.NewQuantity(2, resource.DecimalSI),
					},
				},
			},
			want: []*device.DeviceInfo{
				{
					Index:   uint(0),
					ID:      "test-AWSNeuron-0",
					Count:   int64(2),
					Devmem:  int64(0),
					Devcore: int64(3),
					Type:    AWSNeuronDevice,
					Numa:    0,
					Health:  true,
					CustomInfo: map[string]any{
						AWSNodeType:             string("inf2"),
						AWSCoresPerNeuronDevice: int64(2),
					},
					DeviceVendor: AWSNeuronCommonWord,
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := AWSNeuronConfig{
				ResourceCountName: "aws.amazon.com/neuron",
				ResourceCoreName:  "aws.amazon.com/neuroncore",
			}
			dev := InitAWSNeuronDevice(config)
			result, _ := dev.GetNodeDevices(test.args)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

func Test_PatchAnnotations(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			annoinput *map[string]string
			pod       corev1.Pod
			pd        device.PodDevices
		}
		want map[string]string
	}{
		{
			name: "neuron device",
			args: struct {
				annoinput *map[string]string
				pod       corev1.Pod
				pd        device.PodDevices
			}{
				annoinput: &map[string]string{},
				pod: corev1.Pod{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"aws.amazon.com/neuron": resource.MustParse("2"),
									},
								},
							},
						},
					},
				},
				pd: device.PodDevices{
					AWSNeuronDevice: device.PodSingleDevice{
						device.ContainerDevices{
							{
								Idx:       0,
								UUID:      "test1",
								Type:      AWSNeuronDevice,
								Usedmem:   int64(0),
								Usedcores: int64(3),
								CustomInfo: map[string]any{
									AWSUsageInfo: 3,
								},
							},
							{
								Idx:       1,
								UUID:      "test2",
								Type:      AWSNeuronDevice,
								Usedmem:   int64(0),
								Usedcores: int64(3),
								CustomInfo: map[string]any{
									AWSUsageInfo: 3,
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				device.SupportDevices[AWSNeuronDevice]: "test1,AWSNeuron,0,2:test2,AWSNeuron,0,3;",
				AWSNeuronAssignedIndex:                 "0,1",
				AWSNeuronAssignedNode:                  "",
			},
		},
		{
			name: "neuroncore device",
			args: struct {
				annoinput *map[string]string
				pod       corev1.Pod
				pd        device.PodDevices
			}{
				annoinput: &map[string]string{},
				pod: corev1.Pod{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"aws.amazon.com/neuroncore": resource.MustParse("2"),
									},
								},
							},
						},
					},
				},
				pd: device.PodDevices{
					AWSNeuronDevice: device.PodSingleDevice{
						device.ContainerDevices{
							{
								Idx:       0,
								UUID:      "test1",
								Type:      AWSNeuronDevice,
								Usedmem:   int64(0),
								Usedcores: int64(3),
								CustomInfo: map[string]any{
									AWSUsageInfo: 3,
								},
							},
						},
					},
				},
			},
			want: map[string]string{
				device.SupportDevices[AWSNeuronDevice]: "test1,AWSNeuron,0,3:;",
				AWSNeuronAssignedIndex:                 "0,1",
				AWSNeuronAssignedNode:                  "",
				AWSNeuronResourceType:                  "aws.amazon.com/neuroncore",
			},
		},
		{
			name: "init container neuron device",
			args: struct {
				annoinput *map[string]string
				pod       corev1.Pod
				pd        device.PodDevices
			}{
				annoinput: &map[string]string{},
				pod: corev1.Pod{
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Limits: corev1.ResourceList{
										"aws.amazon.com/neuron": resource.MustParse("1"),
									},
								},
							},
						},
						Containers: []corev1.Container{
							{},
						},
					},
				},
				pd: device.PodDevices{
					AWSNeuronDevice: device.PodSingleDevice{
						device.ContainerDevices{
							{
								Idx:       0,
								UUID:      "test1",
								Type:      AWSNeuronDevice,
								Usedmem:   int64(0),
								Usedcores: int64(3),
								CustomInfo: map[string]any{
									AWSUsageInfo: 3,
								},
							},
						},
						device.ContainerDevices{},
					},
				},
			},
			want: map[string]string{
				device.SupportDevices[AWSNeuronDevice]: "test1,AWSNeuron,0,3:;",
				AWSNeuronAssignedIndex:                 "0",
				AWSNeuronAssignedNode:                  "",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := AWSNeuronConfig{
				ResourceCountName: "aws.amazon.com/neuron",
				ResourceCoreName:  "aws.amazon.com/neuroncore",
			}
			dev := InitAWSNeuronDevice(config)
			result := dev.PatchAnnotations(&test.args.pod, test.args.annoinput, test.args.pd)
			assert.Equal(t, result[dev.CommonWord()], test.want[dev.CommonWord()])
			assert.Equal(t, result[AWSNeuronAssignedIndex], test.want[AWSNeuronAssignedIndex])
			assert.Equal(t, result[AWSNeuronAssignedNode], test.want[AWSNeuronAssignedNode])
			assert.Equal(t, result[AWSNeuronResourceType], test.want[AWSNeuronResourceType])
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
					Type: AWSNeuronDevice,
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
			dev := AWSNeuronDevices{}
			result1, result2, result3 := dev.checkType(test.args.n)
			assert.Equal(t, result1, test.want1)
			assert.Equal(t, result2, test.want2)
			assert.Equal(t, result3, test.want3)
		})
	}
}

func Test_GenerateResourceRequests(t *testing.T) {
	tests := []struct {
		name    string
		args    *corev1.Container
		want    device.ContainerDeviceRequest
		wantErr bool
	}{
		{
			name: "allocate neuron device",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"aws.amazon.com/neuron": resource.MustParse("1"),
					},
					Requests: corev1.ResourceList{
						"aws.amazon.com/neuron": resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             AWSNeuronDevice,
				Memreq:           int64(0),
				MemPercentagereq: int64(0),
				Coresreq:         int64(0),
			},
		},
		{
			name: "allocate neuron core",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"aws.amazon.com/neuroncore": resource.MustParse("1"),
					},
					Requests: corev1.ResourceList{
						"aws.amazon.com/neuroncore": resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             AWSNeuronDevice,
				Memreq:           int64(0),
				MemPercentagereq: int64(0),
				TotalCoresreq:    1,
			},
		},
		{
			name: "allocate three neuron cores",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"aws.amazon.com/neuroncore": resource.MustParse("3"),
					},
					Requests: corev1.ResourceList{
						"aws.amazon.com/neuroncore": resource.MustParse("3"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:          1,
				Type:          AWSNeuronDevice,
				TotalCoresreq: 3,
			},
		},
		{
			name: "allocate request-only three neuron cores",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						"aws.amazon.com/neuroncore": resource.MustParse("3"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:          1,
				Type:          AWSNeuronDevice,
				TotalCoresreq: 3,
			},
		},
		{
			name: "reject zero neuron core request when admission is bypassed",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"aws.amazon.com/neuroncore": resource.MustParse("0"),
					},
				},
			},
			want:    device.ContainerDeviceRequest{},
			wantErr: true,
		},
		{
			name: "reject negative neuron core request when admission is bypassed",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"aws.amazon.com/neuroncore": resource.MustParse("-2"),
					},
				},
			},
			want:    device.ContainerDeviceRequest{},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := AWSNeuronConfig{
				ResourceCountName: "aws.amazon.com/neuron",
				ResourceCoreName:  "aws.amazon.com/neuroncore",
			}
			dev := InitAWSNeuronDevice(config)
			result, err := dev.GenerateResourceRequests(test.args)
			if test.wantErr {
				assert.Assert(t, err != nil)
				return
			}
			assert.NilError(t, err)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

func Test_countMaskAvailable(t *testing.T) {
	tests := []struct {
		name string
		args int64
		want int64
	}{
		{
			name: "test 3",
			args: int64(3),
			want: int64(2),
		},
		{
			name: "test 2",
			args: int64(2),
			want: int64(1),
		},
		{
			name: "test 1",
			args: int64(1),
			want: int64(1),
		},
		{
			name: "test 0",
			args: int64(0),
			want: int64(0),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result1 := countMaskAvailable(test.args)
			assert.DeepEqual(t, result1, test.want)
		})
	}
}

// makeDeviceUsages builds a 16-element []*device.DeviceUsage slice for use in
// Test_graphSelect. nodeType is stored in index 0's CustomInfo under AWSNodeType.
// usedOverrides maps device index to its Used value; all other indices default to 0.
// health sets the Health field on every entry.
func makeDeviceUsages(nodeType string, usedOverrides map[int]int64, health bool) []*device.DeviceUsage {
	devices := make([]*device.DeviceUsage, 16)
	for i := range 16 {
		du := &device.DeviceUsage{Index: uint(i), Health: health}
		if i == 0 {
			du.CustomInfo = map[string]any{AWSNodeType: nodeType}
		}
		if used, ok := usedOverrides[i]; ok {
			du.Used = used
		}
		devices[i] = du
	}
	return devices
}

// makeAWSDeviceUsage constructs a single *device.DeviceUsage for use in TestDevices_Fit.
// id is the device UUID, index is the device index, used/count are the sharing-slot
// fields, totalcore/usedcores are the core-mask fields, nodeType goes into
// CustomInfo[AWSNodeType], and health marks whether the device is schedulable.
func makeAWSDeviceUsage(id string, index uint, used, count, totalcore, usedcores int64, nodeType string, health bool) *device.DeviceUsage {
	return &device.DeviceUsage{
		ID:        id,
		Index:     index,
		Used:      used,
		Count:     count,
		Usedmem:   0,
		Totalmem:  0,
		Totalcore: totalcore,
		Usedcores: usedcores,
		Numa:      0,
		Type:      AWSNeuronDevice,
		Health:    health,
		CustomInfo: map[string]any{
			AWSNodeType: nodeType,
		},
	}
}

func Test_graphSelect(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			d []*device.DeviceUsage
			c int
		}
		want1 []int
	}{
		{
			name: "full allocate",
			args: struct {
				d []*device.DeviceUsage
				c int
			}{
				d: makeDeviceUsages("inf2", nil, true),
				c: 16,
			},
			want1: []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		},
		{
			name: "8 allocate fail",
			args: struct {
				d []*device.DeviceUsage
				c int
			}{
				d: makeDeviceUsages("trn", map[int]int64{7: 1, 13: 1}, true),
				c: 8,
			},
			want1: []int{},
		},
		{
			name: "8 allocate success",
			args: struct {
				d []*device.DeviceUsage
				c int
			}{
				d: makeDeviceUsages("trn", map[int]int64{7: 1}, true),
				c: 8,
			},
			want1: []int{8, 9, 10, 11, 12, 13, 14, 15},
		},
		{
			name: "8 allocate",
			args: struct {
				d []*device.DeviceUsage
				c int
			}{
				d: makeDeviceUsages("inf", map[int]int64{5: 1, 14: 1}, true),
				c: 8,
			},
			want1: []int{6, 7, 8, 9, 10, 11, 12, 13},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result1, _ := graphSelect(test.args.d, test.args.c, 0)
			assert.DeepEqual(t, result1, test.want1)
		})
	}
}

func TestDevices_Fit(t *testing.T) {
	config := AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron",
		ResourceCoreName:  "aws.amazon.com/neuroncore",
	}
	dev := InitAWSNeuronDevice(config)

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
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn", true),
				makeAWSDeviceUsage("dev-1", 0, 0, 12, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    1,
			wantDevIDs: []string{"dev-1"},
			wantReason: "",
		},
		{
			name: "fit fail: memory not enough",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 NumaNotFit",
		},
		{
			name: "fit fail: core not enough",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 1, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardInsufficientCore",
		},
		{
			name: "fit fail: type mismatch",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             "OtherType",
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardTypeMismatch",
		},
		{
			name: "fit fail: user assign use uuid mismatch",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-1", 0, 0, 2, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{"aws.amazon.com/use-neuron-uuid": "dev-0"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUuidMismatch",
		},
		{
			name: "fit fail: user assign no use uuid match",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{"aws.amazon.com/nouse-neuron-uuid": "dev-0"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUuidMismatch",
		},
		{
			name: "fit fail: card overused",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 2, 2, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardTimeSlicingExhausted",
		},
		{
			name: "mutex policy rejects used device",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 1, 2, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{"hami.io/gpu-scheduler-policy": "mutex"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "fit fail: NumaNotFit with multiple devices",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn", true),
				makeAWSDeviceUsage("dev-1", 1, 0, 2, 3, 0, "trn", true),
			},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/2 NumaNotFit",
		},
		{
			name: "fit fail: CardNotHealth",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn", false),
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 0,
				Coresreq:         2,
				Type:             AWSNeuronDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardNotHealth",
		},
		{
			name: "inf multi-device: all unhealthy",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 4, 15, 0, "inf1.6xlarge", false),
				makeAWSDeviceUsage("dev-1", 1, 0, 4, 15, 0, "inf1.6xlarge", false),
			},
			request:    device.ContainerDeviceRequest{Nums: 2, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "2/2 CardNotHealth",
		},
		{
			name: "inf multi-device: all in use",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 1, 4, 15, 15, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 1, 4, 15, 15, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 2, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "2/2 CardInsufficientCore",
		},
		{
			name: "inf multi-device: mutex rejects used devices",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 1, 4, 15, 1, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 1, 4, 15, 1, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 1, TotalCoresreq: 5, Type: AWSNeuronDevice},
			annos:      map[string]string{"hami.io/gpu-scheduler-policy": "mutex"},
			wantReason: "2/2 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "inf multi-device: UUID mismatch",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 4, 15, 0, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 0, 4, 15, 0, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 1, TotalCoresreq: 5, Type: AWSNeuronDevice},
			annos:      map[string]string{AWSNeuronNoUseUUID: "dev-1"},
			wantReason: "1/2 CardUuidMismatch",
		},
		{
			name: "trn multi-device: mixed causes count each device once",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn1.32xlarge", false),
				makeAWSDeviceUsage("dev-1", 1, 0, 2, 3, 0, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-2", 2, 2, 2, 3, 3, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-3", 3, 1, 2, 3, 1, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-4", 4, 0, 2, 3, 0, "trn1.32xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 4, Type: AWSNeuronDevice},
			annos:      map[string]string{"hami.io/gpu-scheduler-policy": "mutex", AWSNeuronNoUseUUID: "dev-0,dev-1"},
			wantReason: "1/5 CardNotHealth, 1/5 CardTimeSlicingExhausted, 1/5 CardUuidMismatch, 1/5 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "inf core request: no free cores",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 1, 4, 15, 15, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 1, 4, 15, 15, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 1, TotalCoresreq: 5, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "2/2 CardInsufficientCore",
		},
		{
			name: "inf core request: too few free cores in total",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 1, 4, 15, 7, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 1, 4, 15, 7, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 1, TotalCoresreq: 5, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "2/2 CardInsufficientCore",
		},
		{
			name: "trn multi-device: enough free devices but no aligned group",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 1, 2, 3, 3, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-2", 2, 0, 2, 3, 0, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-3", 3, 0, 2, 3, 0, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-4", 4, 0, 2, 3, 0, "trn1.32xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 4, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "1/5 NumaNotFit",
		},
		{
			name: "inf multi-device: enough free devices but not adjacent",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 4, 15, 0, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 1, 4, 15, 15, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-2", 2, 0, 4, 15, 0, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-3", 3, 1, 4, 15, 15, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 2, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "1/4 NumaNotFit",
		},
		{
			name: "trn core request: enough free cores but no aligned group",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 2, 3, 0, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 1, 2, 3, 3, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-2", 2, 0, 2, 3, 0, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-3", 3, 0, 2, 3, 0, "trn1.32xlarge", true),
				makeAWSDeviceUsage("dev-4", 4, 0, 2, 3, 0, "trn1.32xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 1, TotalCoresreq: 7, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "1/5 NumaNotFit",
		},
		{
			name: "inf core request: enough free cores but not contiguous",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 1, 4, 15, 8, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 0, 4, 15, 0, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 1, TotalCoresreq: 5, Type: AWSNeuronDevice},
			annos:      map[string]string{},
			wantReason: "1/2 NumaNotFit",
		},
		{
			name: "inf multi-device: position failure keeps only the UUID mismatch",
			devices: []*device.DeviceUsage{
				makeAWSDeviceUsage("dev-0", 0, 0, 4, 15, 0, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-1", 1, 0, 4, 15, 0, "inf1.6xlarge", false),
				makeAWSDeviceUsage("dev-2", 2, 0, 4, 15, 0, "inf1.6xlarge", true),
				makeAWSDeviceUsage("dev-3", 3, 0, 4, 15, 0, "inf1.6xlarge", true),
			},
			request:    device.ContainerDeviceRequest{Nums: 2, Type: AWSNeuronDevice},
			annos:      map[string]string{AWSNeuronNoUseUUID: "dev-3"},
			wantReason: "1/4 CardUuidMismatch, 1/4 NumaNotFit",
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
			if len(result[AWSNeuronDevice]) != test.wantLen {
				t.Errorf("expected len: %d, got len %d", test.wantLen, len(result[AWSNeuronDevice]))
			}
			if test.wantFit {
				for idx, id := range test.wantDevIDs {
					if id != result[AWSNeuronDevice][idx].UUID {
						t.Errorf("expected device id: %s, got device id %s", id, result[AWSNeuronDevice][idx].UUID)
					}
				}
			}
			if reason != test.wantReason {
				t.Errorf("expected reason: %s, got reason: %s", test.wantReason, reason)
			}
		})
	}
}

// Test_graphSelect_ScoreSortedInput covers the order the scheduler actually
// hands to Fit. DeviceUsageList sorts by score, so a busy device can sit at
// position zero while its Index is elsewhere. graphSelect must reason about
// physical adjacency and report indexes, because Fit matches its result
// against DeviceUsage.Index. Every device carries the node type here, as
// GetNodeDevices sets CustomInfo on all of them.
func Test_graphSelect_ScoreSortedInput(t *testing.T) {
	devices := makeDeviceUsages("trn", map[int]int64{5: 1}, true)
	for _, d := range devices {
		d.CustomInfo = map[string]any{AWSNodeType: "trn"}
	}

	// Move the busy device to the front, as a score sort would.
	scoreOrdered := []*device.DeviceUsage{devices[5]}
	for i, d := range devices {
		if i != 5 {
			scoreOrdered = append(scoreOrdered, d)
		}
	}

	got, _ := graphSelect(scoreOrdered, 4, 0)
	assert.DeepEqual(t, got, []int{0, 1, 2, 3})

	// Every returned value has to name a free device.
	byIndex := map[uint]*device.DeviceUsage{}
	for _, d := range devices {
		byIndex[d.Index] = d
	}
	for _, idx := range got {
		d, ok := byIndex[uint(idx)]
		assert.Assert(t, ok, "graphSelect returned %d, which is not a device index", idx)
		assert.Assert(t, d.Used == 0, "graphSelect returned busy device index %d", idx)
	}
}

// makeOffsetDeviceUsages builds devices whose Index deliberately does not equal
// its slice position, so a result made of positions is distinguishable from one
// made of indexes.
func makeOffsetDeviceUsages(nodeType string, base uint, n int, used map[uint]int64) []*device.DeviceUsage {
	devices := make([]*device.DeviceUsage, n)
	for i := range n {
		idx := base + uint(i)
		du := &device.DeviceUsage{
			Index:      idx,
			Health:     true,
			CustomInfo: map[string]any{AWSNodeType: nodeType},
		}
		if u, ok := used[idx]; ok {
			du.Used = u
		}
		devices[i] = du
	}
	return devices
}

// Test_graphSelect_ReturnsIndexesNotPositions pins the contract Fit relies on.
// Fit matches the returned values against DeviceUsage.Index, so graphSelect has
// to report indexes. With an index set that does not start at zero, a result
// built from slice positions names devices that do not exist, and Fit's lookup
// loop then appends nothing while still reporting a successful fit.
func Test_graphSelect_ReturnsIndexesNotPositions(t *testing.T) {
	devices := makeOffsetDeviceUsages("trn", 100, 16, nil)

	got, _ := graphSelect(devices, 4, 0)
	assert.DeepEqual(t, got, []int{100, 101, 102, 103})

	known := map[int]bool{}
	for _, d := range devices {
		known[int(d.Index)] = true
	}
	for _, idx := range got {
		assert.Assert(t, known[idx], "graphSelect returned %d, which is not a device index", idx)
	}
}

// Test_graphSelect_BusyDeviceWithOffsetIndexes checks the same contract when a
// device is taken, which is the case that used to hand out an in-use device.
func Test_graphSelect_BusyDeviceWithOffsetIndexes(t *testing.T) {
	devices := makeOffsetDeviceUsages("trn", 100, 16, map[uint]int64{101: 1})

	got, _ := graphSelect(devices, 4, 0)
	assert.DeepEqual(t, got, []int{104, 105, 106, 107})

	byIndex := map[uint]*device.DeviceUsage{}
	for _, d := range devices {
		byIndex[d.Index] = d
	}
	for _, idx := range got {
		d, ok := byIndex[uint(idx)]
		assert.Assert(t, ok, "graphSelect returned %d, which is not a device index", idx)
		assert.Assert(t, d.Used == 0, "graphSelect returned busy device index %d", idx)
	}
}

// Test_graphSelect_NodeTypeReadFromLowestIndex covers the node type lookup.
// GetNodeDevices hands the same CustomInfo map to every device, but the check
// only inspects the first element, so it has to run after the slice is ordered
// by index rather than by score.
func Test_graphSelect_NodeTypeReadFromLowestIndex(t *testing.T) {
	devices := makeDeviceUsages("trn", nil, true)
	// Only the lowest-index device carries the node type, and the score sort
	// has moved a different device to the front.
	scoreOrdered := []*device.DeviceUsage{devices[7]}
	for i, d := range devices {
		if i != 7 {
			scoreOrdered = append(scoreOrdered, d)
		}
	}

	got, _ := graphSelect(scoreOrdered, 4, 0)
	assert.DeepEqual(t, got, []int{0, 1, 2, 3})
}

func Test_graphSelect_ReturnsMasksForCoreRequests(t *testing.T) {
	// 2 devices on inf1 (ring), 4 cores each (Totalcore = 15).
	// Device 0 has lower 2 cores used (Usedcores = 3).
	// Device 1 is free (Usedcores = 0).
	// Requesting 5 cores across 2 devices:
	// Dev 0 provides top 2 cores (mask: 12 = 0b1100).
	// Dev 1 provides bottom 3 cores (mask: 7 = 0b0111).
	dev0 := &device.DeviceUsage{
		Index: 0, Health: true, Totalcore: 15, Count: 4, Used: 1, Usedcores: 3,
		CustomInfo: map[string]any{AWSNodeType: "inf1.6xlarge"},
	}
	dev1 := &device.DeviceUsage{
		Index: 1, Health: true, Totalcore: 15, Count: 4, Used: 0, Usedcores: 0,
		CustomInfo: map[string]any{AWSNodeType: "inf1.6xlarge"},
	}
	got, masks := graphSelect([]*device.DeviceUsage{dev0, dev1}, 2, 5)
	assert.DeepEqual(t, got, []int{0, 1})
	assert.DeepEqual(t, masks, []int64{12, 7})
}

func Test_AWSNeuronDevices_CheckHealth(t *testing.T) {
	const countName, coreName = "aws.amazon.com/neuron", "aws.amazon.com/neuroncore"
	dev := &AWSNeuronDevices{resourceCountName: countName, resourceCoreName: coreName}

	set := func(l corev1.ResourceList, name string, v int64) {
		if v > 0 {
			l[corev1.ResourceName(name)] = *resource.NewQuantity(v, resource.DecimalSI)
		}
	}
	// allocatable/capacity are {neuron count, neuroncore count}.
	node := func(name, instanceType string, allocatable, capacity [2]int64) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{},
				Capacity:    corev1.ResourceList{},
			},
		}
		if instanceType != "" {
			n.Labels["node.kubernetes.io/instance-type"] = instanceType
		}
		set(n.Status.Allocatable, countName, allocatable[0])
		set(n.Status.Allocatable, coreName, allocatable[1])
		set(n.Status.Capacity, countName, capacity[0])
		set(n.Status.Capacity, coreName, capacity[1])
		return n
	}
	check := func(n *corev1.Node, wantHealthy, wantUpdate bool) {
		t.Helper()
		healthy, needUpdate := dev.CheckHealth(AWSNeuronDevice, n)
		assert.Equal(t, healthy, wantHealthy)
		assert.Equal(t, needUpdate, wantUpdate)
	}

	check(nil, false, false)

	// Devices still in Capacity but gone from Allocatable must not stay schedulable.
	check(node("neuron-health-unallocatable", "inf2.xlarge", [2]int64{0, 0}, [2]int64{4, 8}), false, false)
	check(node("neuron-health-absent", "", [2]int64{}, [2]int64{}), false, false)
	// Neuron count still allocatable but every neuroncore gone: not usable either.
	check(node("neuron-health-nocores", "inf2.xlarge", [2]int64{4, 0}, [2]int64{4, 8}), false, false)

	present := node("neuron-health-present", "inf2.xlarge", [2]int64{4, 8}, [2]int64{4, 8})
	check(present, true, true)
	check(present, true, false)

	// The device list is built from both capacities, so a core-count change re-registers.
	check(node("neuron-health-present", "inf2.xlarge", [2]int64{4, 8}, [2]int64{4, 16}), true, true)
	// graphSelect reads the instance-type label, so a label-only change re-registers too.
	relabeled := node("neuron-health-present", "inf2.48xlarge", [2]int64{4, 8}, [2]int64{4, 16})
	check(relabeled, true, true)
	check(relabeled, true, false)

	// A partial allocatable drop stays healthy; the changed count re-registers the node.
	check(node("neuron-health-present", "inf2.48xlarge", [2]int64{2, 4}, [2]int64{4, 16}), true, true)

	// Allocatable going to 0 forgets the registration, so the same observation coming back
	// re-registers even though nothing in the fingerprint changed.
	check(node("neuron-health-present", "inf2.48xlarge", [2]int64{0, 0}, [2]int64{4, 16}), false, false)
	check(node("neuron-health-present", "inf2.48xlarge", [2]int64{2, 4}, [2]int64{4, 16}), true, true)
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
	dev := InitAWSNeuronDevice(AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron",
		ResourceCoreName:  "aws.amazon.com/neuroncore",
	})
	tests := []zeroCountCase{
		{name: "zero count in limits", limits: map[string]string{"aws.amazon.com/neuron": "0"}},
		{name: "zero count in requests", requests: map[string]string{"aws.amazon.com/neuron": "0"}},
		{name: "zero count with cores is still rejected", limits: map[string]string{"aws.amazon.com/neuron": "0", "aws.amazon.com/neuroncore": "2"}, wantErr: true},
		{name: "zero cores is still rejected", limits: map[string]string{"aws.amazon.com/neuroncore": "0"}, wantErr: true},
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
