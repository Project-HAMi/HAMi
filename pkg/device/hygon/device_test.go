/*cardtype string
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

package hygon

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func Test_MutateAdmission(t *testing.T) {
	config := HygonConfig{
		ResourceMemoryName: "hygon.com/hcumem",
		ResourceCountName:  "hygon.com/hcunum",
		ResourceCoreName:   "hygon.com/hcucores",
	}
	InitHCUDevice(config)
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
			name: "set to resource limits",
			args: struct {
				ctr *corev1.Container
				p   *corev1.Pod
			}{
				ctr: &corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hygon.com/hcunum": resource.MustParse("1"),
						},
					},
				},
				p: &corev1.Pod{},
			},
			want: true,
			err:  nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := HCUDevices{}
			result, err := dev.MutateAdmission(test.args.ctr, test.args.p)
			if err != test.err {
				klog.InfoS("set to resource limits failed")
			}
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_checkHCUtype(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			annos    map[string]string
			cardtype string
		}
		want bool
	}{
		{
			name: "exist one hcu in use type",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/use-hcutype": "hcu",
				},
				cardtype: "hcu",
			},
			want: true,
		},
		{
			name: "the different of hcu in use type",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/use-hcutype": "hcu",
				},
				cardtype: "test",
			},
			want: false,
		},
		{
			name: "no hcu in use annotation",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos:    map[string]string{},
				cardtype: "hcu",
			},
			want: true,
		},
		{
			name: "exist multi hcu in use type",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/use-hcutype": "hcu,test",
				},
				cardtype: "hcu",
			},
			want: true,
		},
		{
			name: "exist one hcu no use type",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/nouse-hcutype": "hcu",
				},
				cardtype: "hcu",
			},
			want: false,
		},
		{
			name: "no hcu in use annotation",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos:    map[string]string{},
				cardtype: "hcu",
			},
			want: true,
		},
		{
			name: "exist multi hcu no use type",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/nouse-hcutype": "test,hcu",
				},
				cardtype: "test",
			},
			want: false,
		},
		{
			name: "the different of hcu no use type",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/nouse-hcutype": "hcu",
				},
				cardtype: "test",
			},
			want: true,
		},
		{
			name: "empty use type annotation is no constraint",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/use-hcutype": "",
				},
				cardtype: "hcu",
			},
			want: true,
		},
		{
			name: "empty nouse type annotation excludes nothing",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/nouse-hcutype": "",
				},
				cardtype: "hcu",
			},
			want: true,
		},
		{
			name: "whitespace-only nouse type annotation excludes nothing",
			args: struct {
				annos    map[string]string
				cardtype string
			}{
				annos: map[string]string{
					"hygon.com/nouse-hcutype": "   ",
				},
				cardtype: "hcu",
			},
			want: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := checkHCUtype(test.args.annos, test.args.cardtype)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_GetNodeDevices(t *testing.T) {
	dev := HCUDevices{}
	tests := []struct {
		name string
		args corev1.Node
		want []*device.DeviceInfo
		err  error
	}{
		{
			name: "no annotation",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			want: []*device.DeviceInfo{},
			err:  errors.New("annos not found " + RegisterAnnos),
		},
		{
			name: "exist hcu device",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"hami.io/node-hcu-register": "test-0,1,1024,100,HCU,0,true,0,test:",
					},
				},
			},
			want: []*device.DeviceInfo{
				{
					ID:           "test-0",
					Count:        int64(1),
					Devmem:       int64(1024),
					Devcore:      int64(100),
					Type:         dev.CommonWord(),
					Numa:         0,
					Health:       true,
					Index:        uint(0),
					Mode:         "test",
					DeviceVendor: HygonHCUCommonWord,
				},
			},
			err: nil,
		},
		{
			name: "no hcu device",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"hami.io/node-hcu-register": ":",
					},
				},
			},
			want: []*device.DeviceInfo{},
			err:  errors.New("no gpu found on node"),
		},
		{
			name: "node annotations not decode successfully",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"hami.io/node-hcu-register": "",
					},
				},
			},
			want: []*device.DeviceInfo{},
			err:  errors.New("node annotations not decode successfully"),
		},
		{
			name: "hcu device length less than 7",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"hami.io/node-hcu-register": "test-0,1,1024,100,HCU:",
					},
				},
			},
			want: []*device.DeviceInfo{},
			err:  errors.New("node annotations not decode successfully"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := dev.GetNodeDevices(test.args)
			if err != nil {
				klog.Errorf("got %v, want %v", err, test.err)
			}
			assert.DeepEqual(t, result, test.want)
		})
	}
}

func Test_CheckHealth(t *testing.T) {
	const resourceName = "hygon.com/dcunum"
	previous := HygonResourceCount
	t.Cleanup(func() { HygonResourceCount = previous })
	HygonResourceCount = resourceName

	node := func(name string, allocatable int64, registerAnno string) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}},
			Status:     corev1.NodeStatus{Allocatable: corev1.ResourceList{}},
		}
		if allocatable > 0 {
			n.Status.Allocatable[resourceName] = *resource.NewQuantity(allocatable, resource.DecimalSI)
		}
		if registerAnno != "" {
			n.Annotations[RegisterAnnos] = registerAnno
		}
		return n
	}

	dev := HCUDevices{}

	t.Run("no allocatable is unhealthy", func(t *testing.T) {
		healthy, needUpdate := dev.CheckHealth(HygonHCUDevice, node("hcu-absent", 0, "anno"))
		assert.Equal(t, healthy, false)
		assert.Equal(t, needUpdate, false)
	})

	t.Run("allocatable present registers then stays cached", func(t *testing.T) {
		n := node("hcu-present", 4, "anno-v1")
		healthy, needUpdate := dev.CheckHealth(HygonHCUDevice, n)
		assert.Equal(t, healthy, true)
		assert.Equal(t, needUpdate, true)

		healthy, needUpdate = dev.CheckHealth(HygonHCUDevice, n)
		assert.Equal(t, healthy, true)
		assert.Equal(t, needUpdate, false)

		healthy, needUpdate = dev.CheckHealth(HygonHCUDevice, node("hcu-present", 4, "anno-v2"))
		assert.Equal(t, healthy, true)
		assert.Equal(t, needUpdate, true)
	})
}

func Test_checkType(t *testing.T) {
	prevPrefix := configuredResourcePrefix
	configuredResourcePrefix = defaultHygonResourcePrefix
	t.Cleanup(func() { configuredResourcePrefix = prevPrefix })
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
				annos: map[string]string{
					"hygon.com/use-hcutype": "HCU",
				},
				d: device.DeviceUsage{
					Type: "HCU",
				},
				n: device.ContainerDeviceRequest{
					Type: "HCU",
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
				annos: map[string]string{
					"hygon.com/use-hcutype": "HCU",
				},
				d: device.DeviceUsage{
					Type: "HCU",
				},
				n: device.ContainerDeviceRequest{
					Type: "test",
				},
			},
			want1: false,
			want2: false,
			want3: false,
		},
		{
			name: "raw K100_AI still matches default hcu",
			args: struct {
				annos map[string]string
				d     device.DeviceUsage
				n     device.ContainerDeviceRequest
			}{
				annos: map[string]string{},
				d: device.DeviceUsage{
					Type: "K100_AI",
				},
				n: device.ContainerDeviceRequest{
					Type: "HCU",
				},
			},
			want1: true,
			want2: true,
			want3: false,
		},
		{
			name: "DCU-K100_AI does not match default hcu",
			args: struct {
				annos map[string]string
				d     device.DeviceUsage
				n     device.ContainerDeviceRequest
			}{
				annos: map[string]string{},
				d: device.DeviceUsage{
					Type: "DCU-K100_AI",
				},
				n: device.ContainerDeviceRequest{
					Type: "HCU",
				},
			},
			want1: true,
			want2: false,
			want3: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := HCUDevices{}
			result1, result2, result3 := dev.checkType(test.args.annos, test.args.d, test.args.n)
			assert.Equal(t, result1, test.want1)
			assert.Equal(t, result2, test.want2)
			assert.Equal(t, result3, test.want3)
		})
	}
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
					HygonHCUDevice: device.PodSingleDevice{
						[]device.ContainerDevice{
							{
								Idx:       1,
								UUID:      "test1",
								Type:      HygonHCUDevice,
								Usedmem:   int64(2048),
								Usedcores: int64(1),
							},
						},
					},
				},
			},
			want: map[string]string{
				device.InRequestDevices[HygonHCUDevice]: "test1,HCU,2048,1:;",
				device.SupportDevices[HygonHCUDevice]:   "test1,HCU,2048,1:;",
			},
		},
		{
			name: "no device",
			args: struct {
				annoinput *map[string]string
				pd        device.PodDevices
			}{
				annoinput: &map[string]string{},
				pd:        device.PodDevices{},
			},
			want: map[string]string{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := HCUDevices{}
			result := dev.PatchAnnotations(&corev1.Pod{}, test.args.annoinput, test.args.pd)
			assert.DeepEqual(t, result, test.want)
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
			name: "don't set to limits and request",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{},
					Requests: corev1.ResourceList{},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "hcuResourceCount,hcuesourceMem and hcuResourceCores set to limits and request",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("1"),
						"hygon.com/hcumem":   resource.MustParse("1024"),
					},
					Requests: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("1"),
						"hygon.com/hcumem":   resource.MustParse("1024"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             HygonHCUDevice,
				Memreq:           int64(1024),
				MemPercentagereq: int64(0),
				Coresreq:         int64(1),
			},
		},
		{
			name: "hcuResourceMem,hcuResourceCores don't set limit and hcuResourceCount set to limits and request",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum": resource.MustParse("1"),
					},
					Requests: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("1"),
						"hygon.com/hcumem":   resource.MustParse("1024"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             HygonHCUDevice,
				Memreq:           int64(1024),
				MemPercentagereq: int64(0),
				Coresreq:         int64(1),
			},
		},
		{
			name: "omitted cores reserve no compute",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum": resource.MustParse("1"),
						"hygon.com/hcumem": resource.MustParse("1024"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             HygonHCUDevice,
				Memreq:           int64(1024),
				MemPercentagereq: int64(0),
				Coresreq:         int64(0),
			},
		},
		{
			name: "count only keeps full memory and reserves no compute",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum": resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             HygonHCUDevice,
				Memreq:           int64(0),
				MemPercentagereq: int64(100),
				Coresreq:         int64(0),
			},
		},
		{
			name: "hcuResourceMem don't set limit and request,hcuResourceCores don't set limit and hcuResourceCount set to limits and request",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum": resource.MustParse("1"),
					},
					Requests: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             HygonHCUDevice,
				Memreq:           int64(0),
				MemPercentagereq: int64(100),
				Coresreq:         int64(1),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := HCUDevices{}
			fs := flag.FlagSet{}
			ParseConfig(&fs)
			result, _ := dev.GenerateResourceRequests(test.args)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

func Test_GenerateResourceRequests_OutOfRangeValues(t *testing.T) {
	tests := []struct {
		name string
		args *corev1.Container
		want device.ContainerDeviceRequest
	}{
		{
			name: "negative hcu cores",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("-1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "cores 101 out of range",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("101"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "cores 150 out of range",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("150"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "cores 200 out of range",
			args: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"hygon.com/hcunum":   resource.MustParse("1"),
						"hygon.com/hcucores": resource.MustParse("200"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := HCUDevices{}
			fs := flag.FlagSet{}
			ParseConfig(&fs)
			result, _ := dev.GenerateResourceRequests(test.args)
			assert.DeepEqual(t, result, test.want)
		})
	}
}

// Test_GenerateResourceRequests_MemoryFactorOverflow covers the case where the
// raw memory request fits in int64 but overflows once MemoryFactor is applied.
func Test_GenerateResourceRequests_MemoryFactorOverflow(t *testing.T) {
	origFactor := MemoryFactor
	MemoryFactor = 1024
	defer func() { MemoryFactor = origFactor }()

	dev := HCUDevices{}
	fs := flag.FlagSet{}
	ParseConfig(&fs)

	// 9100000000000000 fits in int64, but 9100000000000000 * 1024 does not.
	ctr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"hygon.com/hcunum": resource.MustParse("1"),
				"hygon.com/hcumem": resource.MustParse("9100000000000000"),
			},
		},
	}
	result, _ := dev.GenerateResourceRequests(ctr)
	assert.DeepEqual(t, result, device.ContainerDeviceRequest{})
}

func TestDevices_LockNode(t *testing.T) {
	tests := []struct {
		name        string
		node        *corev1.Node
		pod         *corev1.Pod
		hasLock     bool
		expectError bool
	}{
		{
			name:        "Test with no containers",
			node:        &corev1.Node{},
			pod:         &corev1.Pod{Spec: corev1.PodSpec{}},
			hasLock:     false,
			expectError: false,
		},
		{
			name: "Test with regular container resource requests",
			node: &corev1.Node{},
			pod: &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				"hygon.com/hcunum": resource.MustParse("1"),
			}}}}}},
			hasLock:     true,
			expectError: false,
		},
		{
			name: "Test with init container resource requests",
			node: &corev1.Node{},
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					"hygon.com/hcunum": resource.MustParse("1"),
				}}}},
				Containers: []corev1.Container{{Name: "cpu-app"}},
			}},
			hasLock:     true,
			expectError: false,
		},
		{
			name: "Test with init and regular container resource requests",
			node: &corev1.Node{},
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					"hygon.com/hcunum": resource.MustParse("1"),
				}}}},
				Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					"hygon.com/hcunum": resource.MustParse("1"),
				}}}},
			}},
			hasLock:     true,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Initialize fake clientset and pre-load test data
			client.KubeClient = fake.NewClientset()
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "testNode",
					Annotations: map[string]string{"test-annotation-key": "test-annotation-value", device.InRequestDevices["HCU"]: "some-value"},
				},
			}

			// Add the node to the fake clientset
			_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create test node: %v", err)
			}

			dev := InitHCUDevice(HygonConfig{
				ResourceCountName:  "hygon.com/hcunum",
				ResourceMemoryName: "hygon.com/hcumem",
				ResourceCoreName:   "hygon.com/hcucores",
			})
			err = dev.LockNode(node, tt.pod)
			if tt.expectError {
				assert.Equal(t, err != nil, true)
			} else {
				assert.NilError(t, err)
			}
			node, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
			assert.NilError(t, err)
			fmt.Println(node.Annotations)
			_, ok := node.Annotations[NodeLockHCU]
			assert.Equal(t, ok, tt.hasLock)
		})
	}
}

func TestDevices_ReleaseNodeLock(t *testing.T) {
	tests := []struct {
		name           string
		node           *corev1.Node
		pod            *corev1.Pod
		lockAnnotation string
		hasLock        bool
		expectError    bool
	}{
		{
			name:           "Test with no containers",
			node:           &corev1.Node{},
			pod:            &corev1.Pod{Spec: corev1.PodSpec{}},
			lockAnnotation: "lock-values,default,nozerorr",
			hasLock:        true,
			expectError:    false,
		},
		{
			name: "Test with regular container resource requests",
			node: &corev1.Node{},
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name:      "nozerorr",
				Namespace: "default",
			}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				"hygon.com/hcunum": resource.MustParse("1"),
			}}}}}},
			lockAnnotation: "lock-values,default,nozerorr",
			hasLock:        false,
			expectError:    false,
		},
		{
			name: "Test with init container resource requests",
			node: &corev1.Node{},
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name:      "init-hcunum",
				Namespace: "default",
			}, Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				"hygon.com/hcunum": resource.MustParse("1"),
			}}}}}},
			lockAnnotation: "lock-values,default,init-hcunum",
			hasLock:        false,
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Initialize fake clientset and pre-load test data
			client.KubeClient = fake.NewClientset()
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "testNode",
					Annotations: map[string]string{"test-annotation-key": "test-annotation-value", device.InRequestDevices["HCU"]: "some-value", NodeLockHCU: tt.lockAnnotation},
				},
			}

			// Add the node to the fake clientset
			_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create test node: %v", err)
			}

			dev := InitHCUDevice(HygonConfig{
				ResourceCountName:  "hygon.com/hcunum",
				ResourceMemoryName: "hygon.com/hcumem",
				ResourceCoreName:   "hygon.com/hcucores",
			})
			err = dev.ReleaseNodeLock(node, tt.pod)
			if tt.expectError {
				assert.Equal(t, err != nil, true)
			} else {
				assert.NilError(t, err)
			}
			node, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
			assert.NilError(t, err)
			fmt.Println(node.Annotations)
			_, ok := node.Annotations[NodeLockHCU]
			assert.Equal(t, ok, tt.hasLock)
		})
	}
}

func TestDevices_Fit(t *testing.T) {
	config := HygonConfig{
		ResourceCountName:  "hygon.com/hcunum",
		ResourceMemoryName: "hygon.com/hcumem",
		ResourceCoreName:   "hygon.com/hcucores",
	}
	dev := InitHCUDevice(config)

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
					Type:      HygonHCUDevice,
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
					Type:      HygonHCUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
			},
			annos:      map[string]string{HCUUseUUID: "dev-0"},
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
			},
			annos:      map[string]string{HCUNoUseUUID: "dev-0"},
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         120,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         100,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         0,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         20,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 10,
				Coresreq:         20,
				Type:             HygonHCUDevice,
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
					Type:      HygonHCUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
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
					Type:      HygonHCUDevice,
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
					Type:      HygonHCUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             3,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         20,
				Type:             HygonHCUDevice,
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
				Type:      HygonHCUDevice,
				Health:    false,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             HygonHCUDevice,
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
			if len(result[HygonHCUDevice]) != test.wantLen {
				t.Errorf("expected len: %d, got len %d", test.wantLen, len(result[HygonHCUDevice]))
			}
			if test.wantFit {
				for idx, id := range test.wantDevIDs {
					if id != result[HygonHCUDevice][idx].UUID {
						t.Errorf("expected device id: %s, got device id %s", id, result[HygonHCUDevice][idx].UUID)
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
			dev := &HCUDevices{}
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
	dev := &HCUDevices{}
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
			Type:      HygonHCUDevice,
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
				Type:     HygonHCUDevice,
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
			Type:     HygonHCUDevice,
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
			Type:     HygonHCUDevice,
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

func Test_GenerateResourceRequests_CoresValidation(t *testing.T) {
	// Without the resource names the count and cores limits share the key "",
	// and the cores value is read as the device count.
	InitHCUDevice(HygonConfig{ResourceMemoryName: "hygon.com/hcumem", ResourceCountName: "hygon.com/hcunum", ResourceCoreName: "hygon.com/hcucores"})
	dev := &HCUDevices{}
	for _, tt := range []struct {
		name    string
		cores   string
		wantOk  bool
		wantVal int64
	}{
		{name: "0 cores", cores: "0", wantOk: true, wantVal: 0},
		{name: "50 cores", cores: "50", wantOk: true, wantVal: 50},
		{name: "100 cores", cores: "100", wantOk: true, wantVal: 100},
		{name: "101 cores", cores: "101", wantOk: false},
		{name: "150 cores", cores: "150", wantOk: false},
		{name: "200 cores", cores: "200", wantOk: false},
		{name: "-1 cores", cores: "-1", wantOk: false},
		{name: "fractional 50m", cores: "50m", wantOk: false},
		{name: "fractional 99.1", cores: "99.1", wantOk: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(HygonResourceCount): resource.MustParse("1"),
						corev1.ResourceName(HygonResourceCores): resource.MustParse(tt.cores),
					},
				},
			}
			req, _ := dev.GenerateResourceRequests(ctr)
			if tt.wantOk {
				assert.Equal(t, req.Nums, int64(1))
				assert.Equal(t, req.Coresreq, tt.wantVal)
			} else {
				assert.Equal(t, req.Nums, int64(0))
			}
		})
	}
}

func Test_MutateAdmission_InvalidValues(t *testing.T) {
	InitHCUDevice(HygonConfig{ResourceMemoryName: "hygon.com/hcumem", ResourceCountName: "hygon.com/hcunum", ResourceCoreName: "hygon.com/hcucores"})
	ctr := func(limits, requests corev1.ResourceList) *corev1.Container {
		return &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits, Requests: requests}}
	}
	list := func(kv ...string) corev1.ResourceList {
		l := corev1.ResourceList{}
		for i := 0; i < len(kv); i += 2 {
			l[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
		}
		return l
	}
	tests := []struct {
		name    string
		ctr     *corev1.Container
		want    bool
		wantErr bool
	}{
		{"valid limits", ctr(list("hygon.com/hcunum", "1", "hygon.com/hcucores", "100", "hygon.com/hcumem", "1024"), nil), true, false},
		{"count only in requests", ctr(nil, list("hygon.com/hcunum", "1")), true, false},
		{"no hcu resource", ctr(list("cpu", "1"), nil), false, false},
		{"cores above 100", ctr(list("hygon.com/hcunum", "1", "hygon.com/hcucores", "101"), nil), false, true},
		{"cores wrap int64", ctr(list("hygon.com/hcunum", "1", "hygon.com/hcucores", "4294967296"), nil), false, true},
		{"negative cores", ctr(list("hygon.com/hcunum", "1", "hygon.com/hcucores", "-1"), nil), false, true},
		{"fractional cores", ctr(list("hygon.com/hcunum", "1", "hygon.com/hcucores", "50m"), nil), false, true},
		{"negative count", ctr(list("hygon.com/hcunum", "-1"), nil), false, true},
		{"fractional memory", ctr(list("hygon.com/hcunum", "1", "hygon.com/hcumem", "1500m"), nil), false, true},
		{"valid limit hides invalid request", ctr(list("hygon.com/hcunum", "1", "hygon.com/hcucores", "50"), list("hygon.com/hcucores", "150")), false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := (&HCUDevices{}).MutateAdmission(tt.ctr, &corev1.Pod{})
			assert.Equal(t, got, tt.want)
			assert.Equal(t, err != nil, tt.wantErr)
		})
	}
}

func Test_GenerateResourceRequests_UnparsableMemory(t *testing.T) {
	InitHCUDevice(HygonConfig{ResourceMemoryName: "hygon.com/hcumem", ResourceCountName: "hygon.com/hcunum", ResourceCoreName: "hygon.com/hcucores"})
	ctr := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
		"hygon.com/hcunum": resource.MustParse("1"),
		"hygon.com/hcumem": resource.MustParse("1500m"),
	}}}
	req, err := (&HCUDevices{}).GenerateResourceRequests(ctr)
	var invalid *device.ErrInvalidDeviceRequest
	assert.Assert(t, errors.As(err, &invalid))
	assert.DeepEqual(t, req, device.ContainerDeviceRequest{})
}

func TestResourcePrefix(t *testing.T) {
	prevCount, prevMem, prevCores := HygonResourceCount, HygonResourceMemory, HygonResourceCores
	prevMemoryFactor := MemoryFactor
	prevHandshake, prevRegister := HandshakeAnnos, RegisterAnnos
	prevInUse, prevNoUse := HCUInUse, HCUNoUse
	prevDefaultPrefix := defaultResourcePrefix
	prevType, prevWord := HygonHCUDevice, HygonHCUCommonWord
	prevInRequest := device.InRequestDevices[HygonHCUDevice]
	prevSupport := device.SupportDevices[HygonHCUDevice]
	prevUtilHandshake := util.HandshakeAnnos[HygonHCUDevice]
	prevConfiguredPrefix := configuredResourcePrefix
	prevSeenReq := append([]string{}, seenHygonRequestKeys...)
	prevSeenAlloc := append([]string{}, seenHygonAllocatedKeys...)
	prevAliasPrimaries := append([]string{}, hygonAliasPrimaries...)
	prevAliases := cloneAnnoAliases(device.PodDeviceAnnoAliases)
	t.Cleanup(func() {
		if HygonHCUDevice != prevType {
			delete(device.InRequestDevices, HygonHCUDevice)
			delete(device.SupportDevices, HygonHCUDevice)
			delete(util.HandshakeAnnos, HygonHCUDevice)
		}
		HygonHCUDevice, HygonHCUCommonWord = prevType, prevWord
		HygonResourceCount, HygonResourceMemory, HygonResourceCores = prevCount, prevMem, prevCores
		MemoryFactor = prevMemoryFactor
		HandshakeAnnos, RegisterAnnos = prevHandshake, prevRegister
		HCUInUse, HCUNoUse = prevInUse, prevNoUse
		defaultResourcePrefix = prevDefaultPrefix
		configuredResourcePrefix = prevConfiguredPrefix
		device.InRequestDevices[HygonHCUDevice] = prevInRequest
		device.SupportDevices[HygonHCUDevice] = prevSupport
		util.HandshakeAnnos[HygonHCUDevice] = prevUtilHandshake
		seenHygonRequestKeys = prevSeenReq
		seenHygonAllocatedKeys = prevSeenAlloc
		hygonAliasPrimaries = prevAliasPrimaries
		device.PodDeviceAnnoAliases = prevAliases
	})

	empty := HygonConfig{}
	assert.NilError(t, empty.Apply())
	assert.Equal(t, empty.ResourcePrefix, "hcu")
	assert.Equal(t, HygonHCUDevice, "HCU")
	assert.Equal(t, HygonHCUCommonWord, "HCU")
	assert.Assert(t, ModelMatchesPrefix("HCU-K100_AI"))
	assert.Assert(t, ModelMatchesPrefix("K100_AI"))
	assert.Assert(t, ModelMatchesPrefix("Z100L"))
	assert.Assert(t, !ModelMatchesPrefix("DCU-K100_AI"))
	assert.Assert(t, !ModelMatchesPrefix("NVIDIA-A100"))
	assert.Assert(t, !ModelMatchesPrefix("MLU370"))
	assert.Equal(t, empty.ResourceCountName, "hygon.com/hcunum")
	assert.Equal(t, empty.ResourceMemoryName, "hygon.com/hcumem")
	assert.Equal(t, empty.ResourceCoreName, "hygon.com/hcucores")
	assert.Equal(t, HandshakeAnnos, "hami.io/node-handshake-hcu")
	assert.Equal(t, RegisterAnnos, "hami.io/node-hcu-register")
	assert.Equal(t, HCUInUse, "hygon.com/use-hcutype")
	assert.Equal(t, HCUNoUse, "hygon.com/nouse-hcutype")
	assert.Equal(t, device.InRequestDevices[HygonHCUDevice], "hami.io/hcu-devices-to-allocate")
	assert.Equal(t, device.SupportDevices[HygonHCUDevice], "hami.io/hcu-devices-allocated")
	assert.Equal(t, util.HandshakeAnnos[HygonHCUDevice], HandshakeAnnos)

	dcu := HygonConfig{ResourcePrefix: "dcu"}
	assert.NilError(t, dcu.Apply())
	assert.Equal(t, HygonHCUDevice, "HCU")
	assert.Equal(t, HygonHCUCommonWord, "HCU")
	assert.Assert(t, ModelMatchesPrefix("DCU-K100_AI"))
	assert.Assert(t, ModelMatchesPrefix("K100_AI"))
	assert.Assert(t, !ModelMatchesPrefix("HCU-K100_AI"))
	assert.Equal(t, dcu.ResourceCountName, "hygon.com/dcunum")
	assert.Equal(t, dcu.ResourceMemoryName, "hygon.com/dcumem")
	assert.Equal(t, dcu.ResourceCoreName, "hygon.com/dcucores")
	assert.Equal(t, HandshakeAnnos, "hami.io/node-handshake-dcu")
	assert.Equal(t, RegisterAnnos, "hami.io/node-dcu-register")
	assert.Equal(t, HCUInUse, "hygon.com/use-dcutype")
	assert.Equal(t, HCUNoUse, "hygon.com/nouse-dcutype")
	assert.Equal(t, device.InRequestDevices[HygonHCUDevice], "hami.io/dcu-devices-to-allocate")
	assert.Equal(t, device.SupportDevices[HygonHCUDevice], "hami.io/dcu-devices-allocated")
	_, hasDCUDevice := device.InRequestDevices["DCU"]
	assert.Assert(t, !hasDCUDevice)
	legacy, err := device.DecodePodDevices(device.SupportDevices, map[string]string{
		"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,50:;",
	})
	assert.NilError(t, err)
	assert.Equal(t, legacy[HygonHCUDevice][0][0].UUID, "DCU-TPXS300010100401")
	assert.Equal(t, legacy[HygonHCUDevice][0][0].Usedmem, int64(1024))
	both, err := device.DecodePodDevices(device.SupportDevices, map[string]string{
		"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,2048,10:;",
		"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,50:;",
	})
	assert.NilError(t, err)
	assert.Equal(t, both[HygonHCUDevice][0][0].Usedmem, int64(2048))

	again := HygonConfig{ResourcePrefix: "hcu"}
	assert.NilError(t, again.Apply())
	assert.Equal(t, HygonHCUDevice, "HCU")
	assert.Assert(t, ModelMatchesPrefix("HCU-K100_AI"))
	assert.Assert(t, !ModelMatchesPrefix("DCU-K100_AI"))
	assert.Equal(t, device.InRequestDevices[HygonHCUDevice], "hami.io/hcu-devices-to-allocate")
	assert.Equal(t, HandshakeAnnos, "hami.io/node-handshake-hcu")
	carried, err := device.DecodePodDevices(device.SupportDevices, map[string]string{
		"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,4096,20:;",
	})
	assert.NilError(t, err)
	assert.Equal(t, carried[HygonHCUDevice][0][0].Usedmem, int64(4096))

	spaced := HygonConfig{ResourcePrefix: "  hcu  "}
	assert.NilError(t, spaced.Apply())
	assert.Equal(t, spaced.ResourcePrefix, "hcu")

	matched := HygonConfig{
		ResourcePrefix:     "dcu",
		ResourceCountName:  "hygon.com/dcunum",
		ResourceMemoryName: "hygon.com/dcumem",
		ResourceCoreName:   "hygon.com/dcucores",
	}
	assert.NilError(t, matched.Apply())

	for _, prefix := range []string{"gpu", "*cu", "dcu,hcu", "DCU", "dcu/hcu", "cu cu"} {
		bad := HygonConfig{ResourcePrefix: prefix}
		err := bad.Apply()
		assert.Assert(t, err != nil, prefix)
		assert.ErrorContains(t, err, prefix)
	}
	assert.Equal(t, HygonResourceCount, "hygon.com/dcunum")

	defaultResourcePrefix = "gpu"
	emptyBad := HygonConfig{}
	err = emptyBad.Apply()
	assert.Assert(t, err != nil)
	assert.ErrorContains(t, err, `"gpu"`)
	defaultResourcePrefix = prevDefaultPrefix

	legacyNames := HygonConfig{
		ResourcePrefix:     "dcu",
		ResourceCountName:  "hygon.com/hcunum",
		ResourceMemoryName: "hygon.com/hcumem",
		ResourceCoreName:   "hygon.com/hcucores",
	}
	assert.NilError(t, legacyNames.Apply())
	assert.Equal(t, legacyNames.ResourceCountName, "hygon.com/dcunum")
	assert.Equal(t, legacyNames.ResourceMemoryName, "hygon.com/dcumem")
	assert.Equal(t, legacyNames.ResourceCoreName, "hygon.com/dcucores")
	assert.Equal(t, HygonResourceCount, "hygon.com/dcunum")
	assert.Equal(t, device.InRequestDevices[HygonHCUDevice], "hami.io/dcu-devices-to-allocate")

	defaultResourcePrefix = "dcu"
	fromFlag := HygonConfig{}
	assert.NilError(t, fromFlag.Apply())
	assert.Equal(t, fromFlag.ResourcePrefix, "dcu")
	assert.Equal(t, fromFlag.ResourceCountName, "hygon.com/dcunum")

	conflictFS := flag.NewFlagSet("hygon-conflict", flag.ContinueOnError)
	ParseConfig(conflictFS)
	assert.NilError(t, conflictFS.Parse([]string{"-hcu-prefix=dcu", "-hcu-name=hygon.com/hcunum"}))
	conflictCfg := HygonConfig{ResourcePrefix: "dcu"}
	assert.NilError(t, conflictCfg.Apply())
	assert.Equal(t, conflictCfg.ResourcePrefix, "dcu")
	assert.Equal(t, HygonResourceCount, "hygon.com/dcunum")
	assert.Equal(t, HygonResourceMemory, "hygon.com/dcumem")
	assert.Equal(t, device.InRequestDevices[HygonHCUDevice], "hami.io/dcu-devices-to-allocate")

	nameFS := flag.NewFlagSet("hygon-yaml-name", flag.ContinueOnError)
	ParseConfig(nameFS)
	assert.NilError(t, nameFS.Parse([]string{"-hcu-prefix=dcu", "-hcu-name=hygon.com/hcunum"}))
	explicitName := HygonConfig{ResourceCountName: "example.com/count"}
	assert.NilError(t, explicitName.Apply())
	assert.Equal(t, explicitName.ResourcePrefix, "dcu")
	assert.Equal(t, HygonResourceCount, "example.com/count")
	assert.Equal(t, HygonResourceMemory, "hygon.com/dcumem")

	dev := InitHCUDevice(HygonConfig{
		ResourcePrefix:     "hcu",
		ResourceCountName:  "hygon.com/hcunum",
		ResourceMemoryName: "hygon.com/hcumem",
		ResourceCoreName:   "hygon.com/hcucores",
		MemoryFactor:       1024,
	})
	assert.Assert(t, dev != nil)
	assert.Equal(t, MemoryFactor, int64(1024))
	assert.Equal(t, HygonResourceCount, "hygon.com/hcunum")
	assert.Assert(t, InitHCUDevice(HygonConfig{ResourcePrefix: "*cu"}) == nil)
}

func cloneAnnoAliases(in map[string][]string) map[string][]string {
	out := map[string][]string{}
	for key, values := range in {
		out[key] = append([]string{}, values...)
	}
	return out
}

// A dcu device plugin registers the card as DCU-K100_AI under the dcu node
// annotation. The request type stays HCU so existing pod records are still
// found, and the card is selected because its model contains the prefix.
func TestDCURegisterAnnotationFits(t *testing.T) {
	prevCount, prevMem, prevCores := HygonResourceCount, HygonResourceMemory, HygonResourceCores
	prevMemoryFactor := MemoryFactor
	prevHandshake, prevRegister := HandshakeAnnos, RegisterAnnos
	prevInUse, prevNoUse := HCUInUse, HCUNoUse
	prevDefaultPrefix := defaultResourcePrefix
	prevConfiguredPrefix := configuredResourcePrefix
	prevInRequest := device.InRequestDevices[HygonHCUDevice]
	prevSupport := device.SupportDevices[HygonHCUDevice]
	prevUtilHandshake := util.HandshakeAnnos[HygonHCUDevice]
	prevSeenReq := append([]string{}, seenHygonRequestKeys...)
	prevSeenAlloc := append([]string{}, seenHygonAllocatedKeys...)
	prevAliasPrimaries := append([]string{}, hygonAliasPrimaries...)
	prevAliases := cloneAnnoAliases(device.PodDeviceAnnoAliases)
	t.Cleanup(func() {
		HygonResourceCount, HygonResourceMemory, HygonResourceCores = prevCount, prevMem, prevCores
		MemoryFactor = prevMemoryFactor
		HandshakeAnnos, RegisterAnnos = prevHandshake, prevRegister
		HCUInUse, HCUNoUse = prevInUse, prevNoUse
		defaultResourcePrefix = prevDefaultPrefix
		configuredResourcePrefix = prevConfiguredPrefix
		device.InRequestDevices[HygonHCUDevice] = prevInRequest
		device.SupportDevices[HygonHCUDevice] = prevSupport
		util.HandshakeAnnos[HygonHCUDevice] = prevUtilHandshake
		seenHygonRequestKeys = prevSeenReq
		seenHygonAllocatedKeys = prevSeenAlloc
		hygonAliasPrimaries = prevAliasPrimaries
		device.PodDeviceAnnoAliases = prevAliases
	})

	cfg := HygonConfig{ResourcePrefix: "dcu"}
	assert.NilError(t, cfg.Apply())
	MemoryFactor = 1
	dev := &HCUDevices{}
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "k8s-192-168-100-144",
		Annotations: map[string]string{
			RegisterAnnos: "DCU-TPXS300010100401,4,65520,100,DCU-K100_AI,0,true,0,hami:",
		},
	}}
	infos, err := dev.GetNodeDevices(node)
	assert.NilError(t, err)
	assert.Equal(t, len(infos), 1)
	assert.Equal(t, infos[0].ID, "DCU-TPXS300010100401")
	assert.Equal(t, infos[0].Type, "DCU-K100_AI")
	assert.Equal(t, infos[0].DeviceVendor, "HCU")
	assert.Assert(t, ModelMatchesPrefix(infos[0].Type))

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "dcu-pod",
		Annotations: map[string]string{
			HCUUseUUID: "DCU-TPXS300010100401",
		},
	}, Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "app",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceName(HygonResourceCount):  resource.MustParse("1"),
			corev1.ResourceName(HygonResourceMemory): resource.MustParse("1024"),
			corev1.ResourceName(HygonResourceCores):  resource.MustParse("50"),
		}},
	}}}}
	req, err := dev.GenerateResourceRequests(&pod.Spec.Containers[0])
	assert.NilError(t, err)
	assert.Equal(t, req.Type, "HCU")
	usage := &device.DeviceUsage{
		ID:        infos[0].ID,
		Index:     infos[0].Index,
		Count:     infos[0].Count,
		Totalmem:  infos[0].Devmem,
		Totalcore: infos[0].Devcore,
		Type:      infos[0].Type,
		Health:    infos[0].Health,
		Numa:      infos[0].Numa,
	}
	fit, got, reason := dev.Fit([]*device.DeviceUsage{usage}, req, pod, nil, nil)
	assert.Assert(t, fit, reason)
	assert.Equal(t, got[HygonHCUDevice][0].UUID, "DCU-TPXS300010100401")

	hcuCfg := HygonConfig{ResourcePrefix: "hcu"}
	assert.NilError(t, hcuCfg.Apply())
	fit, _, reason = dev.Fit([]*device.DeviceUsage{usage}, req, pod, nil, nil)
	assert.Assert(t, !fit)
	assert.Assert(t, strings.Contains(reason, "CardTypeMismatch"), reason)
}

// An empty inventory is a valid answer: the scheduler then drops the node's
// cached devices instead of keeping them as it does on a decode error.
func TestGetNodeDevicesEmptyInventory(t *testing.T) {
	dev := HCUDevices{}
	for _, encoded := range []string{":"} {
		got, err := dev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "node-empty",
			Annotations: map[string]string{RegisterAnnos: encoded},
		}})
		assert.NilError(t, err, "annotation %q", encoded)
		assert.Equal(t, len(got), 0)
	}
	_, err := dev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-invalid",
		Annotations: map[string]string{RegisterAnnos: "invalid"},
	}})
	assert.Assert(t, err != nil)
}

func TestHCUDevices_NodeCleanUp(t *testing.T) {
	prevClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = prevClient })
	client.KubeClient = fake.NewClientset()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "hygon-node-cleanup",
			Annotations: map[string]string{
				HandshakeAnnos: "Requesting_2026-01-01 00:00:00",
				"keep":         "yes",
			},
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	assert.NilError(t, err)

	dev := &HCUDevices{}
	assert.NilError(t, dev.NodeCleanUp(node.Name))

	got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	_, hasHandshake := got.Annotations[HandshakeAnnos]
	assert.Equal(t, hasHandshake, false)
	assert.Equal(t, got.Annotations["keep"], "yes")
}

func TestIsHygonRequest(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{input: "HCU", want: true},
		{input: "hcu", want: true},
		{input: "Hcu", want: true},
		{input: "DCU", want: false},
		{input: "NVIDIA", want: false},
		{input: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, IsHygonRequest(tt.input), tt.want)
		})
	}
}

func TestModelMatchesPrefixEdgeCases(t *testing.T) {
	prevPrefix := configuredResourcePrefix
	t.Cleanup(func() { configuredResourcePrefix = prevPrefix })

	t.Run("empty configured prefix defaults to hcu", func(t *testing.T) {
		configuredResourcePrefix = ""
		assert.Equal(t, ModelMatchesPrefix("HCU-K100"), true)
		assert.Equal(t, ModelMatchesPrefix("DCU-K100"), false)
	})

	t.Run("blank availableType returns false", func(t *testing.T) {
		configuredResourcePrefix = "hcu"
		assert.Equal(t, ModelMatchesPrefix(""), false)
		assert.Equal(t, ModelMatchesPrefix("   "), false)
	})

	t.Run("legacy unprefixed models require valid token characters", func(t *testing.T) {
		configuredResourcePrefix = "hcu"
		assert.Equal(t, ModelMatchesPrefix("K100_AI"), true)
		assert.Equal(t, ModelMatchesPrefix("Z100L"), true)
		assert.Equal(t, ModelMatchesPrefix("K100-AI"), false)
		assert.Equal(t, ModelMatchesPrefix("K100 AI"), false)
		assert.Equal(t, ModelMatchesPrefix("MLU370"), false)
		assert.Equal(t, hygonModelToken(""), false)
	})
}

func TestPodAcceptsDevice(t *testing.T) {
	prevPrefix := configuredResourcePrefix
	t.Cleanup(func() { configuredResourcePrefix = prevPrefix })
	configuredResourcePrefix = "hcu"

	dev := &HCUDevices{}
	k100 := &device.DeviceUsage{ID: "dcu-0", Type: "HCU-K100"}
	z100 := &device.DeviceUsage{ID: "dcu-1", Type: "HCU-Z100"}
	otherPrefix := &device.DeviceUsage{ID: "dcu-2", Type: "DCU-K100"}

	assert.Assert(t, dev.PodAcceptsDevice(&corev1.Pod{}, k100))
	assert.Assert(t, !dev.PodAcceptsDevice(&corev1.Pod{}, otherPrefix))
	assert.Assert(t, dev.PodAcceptsDevice(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{HCUInUse: "K100"}}}, k100))
	assert.Assert(t, !dev.PodAcceptsDevice(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{HCUInUse: "K100"}}}, z100))
	assert.Assert(t, !dev.PodAcceptsDevice(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{HCUNoUse: "K100"}}}, k100))
	assert.Assert(t, dev.PodAcceptsDevice(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{HCUUseUUID: "dcu-1"}}}, z100))
	assert.Assert(t, !dev.PodAcceptsDevice(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{HCUNoUseUUID: "dcu-0"}}}, k100))
}
