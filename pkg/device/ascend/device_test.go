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

package ascend

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v2"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestEnabled(t *testing.T) {
	previous := enableAscend
	t.Cleanup(func() { enableAscend = previous })
	fs := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	ParseConfig(fs)
	for _, value := range []string{"true", "false"} {
		if err := fs.Set("enable-ascend", value); err != nil {
			t.Fatal(err)
		}
		if Enabled() != (value == "true") {
			t.Fatalf("Enabled() does not match enable-ascend=%s", value)
		}
	}
}

func Test_InitDevices(t *testing.T) {
	tests := []struct {
		name         string
		enableAscend bool
		args         []VNPUConfig
		want         []*Devices
	}{
		{
			name:         "test with valid configuration",
			enableAscend: true,
			args: []VNPUConfig{
				{
					ChipName:           "910A",
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					AICore:             int64(30),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			},
			want: []*Devices{
				{
					config: VNPUConfig{
						ChipName:           "910A",
						CommonWord:         "Ascend910A",
						ResourceName:       "huawei.com/Ascend910A",
						ResourceMemoryName: "huawei.com/Ascend910A-memory",
						MemoryAllocatable:  int64(32768),
						MemoryCapacity:     int64(32768),
						AICore:             int64(30),
						Templates: []Template{
							{
								Name:   "vir02",
								Memory: int64(2184),
								AICore: int64(2),
							}, {
								Name:   "vir04",
								Memory: int64(4369),
								AICore: int64(4),
							}, {
								Name:   "vir08",
								Memory: int64(8738),
								AICore: int64(8),
							}, {
								Name:   "vir16",
								Memory: int64(17476),
								AICore: int64(16),
							},
						},
					},
					nodeRegisterAnno: "hami.io/node-register-Ascend910A",
					useUUIDAnno:      "hami.io/use-Ascend910A-uuid",
					noUseUUIDAnno:    "hami.io/no-use-Ascend910A-uuid",
					handshakeAnno:    "hami.io/node-handshake-Ascend910A",
				},
			},
		},
		{
			name:         "enableAscend is false",
			enableAscend: false,
			args: []VNPUConfig{
				{
					ChipName:           "910A",
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					AICore:             int64(30),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			},
			want: []*Devices{},
		},
		{
			// Multi-chip config: allAscendResourceNames must be collected from every
			// chip and shared across all returned Devices instances, so a container
			// requesting one chip's resource is recognized as an Ascend container by
			// every other chip's MutateAdmission.
			name:         "multi-chip shares allAscendResourceNames",
			enableAscend: true,
			args: []VNPUConfig{
				{
					ChipName:           "910A",
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					AICore:             int64(30),
					Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
				},
				{
					ChipName:           "910B4",
					CommonWord:         "Ascend910B4",
					ResourceName:       "huawei.com/Ascend910B4",
					ResourceMemoryName: "huawei.com/Ascend910B4-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					AICore:             int64(20),
					Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
				},
			},
			want: []*Devices{
				{config: VNPUConfig{ChipName: "910A", CommonWord: "Ascend910A", ResourceName: "huawei.com/Ascend910A", ResourceMemoryName: "huawei.com/Ascend910A-memory", MemoryAllocatable: int64(32768), MemoryCapacity: int64(32768), AICore: int64(30), Templates: []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}}}},
				{config: VNPUConfig{ChipName: "910B4", CommonWord: "Ascend910B4", ResourceName: "huawei.com/Ascend910B4", ResourceMemoryName: "huawei.com/Ascend910B4-memory", MemoryAllocatable: int64(32768), MemoryCapacity: int64(32768), AICore: int64(20), Templates: []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}}}},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			enableAscend = test.enableAscend
			devices := InitDevices(VNPUs{Configs: test.args})
			assert.Equal(t, len(devices), len(test.want), "Expected length of result to match want")
			if enableAscend {
				for k, v := range devices {
					assert.Equal(t, v, devices[k], "load ascend vnpu config %s: %v", devices[k].config.CommonWord, devices[k].config)
				}
				// Multi-chip: every Devices instance must share the full resource-name
				// list collected from all chips, so containerRequestsAnyAscendResource
				// works across sibling chips in the webhook loop.
				if len(test.args) > 1 {
					wantNames := []corev1.ResourceName{"huawei.com/Ascend910A", "huawei.com/Ascend910B4"}
					for _, d := range devices {
						assert.DeepEqual(t, d.allAscendResourceNames, wantNames)
					}
				}
				assert.Equal(t, "hami.io/Ascend910A-devices-to-allocate", device.InRequestDevices[test.args[0].CommonWord])
				assert.Equal(t, "hami.io/Ascend910A-devices-allocated", device.SupportDevices[test.args[0].CommonWord])
				if len(test.args) == 1 && len(test.want) > 0 {
					assert.Equal(t, test.want[0].handshakeAnno, util.HandshakeAnnos[test.args[0].CommonWord])
				}
			}
		})
	}
}

func Test_GetNodeDevices(t *testing.T) {
	dev := Devices{}
	tests := []struct {
		name string
		dev  Devices
		args corev1.Node
		want []*device.DeviceInfo
		err  error
	}{
		{
			name: "exist device",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-01",
					Annotations: map[string]string{
						dev.nodeRegisterAnno: "[{\"ID\":\"GPU-0\",\"Count\":4,\"Devmem\":8738,\"Devcore\":8,\"Type\":\"huawei.com/Ascend910\",\"Numa\":0,\"Health\":true}]",
					},
				},
			},
			want: []*device.DeviceInfo{
				{
					ID:      "GPU-0",
					Count:   int64(4),
					Devcore: int64(8),
					Devmem:  int64(8738),
					Type:    "huawei.com/Ascend910",
					Numa:    0,
					Health:  true,
				},
			},
			err: nil,
		},
		{
			name: "hami-core node rewrites physical Devcore to 100",
			dev:  Devices{vnpuMode: VNPUModeHamiCore},
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-hami-core",
					Annotations: map[string]string{
						dev.nodeRegisterAnno:       "[{\"ID\":\"GPU-0\",\"Count\":4,\"Devmem\":8738,\"Devcore\":20,\"Type\":\"huawei.com/Ascend910\",\"Numa\":0,\"Health\":true}]",
						VNPUNodeSelectorAnnotation: "true",
					},
				},
			},
			want: []*device.DeviceInfo{
				{
					ID:      "GPU-0",
					Count:   int64(4),
					Devcore: int64(100),
					Devmem:  int64(8738),
					Type:    "huawei.com/Ascend910",
					Numa:    0,
					Health:  true,
				},
			},
			err: nil,
		},
		{
			name: "hami-core node keeps advertised oversell Devcore",
			dev:  Devices{vnpuMode: VNPUModeHamiCore},
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-oversell",
					Annotations: map[string]string{
						dev.nodeRegisterAnno:       "[{\"ID\":\"GPU-0\",\"Count\":4,\"Devmem\":8738,\"Devcore\":150,\"Type\":\"huawei.com/Ascend910\",\"Numa\":0,\"Health\":true}]",
						VNPUNodeSelectorAnnotation: "true",
					},
				},
			},
			want: []*device.DeviceInfo{
				{
					ID:      "GPU-0",
					Count:   int64(4),
					Devcore: int64(150),
					Devmem:  int64(8738),
					Type:    "huawei.com/Ascend910",
					Numa:    0,
					Health:  true,
				},
			},
			err: nil,
		},
		{
			name: "node annotation false keeps physical Devcore",
			dev:  Devices{vnpuMode: VNPUModeHamiCore},
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-template",
					Annotations: map[string]string{
						dev.nodeRegisterAnno:       "[{\"ID\":\"GPU-0\",\"Count\":4,\"Devmem\":8738,\"Devcore\":20,\"Type\":\"huawei.com/Ascend910\",\"Numa\":0,\"Health\":true}]",
						VNPUNodeSelectorAnnotation: "false",
					},
				},
			},
			want: []*device.DeviceInfo{
				{
					ID:      "GPU-0",
					Count:   int64(4),
					Devcore: int64(20),
					Devmem:  int64(8738),
					Type:    "huawei.com/Ascend910",
					Numa:    0,
					Health:  true,
				},
			},
			err: nil,
		},
		{
			name: "no device",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-02",
					Annotations: map[string]string{
						dev.nodeRegisterAnno: "[]",
					},
				},
			},
			want: []*device.DeviceInfo{},
			err:  errors.New("no device found on node"),
		},
		{
			name: "no annotation",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-03",
				},
			},
			want: []*device.DeviceInfo{},
			err:  fmt.Errorf("annos not found"),
		},
		{
			name: "failed to unmarshal node devices",
			args: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "node-04",
					Annotations: map[string]string{
						dev.nodeRegisterAnno: "",
					},
				},
			},
			want: []*device.DeviceInfo{},
			err:  fmt.Errorf("failed to unmarshal node devices"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := test.dev
			result, err := d.GetNodeDevices(test.args)
			if (err != nil) != (test.err != nil) {
				klog.ErrorS(err, "failed to unmarshal node devices", "node", test.args.Name)
			}
			if len(result) != len(test.want) {
				t.Errorf("GetNodeDevices got %d devices, want %d", len(result), len(test.want))
				return
			}
			if err == nil && len(result) != 0 {
				for k, v := range test.want {
					assert.Equal(t, v.Index, result[k].Index)
					assert.Equal(t, v.ID, result[k].ID)
					assert.Equal(t, v.Count, result[k].Count)
					assert.Equal(t, v.Devcore, result[k].Devcore)
					assert.Equal(t, v.Devmem, result[k].Devmem)
					assert.Equal(t, v.Type, result[k].Type)
					assert.Equal(t, v.Numa, result[k].Numa)
					assert.Equal(t, v.Health, result[k].Health)
				}
			}
		})
	}
}

func Test_PatchAnnotations(t *testing.T) {
	dev := Devices{
		config: VNPUConfig{
			CommonWord:     "Ascend910A",
			MemoryCapacity: int64(1024),
			Templates: []Template{
				{
					Name:   "vir02",
					Memory: int64(2184),
					AICore: int64(2),
				}, {
					Name:   "vir04",
					Memory: int64(4369),
					AICore: int64(4),
				}, {
					Name:   "vir08",
					Memory: int64(8738),
					AICore: int64(8),
				}, {
					Name:   "vir16",
					Memory: int64(17476),
					AICore: int64(16),
				},
			},
		},
	}
	tests := []struct {
		name string
		args struct {
			annoinput map[string]string
			pd        device.PodDevices
		}
		want map[string]string
	}{
		{
			name: "exist device",
			args: struct {
				annoinput map[string]string
				pd        device.PodDevices
			}{
				annoinput: map[string]string{},
				pd: device.PodDevices{
					dev.config.CommonWord: device.PodSingleDevice{
						[]device.ContainerDevice{
							{
								Idx:       0,
								UUID:      "device-0",
								Type:      "Ascend",
								Usedcores: 1,
								Usedmem:   8738,
							},
						},
					},
				},
			},
			want: map[string]string{
				device.InRequestDevices[dev.config.CommonWord]: "device-0,Ascend,8738,1:;",
				device.SupportDevices[dev.config.CommonWord]:   "device-0,Ascend,8738,1:;",
				"predicate-time":        strconv.FormatInt(time.Now().Unix(), 10),
				"huawei.com/Ascend910A": "[{\"UUID\":\"device-0\",\"temp\":\"vir08\",\"memory\":8738,\"core\":1}]",
			},
		},
		{
			name: "no device",
			args: struct {
				annoinput map[string]string
				pd        device.PodDevices
			}{
				annoinput: map[string]string{},
				pd:        device.PodDevices{},
			},
			want: map[string]string{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := dev.PatchAnnotations(&corev1.Pod{}, &test.args.annoinput, test.args.pd)

			assert.Equal(t, len(test.want), len(result), "Expected length of result to match want")
			for k, v := range test.want {
				assert.Equal(t, v, result[k], "pod add annotation key [%s], values is [%s]", k, result[k])
			}
		})
	}
}

func Test_PatchAnnotations_VNPUCoreMode(t *testing.T) {
	dev := Devices{
		config: VNPUConfig{
			CommonWord:     "Ascend910B3",
			ResourceName:   "huawei.com/Ascend910B3",
			MemoryCapacity: 32768,
			Templates: []Template{
				{Name: "vir08", Memory: 8738, AICore: 8},
			},
		},
	}

	tests := []struct {
		name     string
		pod      *corev1.Pod
		pd       device.PodDevices
		wantTemp bool
	}{
		{
			name: "vNPU-mode patch: check json contains cores and memory instead of template",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"huawei.com/vnpu-mode": "hami-core",
					},
				},
			},
			pd: device.PodDevices{
				"Ascend910B3": device.PodSingleDevice{
					[]device.ContainerDevice{
						{
							Idx:       0,
							UUID:      "ascend-uuid-1",
							Type:      "Ascend",
							Usedcores: 5,
							Usedmem:   8192,
						},
					},
				},
			},
		},
		{
			name: "vNPU-mode template: keep template field",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						VNPUModeAnnotation: VNPUModeTemplate,
					},
				},
			},
			pd: device.PodDevices{
				"Ascend910B3": device.PodSingleDevice{
					[]device.ContainerDevice{
						{
							Idx:       0,
							UUID:      "ascend-uuid-1",
							Type:      "Ascend",
							Usedcores: 5,
							Usedmem:   8192,
						},
					},
				},
			},
			wantTemp: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			annoInput := make(map[string]string)
			result := dev.PatchAnnotations(test.pod, &annoInput, test.pd)

			val, ok := result["huawei.com/Ascend910B3"]
			assert.Assert(t, ok)
			assert.Assert(t, strings.Contains(val, "\"core\":5"))
			assert.Assert(t, strings.Contains(val, "\"memory\":8192"))
			if test.wantTemp {
				assert.Assert(t, strings.Contains(val, "\"temp\":\"vir08\""), "template mode should encode temp, got %s", val)
			} else {
				assert.Assert(t, !strings.Contains(val, "\"temp\""))
			}
		})
	}
}

func Test_PatchAnnotations_ZeroCore(t *testing.T) {
	dev := Devices{
		config: VNPUConfig{
			CommonWord:     "Ascend910A",
			MemoryCapacity: int64(32768),
			Templates: []Template{
				{
					Name:   "vir02",
					Memory: int64(2184),
					AICore: int64(2),
				}, {
					Name:   "vir04",
					Memory: int64(4369),
					AICore: int64(4),
				}, {
					Name:   "vir08",
					Memory: int64(8738),
					AICore: int64(8),
				}, {
					Name:   "vir16",
					Memory: int64(17476),
					AICore: int64(16),
				},
			},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{},
		},
	}
	pd := device.PodDevices{
		"Ascend910A": device.PodSingleDevice{
			[]device.ContainerDevice{
				{
					Idx:       0,
					UUID:      "device-zero-core",
					Type:      "Ascend",
					Usedcores: 0,
					Usedmem:   8738,
				},
			},
		},
	}

	annoInput := make(map[string]string)
	result := dev.PatchAnnotations(pod, &annoInput, pd)

	val, ok := result["huawei.com/Ascend910A"]
	assert.Assert(t, ok)
	assert.Assert(t, strings.Contains(val, "\"memory\":8738"))
	assert.Assert(t, strings.Contains(val, "\"temp\":\"vir08\""))
	assert.Assert(t, !strings.Contains(val, "\"core\""))
}

func Test_checkType(t *testing.T) {
	dev := Devices{
		config: VNPUConfig{
			CommonWord: "Ascend910A",
		},
	}
	tests := []struct {
		name string
		args struct {
			annos map[string]string
			d     device.DeviceUsage
			n     device.ContainerDeviceRequest
		}
		want bool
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
					Type: "Ascend910A",
				},
			},
			want: true,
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
					Type: "Ascend910B",
				},
			},
			want: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, result, _ := dev.checkType(test.args.annos, test.args.d, test.args.n)
			assert.Equal(t, result, test.want)
		})
	}
}

func Test_CheckHealth(t *testing.T) {
	const (
		commonWord   = "Ascend910"
		resourceName = "huawei.com/Ascend910"
	)
	dev := Devices{
		config:           VNPUConfig{CommonWord: commonWord, ResourceName: resourceName},
		nodeRegisterAnno: "hami.io/node-register-" + commonWord,
	}

	node := func(name string, allocatable int64, registerAnno string) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}},
			Status:     corev1.NodeStatus{Allocatable: corev1.ResourceList{}},
		}
		if allocatable > 0 {
			n.Status.Allocatable[resourceName] = *resource.NewQuantity(allocatable, resource.DecimalSI)
		}
		if registerAnno != "" {
			n.Annotations[dev.nodeRegisterAnno] = registerAnno
		}
		return n
	}

	t.Run("no allocatable is unhealthy", func(t *testing.T) {
		healthy, needUpdate := dev.CheckHealth(commonWord, node("npu-absent", 0, "anno"))
		assert.Equal(t, healthy, false)
		assert.Equal(t, needUpdate, false)
	})

	t.Run("allocatable present registers then stays cached", func(t *testing.T) {
		n := node("npu-present", 8, "anno-v1")
		healthy, needUpdate := dev.CheckHealth(commonWord, n)
		assert.Equal(t, healthy, true)
		assert.Equal(t, needUpdate, true)

		healthy, needUpdate = dev.CheckHealth(commonWord, n)
		assert.Equal(t, healthy, true)
		assert.Equal(t, needUpdate, false)

		healthy, needUpdate = dev.CheckHealth(commonWord, node("npu-present", 8, "anno-v2"))
		assert.Equal(t, healthy, true)
		assert.Equal(t, needUpdate, true)
	})
}

func Test_MutateAdmission(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			ctr corev1.Container
			pod corev1.Pod
		}
		want bool
	}{
		{
			name: "no set to resources limits",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{},
					},
				},
				pod: corev1.Pod{},
			},
			want: false,
		},
		{
			name: "resourcename and resourcememoryname set to resources limits",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910A":        resource.MustParse("2"),
							"huawei.com/Ascend910A-memory": resource.MustParse("8738"),
						},
					},
				},
				pod: corev1.Pod{},
			},
			want: true,
		},
		{
			name: "resourcememoryname above capacity is deferred until node filtering",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910A":        resource.MustParse("2"),
							"huawei.com/Ascend910A-memory": resource.MustParse("40000"),
						},
					},
				},
				pod: corev1.Pod{},
			},
			want: true,
		},
		{
			name: "resourcememoryname not within the template scope，but smaller than MemoryCapacity",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910A":        resource.MustParse("1"),
							"huawei.com/Ascend910A-memory": resource.MustParse("20000"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910A-memory": resource.MustParse("20000"),
						},
					},
				},
				pod: corev1.Pod{},
			},
			want: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := Devices{
				config: VNPUConfig{
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			}
			result, _ := dev.MutateAdmission(&test.args.ctr, &test.args.pod)

			if result != test.want {
				t.Fatalf("exec MutateAdmission method expect return is %+v, but got is %+v", test.want, result)
			}

		})
	}
}

func Test_MutateAdmission_NilRequests(t *testing.T) {
	// Regression test: a pod that declares only limits (no requests block)
	// must not panic when MutateAdmission writes the trimmed memory request.
	tests := []struct {
		name       string
		ctr        corev1.Container
		wantMemory string
	}{
		{
			name: "memory limit set, requests block absent",
			ctr: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910A":        resource.MustParse("1"),
						"huawei.com/Ascend910A-memory": resource.MustParse("8738"),
					},
				},
			},
			wantMemory: "8738",
		},
		{
			name: "count only, no memory limit, requests block absent",
			ctr: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910A": resource.MustParse("1"),
					},
				},
			},
			wantMemory: "32768", // defaults to whole-card MemoryAllocatable
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := Devices{
				config: VNPUConfig{
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			}
			pod := corev1.Pod{}
			result, err := dev.MutateAdmission(&test.ctr, &pod)
			if err != nil {
				t.Fatalf("exec MutateAdmission method expect no error, but got %v", err)
			}
			if !result {
				t.Fatalf("exec MutateAdmission method expect return is true, but got is false")
			}
			got, ok := test.ctr.Resources.Requests[corev1.ResourceName("huawei.com/Ascend910A-memory")]
			if !ok {
				t.Fatalf("expect memory request to be set, but it is absent")
			}
			if got.String() != test.wantMemory {
				t.Fatalf("expect memory request %s, but got %s", test.wantMemory, got.String())
			}
		})
	}
}

func Test_MutateAdmission_EmptyResourceMemoryName(t *testing.T) {
	dev := Devices{
		config: VNPUConfig{
			ChipName:           "Ascend910A",
			CommonWord:         "Ascend910A",
			ResourceName:       "huawei.com/Ascend910A",
			ResourceMemoryName: "",
			MemoryCapacity:     0,
			MemoryAllocatable:  0,
		},
	}
	ctr := corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"huawei.com/Ascend910A": resource.MustParse("1"),
			},
		},
	}
	pod := corev1.Pod{}
	result, err := dev.MutateAdmission(&ctr, &pod)
	if err != nil {
		t.Fatalf("MutateAdmission returned unexpected error: %v", err)
	}
	if !result {
		t.Fatalf("MutateAdmission expected true, got false")
	}
	if _, ok := ctr.Resources.Limits[corev1.ResourceName("")]; ok {
		t.Fatalf("MutateAdmission should not inject empty resource name into Limits")
	}
	if _, ok := ctr.Resources.Requests[corev1.ResourceName("")]; ok {
		t.Fatalf("MutateAdmission should not inject empty resource name into Requests")
	}
}

func Test_MutateAdmission_RuntimeClassName(t *testing.T) {
	userClass := "user-runtime"
	tests := []struct {
		name      string
		chip      string
		superPod  bool
		count     string
		userClass *string
		want      *string
	}{
		{name: "set for one NPU", chip: "Ascend910A", count: "1", want: new("ascend")},
		{name: "set for a 910C request rounded up to a module", chip: Ascend910CType, superPod: true, count: "1", want: new("ascend")},
		{name: "kept when the user set one", chip: "Ascend910A", count: "1", userClass: &userClass, want: &userClass},
		{name: "untouched for a zero NPU count", chip: "Ascend910A", count: "0"},
		{name: "untouched for a zero 910C count", chip: Ascend910CType, superPod: true, count: "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resourceName := corev1.ResourceName("huawei.com/" + tt.chip)
			dev := Devices{
				config: VNPUConfig{
					ChipName:           tt.chip,
					CommonWord:         tt.chip,
					ResourceName:       string(resourceName),
					ResourceMemoryName: string(resourceName) + "-memory",
					MemoryAllocatable:  32768,
					MemoryCapacity:     32768,
					SuperPod:           tt.superPod,
				},
				runtimeClassName: "ascend",
			}
			ctr := corev1.Container{Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{resourceName: resource.MustParse(tt.count)},
			}}
			pod := corev1.Pod{Spec: corev1.PodSpec{RuntimeClassName: tt.userClass}}
			if _, err := dev.MutateAdmission(&ctr, &pod); err != nil {
				t.Fatalf("MutateAdmission returned unexpected error: %v", err)
			}
			got := pod.Spec.RuntimeClassName
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Fatalf("runtimeClassName = %v, want %v", ptrString(got), ptrString(tt.want))
			}
		})
	}
}

func Test_MutateAdmission_ZeroCountLeavesPodAlone(t *testing.T) {
	const (
		count  = corev1.ResourceName("huawei.com/Ascend910A")
		memory = corev1.ResourceName("huawei.com/Ascend910A-memory")
		core   = corev1.ResourceName("huawei.com/Ascend910A-core")
	)
	tests := []struct {
		name        string
		limits      corev1.ResourceList
		requests    corev1.ResourceList
		annotations map[string]string
	}{
		{name: "count only", limits: corev1.ResourceList{count: resource.MustParse("0")}},
		{name: "with core", limits: corev1.ResourceList{count: resource.MustParse("0"), core: resource.MustParse("20")}},
		{
			name:        "with template memory",
			limits:      corev1.ResourceList{count: resource.MustParse("0"), memory: resource.MustParse("99999")},
			annotations: map[string]string{VNPUModeAnnotation: VNPUModeTemplate},
		},
		{
			name:     "with memory in limits and requests",
			limits:   corev1.ResourceList{count: resource.MustParse("0"), memory: resource.MustParse("3000")},
			requests: corev1.ResourceList{count: resource.MustParse("0"), memory: resource.MustParse("3000")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := Devices{
				config: VNPUConfig{
					ChipName:           "Ascend910A",
					CommonWord:         "Ascend910A",
					ResourceName:       string(count),
					ResourceMemoryName: string(memory),
					ResourceCoreName:   string(core),
					MemoryAllocatable:  32768,
					MemoryCapacity:     32768,
					Templates: []Template{
						{Name: "vir02", Memory: 2184, AICore: 2},
						{Name: "vir04", Memory: 4369, AICore: 4},
					},
				},
				runtimeClassName: "ascend",
			}
			ctr := corev1.Container{Resources: corev1.ResourceRequirements{
				Limits: tt.limits.DeepCopy(), Requests: tt.requests.DeepCopy(),
			}}
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: maps.Clone(tt.annotations)}}
			found, err := dev.MutateAdmission(&ctr, &pod)
			if err != nil {
				t.Fatalf("MutateAdmission returned unexpected error: %v", err)
			}
			if !found {
				t.Fatal("MutateAdmission = false, want a zero count to route the pod like other backends")
			}
			assert.DeepEqual(t, ctr.Resources.Limits, tt.limits)
			assert.DeepEqual(t, ctr.Resources.Requests, tt.requests)
			assert.DeepEqual(t, pod.Annotations, tt.annotations)
			if pod.Spec.RuntimeClassName != nil {
				t.Fatalf("runtimeClassName = %q, want it left unset", *pod.Spec.RuntimeClassName)
			}
		})
	}
}

func ptrString(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func Test_MutateAdmission_OverwriteEnvDoesNotOverrideAscendContainer(t *testing.T) {
	// Regression: a container that requests an Ascend resource (here Ascend910B4) must
	// NOT get an empty ASCEND_VISIBLE_DEVICES injected by a sibling chip's
	// MutateAdmission. Previously each chip injected an empty value per-chip when
	// !ok, and the empty pod-spec env overrode the real value injected later by the
	// device plugin, so ascend-docker-runtime saw an empty value and skipped device
	// mounting.
	allResNames := []corev1.ResourceName{
		"huawei.com/Ascend910A",
		"huawei.com/Ascend910B4",
	}
	dev := Devices{
		config: VNPUConfig{
			ResourceName:       "huawei.com/Ascend910A",
			ResourceMemoryName: "huawei.com/Ascend910A-memory",
			MemoryAllocatable:  int64(32768),
			MemoryCapacity:     int64(32768),
			Templates: []Template{
				{Name: "vir08", Memory: int64(8738), AICore: int64(8)},
			},
		},
		overwriteEnv:           true,
		allAscendResourceNames: allResNames,
	}
	ctr := corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"huawei.com/Ascend910B4":        resource.MustParse("1"),
				"huawei.com/Ascend910B4-memory": resource.MustParse("8192"),
			},
		},
	}
	got, err := dev.MutateAdmission(&ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, got, false) // 910A device: container did not request 910A
	for _, e := range ctr.Env {
		if e.Name == "ASCEND_VISIBLE_DEVICES" {
			t.Fatalf("expected no ASCEND_VISIBLE_DEVICES env injected for ascend container, got %q", e.Value)
		}
	}
}

func Test_MutateAdmission_OverwriteEnvInjectsEmptyForNonAscendContainer(t *testing.T) {
	// A container that requests NO Ascend resource should get exactly one empty
	// ASCEND_VISIBLE_DEVICES injected (to clear image-baked values), even when
	// multiple chips' MutateAdmission run in the webhook device loop.
	allResNames := []corev1.ResourceName{
		"huawei.com/Ascend910A",
		"huawei.com/Ascend910B4",
	}
	mkDev := func(resourceName string) *Devices {
		return &Devices{
			config: VNPUConfig{
				ResourceName:       resourceName,
				ResourceMemoryName: resourceName + "-memory",
				MemoryAllocatable:  int64(32768),
				MemoryCapacity:     int64(32768),
				Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
			},
			overwriteEnv:           true,
			allAscendResourceNames: allResNames,
		}
	}
	ctr := corev1.Container{
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{}},
		Env: []corev1.EnvVar{
			{Name: "ASCEND_VISIBLE_DEVICES", Value: "2"}, // image-baked leak
		},
	}
	// Simulate the webhook device loop: every chip's MutateAdmission runs.
	for _, name := range allResNames {
		_, err := mkDev(string(name)).MutateAdmission(&ctr, &corev1.Pod{})
		assert.NilError(t, err)
	}
	emptyCount := 0
	for _, e := range ctr.Env {
		if e.Name == "ASCEND_VISIBLE_DEVICES" && e.Value == "" {
			emptyCount++
		}
	}
	assert.Equal(t, emptyCount, 1, "expected exactly one empty ASCEND_VISIBLE_DEVICES")
}

// A container that asks for 0 NPUs runs beside one that asks for some, under the
// pod's Ascend runtime class, so it has to be hidden from the NPUs as well.
func Test_MutateAdmission_OverwriteEnvHidesNPUsFromZeroCountContainer(t *testing.T) {
	allResNames := []corev1.ResourceName{
		"huawei.com/Ascend910A",
		"huawei.com/Ascend910B4",
	}
	mkDev := func(resourceName string) *Devices {
		return &Devices{
			config: VNPUConfig{
				ResourceName:       resourceName,
				ResourceMemoryName: resourceName + "-memory",
				MemoryAllocatable:  int64(32768),
				MemoryCapacity:     int64(32768),
				Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
			},
			overwriteEnv:           true,
			allAscendResourceNames: allResNames,
		}
	}
	for _, tc := range []struct {
		name      string
		annos     map[string]string
		wantEmpty int
	}{
		{name: "overwrite env on", wantEmpty: 1},
		{name: "turned off for the pod", annos: map[string]string{util.OverwriteEnvAnnotationKey: "false"}, wantEmpty: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctr := corev1.Container{
				Name: "zero",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"huawei.com/Ascend910A": resource.MustParse("0"),
				}},
				Env: []corev1.EnvVar{
					{Name: "ASCEND_VISIBLE_DEVICES", Value: "2"}, // image-baked leak
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: tc.annos}}
			for _, name := range allResNames {
				_, err := mkDev(string(name)).MutateAdmission(&ctr, pod)
				assert.NilError(t, err)
			}
			emptyCount := 0
			for _, e := range ctr.Env {
				if e.Name == "ASCEND_VISIBLE_DEVICES" && e.Value == "" {
					emptyCount++
				}
			}
			assert.Equal(t, emptyCount, tc.wantEmpty, "empty ASCEND_VISIBLE_DEVICES entries")
			assert.Equal(t, lastEnvValueEquals(ctr.Env, "ASCEND_VISIBLE_DEVICES", ""), tc.wantEmpty == 1)
		})
	}
}

// A container may ask for 0 NPUs of one chip and some of another. The
// device plugin of the other chip serves its NPUs through the same
// ASCEND_VISIBLE_DEVICES, so the chip asked for 0 must not empty it.
func Test_MutateAdmission_ZeroCountKeepsNPUsOfAnotherChip(t *testing.T) {
	allResNames := []corev1.ResourceName{
		"huawei.com/Ascend910A",
		"huawei.com/Ascend910B4",
	}
	dev := &Devices{
		config: VNPUConfig{
			ResourceName:       "huawei.com/Ascend910A",
			ResourceMemoryName: "huawei.com/Ascend910A-memory",
			MemoryAllocatable:  int64(32768),
			MemoryCapacity:     int64(32768),
			Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
		},
		overwriteEnv:           true,
		allAscendResourceNames: allResNames,
	}
	ctr := corev1.Container{
		Name: "mixed",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"huawei.com/Ascend910A":  resource.MustParse("0"),
			"huawei.com/Ascend910B4": resource.MustParse("1"),
		}},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}
	_, err := dev.MutateAdmission(&ctr, pod)
	assert.NilError(t, err)
	for _, e := range ctr.Env {
		assert.Assert(t, e.Name != "ASCEND_VISIBLE_DEVICES", "the 910B4 NPU must stay visible, got %+v", ctr.Env)
	}
}

func Test_MutateAdmission_OverwriteEnvLastWinsInjectsAfterRealValue(t *testing.T) {
	// Regression: kubelet dedupes same-name env vars last-wins, so an empty
	// ASCEND_VISIBLE_DEVICES earlier in the list does NOT hide a real value that
	// comes after it (["", "2"] resolves to "2"). The guard must check the LAST
	// same-name entry and still inject, so the container ends up seeing "".
	allResNames := []corev1.ResourceName{
		"huawei.com/Ascend910A",
		"huawei.com/Ascend910B4",
	}
	dev := &Devices{
		config: VNPUConfig{
			ResourceName:       "huawei.com/Ascend910A",
			ResourceMemoryName: "huawei.com/Ascend910A-memory",
			MemoryAllocatable:  int64(32768),
			MemoryCapacity:     int64(32768),
			Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
		},
		overwriteEnv:           true,
		allAscendResourceNames: allResNames,
	}
	ctr := corev1.Container{
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{}},
		Env: []corev1.EnvVar{
			{Name: "ASCEND_VISIBLE_DEVICES", Value: ""},  // e.g. injected by another webhook
			{Name: "ASCEND_VISIBLE_DEVICES", Value: "2"}, // real value after the empty one
		},
	}
	got, err := dev.MutateAdmission(&ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, got, false)
	last := ctr.Env[len(ctr.Env)-1]
	assert.Equal(t, last.Name, "ASCEND_VISIBLE_DEVICES")
	assert.Equal(t, last.Value, "", "expected an empty value injected after the real one")
	assert.Assert(t, last.ValueFrom == nil, "injected entry must be a literal")
}

func Test_MutateAdmission_OverwriteEnvIgnoresValueFromEntry(t *testing.T) {
	// An ASCEND_VISIBLE_DEVICES populated via ValueFrom must NOT be treated as an
	// existing empty literal value: hasEnvWithValue skips ValueFrom entries so the
	// safety injection still runs for a non-Ascend container.
	allResNames := []corev1.ResourceName{
		"huawei.com/Ascend910A",
		"huawei.com/Ascend910B4",
	}
	dev := &Devices{
		config: VNPUConfig{
			ResourceName:       "huawei.com/Ascend910A",
			ResourceMemoryName: "huawei.com/Ascend910A-memory",
			MemoryAllocatable:  int64(32768),
			MemoryCapacity:     int64(32768),
			Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
		},
		overwriteEnv:           true,
		allAscendResourceNames: allResNames,
	}
	ctr := corev1.Container{
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{}},
		Env: []corev1.EnvVar{
			{Name: "ASCEND_VISIBLE_DEVICES", ValueFrom: &corev1.EnvVarSource{
				ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "cm"},
					Key:                  "devices",
				},
			}},
		},
	}
	got, err := dev.MutateAdmission(&ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, got, false)
	// The ValueFrom entry must not block injection: an empty literal entry should be appended.
	foundEmpty := false
	for _, e := range ctr.Env {
		if e.Name == "ASCEND_VISIBLE_DEVICES" && e.Value == "" && e.ValueFrom == nil {
			foundEmpty = true
			break
		}
	}
	assert.Assert(t, foundEmpty, "expected an empty literal ASCEND_VISIBLE_DEVICES to be injected despite the ValueFrom entry")
}

// hasInjectedEmptyAVD reports whether ctr.Env contains a literal empty
// ASCEND_VISIBLE_DEVICES entry (the clearing injection).
func hasInjectedEmptyAVD(env []corev1.EnvVar) bool {
	for _, e := range env {
		if e.Name == "ASCEND_VISIBLE_DEVICES" && e.ValueFrom == nil && e.Value == "" {
			return true
		}
	}
	return false
}

// Test_MutateAdmission_OverwriteEnvOptOut covers the universal opt-out annotation
// (hami.io/overwrite-env pod-level + hami.io/overwrite-env-containers JSON container-level)
// resolved via util.OverwriteEnvDecision, with the backend's dev.overwriteEnv
// as the Unset fallback. The three-state decision: On forces injection, Off skips,
// Unset falls back to config. Container-level overrides pod-level (both directions).
func Test_MutateAdmission_OverwriteEnvOptOut(t *testing.T) {
	allResNames := []corev1.ResourceName{
		"huawei.com/Ascend910A",
		"huawei.com/Ascend910B4",
	}
	mkDev := func(overwriteEnv bool) *Devices {
		return &Devices{
			config: VNPUConfig{
				ResourceName:       "huawei.com/Ascend910A",
				ResourceMemoryName: "huawei.com/Ascend910A-memory",
				MemoryAllocatable:  int64(32768),
				MemoryCapacity:     int64(32768),
				Templates:          []Template{{Name: "vir08", Memory: int64(8738), AICore: int64(8)}},
			},
			overwriteEnv:           overwriteEnv,
			allAscendResourceNames: allResNames,
		}
	}
	mkPod := func(ann map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: ann}}
	}
	// nonAscendCtr requests no Ascend resource → eligible for the clearing injection.
	nonAscendCtr := func() corev1.Container {
		return corev1.Container{
			Name:      "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{}},
		}
	}

	type tc struct {
		name        string
		configOn    bool // dev.overwriteEnv
		annotations map[string]string
		wantInject  bool
	}
	cases := []tc{
		// Unset (no annotations) → fall back to config.
		{name: "unset config true injects", configOn: true, wantInject: true},
		{name: "unset config false skips", configOn: false, wantInject: false},
		// Pod-level annotation forces the decision regardless of config.
		{name: "pod false skips despite config true", configOn: true, annotations: map[string]string{"hami.io/overwrite-env": "false"}, wantInject: false},
		{name: "pod true injects despite config false", configOn: false, annotations: map[string]string{"hami.io/overwrite-env": "true"}, wantInject: true},
		// Container-level overrides pod-level (both directions).
		{name: "container false overrides pod true", configOn: true, annotations: map[string]string{"hami.io/overwrite-env": "true", "hami.io/overwrite-env-containers": `{"main":"false"}`}, wantInject: false},
		{name: "container true reverse-overrides pod false", configOn: true, annotations: map[string]string{"hami.io/overwrite-env": "false", "hami.io/overwrite-env-containers": `{"main":"true"}`}, wantInject: true},
		// Invalid annotation value is treated as absent → falls back to lower layer.
		{name: "invalid pod value falls back to config true", configOn: true, annotations: map[string]string{"hami.io/overwrite-env": "yes"}, wantInject: true},
		{name: "invalid container value falls back to pod false", configOn: true, annotations: map[string]string{"hami.io/overwrite-env": "false", "hami.io/overwrite-env-containers": `{"main":"maybe"}`}, wantInject: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dev := mkDev(c.configOn)
			ctr := nonAscendCtr()
			_, err := dev.MutateAdmission(&ctr, mkPod(c.annotations))
			assert.NilError(t, err)
			assert.Equal(t, hasInjectedEmptyAVD(ctr.Env), c.wantInject)
		})
	}

	// Ascend container opt-out is a no-op: a container requesting an Ascend resource
	// never enters the injection branch, so opt-out annotations have no effect.
	t.Run("ascend container opt-out is no-op regardless of annotation", func(t *testing.T) {
		dev := mkDev(true)
		ctr := corev1.Container{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"huawei.com/Ascend910B4": resource.MustParse("1"),
			}},
		}
		// 910A device sees !ok for a 910B4 container; opt-out true would force inject
		// for a non-ascend container, but an ascend container must be left untouched.
		_, err := dev.MutateAdmission(&ctr, mkPod(map[string]string{"hami.io/overwrite-env": "true"}))
		assert.NilError(t, err)
		assert.Equal(t, hasInjectedEmptyAVD(ctr.Env), false, "ascend container must not be injected even with opt-out true")
	})

	// Requests-only (no Limits) Ascend container is still recognized as an Ascend
	// container and must not be injected (containerRequestsAnyAscendResource checks
	// both Limits and Requests).
	t.Run("requests-only ascend container is not injected", func(t *testing.T) {
		dev := mkDev(true)
		ctr := corev1.Container{
			Name: "main",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					"huawei.com/Ascend910B4": resource.MustParse("1"),
				},
			},
		}
		_, err := dev.MutateAdmission(&ctr, mkPod(nil))
		assert.NilError(t, err)
		assert.Equal(t, hasInjectedEmptyAVD(ctr.Env), false, "requests-only ascend container must not be injected")
	})
}

func Test_MutateAdmission910C(t *testing.T) {
	tests := []struct {
		name   string
		devCfg VNPUConfig
		args   struct {
			ctr corev1.Container
			pod corev1.Pod
		}
		want      bool
		wantErr   bool
		wantCount int64
	}{
		{
			name: "910C: request 1 → auto adjust to 2",
			devCfg: VNPUConfig{
				CommonWord:        "Ascend910C",
				ResourceName:      "huawei.com/Ascend910C",
				MemoryAllocatable: 65536,
				MemoryCapacity:    65536,
				SuperPod:          true,
			},
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910C": resource.MustParse("1"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910C": resource.MustParse("1"),
						},
					},
				},
				pod: corev1.Pod{},
			},
			want:      true,
			wantCount: 2,
		},
		{
			name: "910C: request 3 → reject (odd number)",
			devCfg: VNPUConfig{
				CommonWord:        "Ascend910C",
				ResourceName:      "huawei.com/Ascend910C",
				MemoryAllocatable: 65536,
				MemoryCapacity:    65536,
				SuperPod:          true,
			},
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910C": resource.MustParse("3"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910C": resource.MustParse("3"),
						},
					},
				},
				pod: corev1.Pod{},
			},
			want:    false,
			wantErr: true,
		},
		{
			name: "910C: request 4 → valid even number",
			devCfg: VNPUConfig{
				CommonWord:        "Ascend910C",
				ResourceName:      "huawei.com/Ascend910C",
				MemoryAllocatable: 65536,
				MemoryCapacity:    65536,
				SuperPod:          true,
			},
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910C": resource.MustParse("4"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910C": resource.MustParse("4"),
						},
					},
				},
				pod: corev1.Pod{},
			},
			want:      true,
			wantCount: 4,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := Devices{config: test.devCfg}
			result, err := dev.MutateAdmission(&test.args.ctr, &test.args.pod)

			if result != test.want {
				t.Errorf("expected return bool: %v, got: %v", test.want, result)
			}

			if test.wantErr {
				assert.Assert(t, err != nil, "expected error but got nil")
			} else {
				assert.NilError(t, err)
			}

			if test.wantCount > 0 {
				limitQty := test.args.ctr.Resources.Limits[corev1.ResourceName(test.devCfg.ResourceName)]
				gotCount, ok := limitQty.AsInt64()
				assert.Assert(t, ok, "limit quantity should be convertible to int64")
				assert.Equal(t, gotCount, test.wantCount, "device count should be adjusted")

				if reqQty, exists := test.args.ctr.Resources.Requests[corev1.ResourceName(test.devCfg.ResourceName)]; exists {
					reqVal, ok := reqQty.AsInt64()
					assert.Assert(t, ok, "request quantity should be convertible to int64")
					assert.Equal(t, reqVal, test.wantCount, "requests should also be adjusted")
				}
			}
		})
	}
}

func Test_MutateAdmission910C_VNPUSplit(t *testing.T) {
	devCfg := VNPUConfig{
		CommonWord:         "Ascend910C",
		ResourceName:       "huawei.com/Ascend910C",
		ResourceMemoryName: "huawei.com/Ascend910C-memory",
		MemoryAllocatable:  65536,
		MemoryCapacity:     65536,
		Templates: []Template{
			{Name: "vir05_1c_16g", Memory: 16384, AICore: 5, AICPU: 1},
			{Name: "vir10_3c_32g", Memory: 32768, AICore: 10, AICPU: 3},
		},
	}

	t.Run("request 1 + vNPU memory slice is not rounded up", func(t *testing.T) {
		ctr := corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"huawei.com/Ascend910C":        resource.MustParse("1"),
					"huawei.com/Ascend910C-memory": resource.MustParse("16384"),
				},
				Requests: corev1.ResourceList{
					"huawei.com/Ascend910C": resource.MustParse("1"),
				},
			},
		}
		dev := Devices{config: devCfg}
		result, err := dev.MutateAdmission(&ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Assert(t, result)

		npuQty := ctr.Resources.Limits["huawei.com/Ascend910C"]
		gotNPU, _ := npuQty.AsInt64()
		assert.Equal(t, gotNPU, int64(1), "vNPU request must stay at 1, not be rounded up to 2")

		memQty := ctr.Resources.Limits["huawei.com/Ascend910C-memory"]
		gotMem, _ := memQty.AsInt64()
		assert.Equal(t, gotMem, int64(16384), "memory should map to the vir05_1c_16g template")
	})

	t.Run("odd NPU count is allowed when the card is split", func(t *testing.T) {
		ctr := corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"huawei.com/Ascend910C": resource.MustParse("3"),
				},
				Requests: corev1.ResourceList{
					"huawei.com/Ascend910C": resource.MustParse("3"),
				},
			},
		}
		dev := Devices{config: devCfg}
		result, err := dev.MutateAdmission(&ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Assert(t, result)

		npuQty := ctr.Resources.Limits["huawei.com/Ascend910C"]
		gotNPU, _ := npuQty.AsInt64()
		assert.Equal(t, gotNPU, int64(3), "odd count must be preserved in split mode")
	})
}

func Test_MutateAdmission_VNPUCoreMode(t *testing.T) {
	const VNPUModeAnnotation = "huawei.com/vnpu-mode"
	const VNPUModeHamiCore = "hami-core"

	tests := []struct {
		name string
		args struct {
			ctr corev1.Container
			pod corev1.Pod
		}
		wantPostStart bool
		wantMem       int64
		wantCore      int64
	}{
		{
			name: "vNPU-mode hami-core: keep raw memory without postStart",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Name: "test-container",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
							"huawei.com/Ascend910B3-core":   resource.MustParse("20"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
							"huawei.com/Ascend910B3-core":   resource.MustParse("20"),
						},
					},
				},
				pod: corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							VNPUModeAnnotation: VNPUModeHamiCore,
						},
					},
				},
			},
			wantPostStart: false,
			wantMem:       15360,
			wantCore:      20,
		},
		{
			name: "no vnpu-mode annotation: memory is preserved for node filtering",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Name: "test-container",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
						},
					},
				},
				pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}},
			},
			wantPostStart: false,
			wantMem:       15360,
			wantCore:      0,
		},
		{
			name: "core request without vnpu-mode infers hami-core and keeps raw memory",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Name: "test-container",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
							"huawei.com/Ascend910B3-core":   resource.MustParse("20"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
							"huawei.com/Ascend910B3-core":   resource.MustParse("20"),
						},
					},
				},
				pod: corev1.Pod{ObjectMeta: metav1.ObjectMeta{}},
			},
			wantPostStart: false,
			wantMem:       15360,
			wantCore:      20,
		},
		{
			name: "vNPU-mode template: memory trimmed like hard split",
			args: struct {
				ctr corev1.Container
				pod corev1.Pod
			}{
				ctr: corev1.Container{
					Name: "test-container",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
						},
						Requests: corev1.ResourceList{
							"huawei.com/Ascend910B3":        resource.MustParse("1"),
							"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
						},
					},
				},
				pod: corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							VNPUModeAnnotation: VNPUModeTemplate,
						},
					},
				},
			},
			wantPostStart: false,
			wantMem:       32768, // no template configured -> MemoryAllocatable
			wantCore:      0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910B3",
					ResourceName:       "huawei.com/Ascend910B3",
					ResourceMemoryName: "huawei.com/Ascend910B3-memory",
					ResourceCoreName:   "huawei.com/Ascend910B3-core",
					MemoryAllocatable:  32768,
					MemoryCapacity:     32768,
				},
			}

			ok, err := dev.MutateAdmission(&test.args.ctr, &test.args.pod)
			assert.NilError(t, err)
			assert.Equal(t, ok, true)

			if !test.wantPostStart {
				if test.args.ctr.Lifecycle != nil {
					assert.Assert(t, test.args.ctr.Lifecycle.PostStart == nil, "PostStart should not be set")
				}
			}

			memLimit := test.args.ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceMemoryName)]
			assert.Equal(t, memLimit.Value(), test.wantMem)

			coreLimit := test.args.ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceCoreName)]
			assert.Equal(t, coreLimit.Value(), test.wantCore)

			if test.wantCore > 0 {
				assert.Equal(t, test.args.pod.Annotations[VNPUModeAnnotation], VNPUModeHamiCore)
			}
		})
	}
}

// Test_MutateAdmission_HardSplitCoreRejected verifies that a -core request
// without an explicit mode infers hami-core, that template mode still rejects
// -core, and that a hard-split request without -core is unaffected.
func Test_MutateAdmission_HardSplitCoreRejected(t *testing.T) {
	// 8738 maps to the vir08 template so hard-split memory trimming succeeds.
	newCtr := func(core string) corev1.Container {
		limits := corev1.ResourceList{
			"huawei.com/Ascend910B3":        resource.MustParse("1"),
			"huawei.com/Ascend910B3-memory": resource.MustParse("8738"),
		}
		requests := corev1.ResourceList{
			"huawei.com/Ascend910B3":        resource.MustParse("1"),
			"huawei.com/Ascend910B3-memory": resource.MustParse("8738"),
		}
		if core != "" {
			limits["huawei.com/Ascend910B3-core"] = resource.MustParse(core)
			requests["huawei.com/Ascend910B3-core"] = resource.MustParse(core)
		}
		return corev1.Container{
			Name:      "test-container",
			Resources: corev1.ResourceRequirements{Limits: limits, Requests: requests},
		}
	}

	tests := []struct {
		name         string
		ctr          corev1.Container
		vnpuMode     string
		wantErr      bool
		wantVNPUMode string
	}{
		{name: "core request infers hami-core", ctr: newCtr("10"), wantVNPUMode: VNPUModeHamiCore},
		{name: "core request above typical template still infers hami-core", ctr: newCtr("25"), wantVNPUMode: VNPUModeHamiCore},
		{name: "hard split with core=0 is allowed", ctr: newCtr("0")},
		{name: "hard split without core is allowed", ctr: newCtr("")},
		{name: "hami-core soft split with core is allowed", ctr: newCtr("10"), vnpuMode: VNPUModeHamiCore, wantVNPUMode: VNPUModeHamiCore},
		{name: "template mode with core is rejected", ctr: newCtr("10"), vnpuMode: VNPUModeTemplate, wantErr: true, wantVNPUMode: VNPUModeTemplate},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910B3",
					ResourceName:       "huawei.com/Ascend910B3",
					ResourceMemoryName: "huawei.com/Ascend910B3-memory",
					ResourceCoreName:   "huawei.com/Ascend910B3-core",
					MemoryAllocatable:  32768,
					MemoryCapacity:     32768,
					Templates: []Template{
						{Name: "vir08", Memory: 8738, AICore: 8},
						{Name: "vir16", Memory: 17476, AICore: 16},
					},
				},
			}
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{}}
			if test.vnpuMode != "" {
				pod.Annotations = map[string]string{VNPUModeAnnotation: test.vnpuMode}
			}
			ctr := test.ctr
			_, err := dev.MutateAdmission(&ctr, &pod)
			if test.wantErr {
				assert.Assert(t, err != nil, "expected admission to be rejected")
				assert.Assert(t, strings.Contains(err.Error(), "hami-core"),
					"error should mention hami-core, got %v", err)
			} else {
				assert.NilError(t, err)
			}
			assert.Equal(t, pod.Annotations[VNPUModeAnnotation], test.wantVNPUMode)
		})
	}
}

func Test_GenerateResourceRequests(t *testing.T) {
	tests := []struct {
		name string
		args corev1.Container
		want device.ContainerDeviceRequest
	}{
		{
			name: "don't set to limits and request",
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{},
					Requests: corev1.ResourceList{},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "resourcename and resourcememoryname set to limits and request",
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910A":        resource.MustParse("2"),
						"huawei.com/Ascend910A-memory": resource.MustParse("8738"),
					},
					Requests: corev1.ResourceList{
						"huawei.com/Ascend910A":        resource.MustParse("2"),
						"huawei.com/Ascend910A-memory": resource.MustParse("8738"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(2),
				Type:             "Ascend910A",
				Memreq:           int64(8738),
				MemPercentagereq: int64(0),
				Coresreq:         int64(0),
			},
		},
		{
			name: "resourcememoryname don't set to limits and requests",
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910A": resource.MustParse("2"),
					},
					Requests: corev1.ResourceList{
						"huawei.com/Ascend910A": resource.MustParse("2"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(2),
				Type:             "Ascend910A",
				Memreq:           int64(0),
				MemPercentagereq: int64(100),
				Coresreq:         int64(0),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			}
			result, _ := dev.GenerateResourceRequests(&test.args)

			assert.Equal(t, result, test.want)
		})
	}
}

func Test_GenerateResourceRequests_VNPUCoreMode(t *testing.T) {
	tests := []struct {
		name string
		args corev1.Container
		want device.ContainerDeviceRequest
	}{
		{
			name: "parse custom vNPU core and memory resources",
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-core":   resource.MustParse("10"),
						"huawei.com/Ascend910B3-memory": resource.MustParse("15360"),
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             "Ascend910B3",
				Memreq:           int64(15360),
				Coresreq:         int64(10),
				MemPercentagereq: int64(0),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910B3",
					ResourceName:       "huawei.com/Ascend910B3",
					ResourceCoreName:   "huawei.com/Ascend910B3-core",
					ResourceMemoryName: "huawei.com/Ascend910B3-memory",
					MemoryAllocatable:  32768,
					MemoryCapacity:     32768,
					Templates: []Template{
						{Name: "vir08", Memory: 8738, AICore: 8},
						{Name: "vir16", Memory: 17476, AICore: 16},
					},
				},
			}
			result, _ := dev.GenerateResourceRequests(&test.args)

			assert.Equal(t, result, test.want)
		})
	}
}

func Test_GenerateResourceRequestsFactor(t *testing.T) {
	req := corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"huawei.com/Ascend910A":        resource.MustParse("1"),
				"huawei.com/Ascend910A-memory": resource.MustParse("128"),
			},
			Requests: corev1.ResourceList{
				"huawei.com/Ascend910A":        resource.MustParse("1"),
				"huawei.com/Ascend910A-memory": resource.MustParse("128"),
			},
		},
	}
	tests := []struct {
		name string
		dev  Devices
		want device.ContainerDeviceRequest
	}{
		{
			name: "factor 10",
			dev: Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					MemoryFactor:       int64(10),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             "Ascend910A",
				Memreq:           int64(1280),
				MemPercentagereq: int64(0),
				Coresreq:         int64(0),
			},
		},
		{
			name: "factor 100",
			dev: Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					MemoryFactor:       int64(100),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             "Ascend910A",
				Memreq:           int64(12800),
				MemPercentagereq: int64(0),
				Coresreq:         int64(0),
			},
		},
		{
			name: "factor 0",
			dev: Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					MemoryFactor:       int64(0),
					Templates: []Template{
						{
							Name:   "vir02",
							Memory: int64(2184),
							AICore: int64(2),
						}, {
							Name:   "vir04",
							Memory: int64(4369),
							AICore: int64(4),
						}, {
							Name:   "vir08",
							Memory: int64(8738),
							AICore: int64(8),
						}, {
							Name:   "vir16",
							Memory: int64(17476),
							AICore: int64(16),
						},
					},
				},
			},
			want: device.ContainerDeviceRequest{
				Nums:             int64(1),
				Type:             "Ascend910A",
				Memreq:           int64(128),
				MemPercentagereq: int64(0),
				Coresreq:         int64(0),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, _ := test.dev.GenerateResourceRequests(&req)
			assert.Equal(t, result, test.want)
		})
	}
}

// Test_GenerateResourceRequests_OutOfRangeValues checks that out-of-range values are rejected, not silently wrapped.
func Test_GenerateResourceRequests_OutOfRangeValues(t *testing.T) {
	coreModeConfig := VNPUConfig{
		CommonWord:         "Ascend910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceCoreName:   "huawei.com/Ascend910B3-core",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  int64(65536),
		MemoryCapacity:     int64(65536),
	}

	tests := []struct {
		name string
		dev  Devices
		args corev1.Container
		want device.ContainerDeviceRequest
	}{
		{
			// 16Gi in bytes wraps to 0 when narrowed to int64; Ascend memory is counted in MB.
			name: "memory requested in bytes exceeds int64 range on soft-partitioning path",
			dev:  Devices{config: coreModeConfig},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-core":   resource.MustParse("10"),
						"huawei.com/Ascend910B3-memory": resource.MustParse("16Gi"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "memory requested in bytes exceeds int64 range on trim path",
			dev:  Devices{config: coreModeConfig},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-memory": resource.MustParse("16Gi"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			// -1m makes AsInt64 return ok=false, so it must be rejected by sign, not defaulted to 100%.
			name: "negative fractional memory request",
			dev:  Devices{config: coreModeConfig},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-memory": resource.MustParse("-1m"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			// A plain whole -100 passes AsInt64 (ok=true), so it must be rejected by sign before the int64 narrowing.
			name: "negative whole memory request",
			dev:  Devices{config: coreModeConfig},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-memory": resource.MustParse("-100"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "negative core request",
			dev:  Devices{config: coreModeConfig},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":      resource.MustParse("1"),
						"huawei.com/Ascend910B3-core": resource.MustParse("-1"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
		{
			name: "oversized core request exceeds int64 range",
			dev:  Devices{config: coreModeConfig},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":      resource.MustParse("1"),
						"huawei.com/Ascend910B3-core": resource.MustParse("2200000000"),
					},
				},
			},
			want: device.ContainerDeviceRequest{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, _ := test.dev.GenerateResourceRequests(&test.args)
			assert.Equal(t, result, test.want)
		})
	}
}

// Test_GenerateResourceRequests_MemoryFactorOverflow covers a value that passes the MB check but overflows int64 after MemoryFactor.
func Test_GenerateResourceRequests_MemoryFactorOverflow(t *testing.T) {
	tests := []struct {
		name string
		dev  Devices
		args corev1.Container
	}{
		{
			name: "scaled memory overflows int64 on soft-partitioning path",
			dev: Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910B3",
					ResourceName:       "huawei.com/Ascend910B3",
					ResourceCoreName:   "huawei.com/Ascend910B3-core",
					ResourceMemoryName: "huawei.com/Ascend910B3-memory",
					MemoryAllocatable:  int64(65536),
					MemoryCapacity:     int64(65536),
					MemoryFactor:       int64(1) << 40,
				},
			},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-core":   resource.MustParse("10"),
						"huawei.com/Ascend910B3-memory": resource.MustParse("300000000"),
					},
				},
			},
		},
		{
			name: "scaled memory overflows int64 on trim path",
			dev: Devices{
				config: VNPUConfig{
					CommonWord:         "Ascend910A",
					ResourceName:       "huawei.com/Ascend910A",
					ResourceMemoryName: "huawei.com/Ascend910A-memory",
					MemoryAllocatable:  int64(32768),
					MemoryCapacity:     int64(32768),
					MemoryFactor:       int64(1) << 40,
				},
			},
			args: corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910A":        resource.MustParse("1"),
						"huawei.com/Ascend910A-memory": resource.MustParse("300000000"),
					},
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, _ := test.dev.GenerateResourceRequests(&test.args)
			assert.Equal(t, result, device.ContainerDeviceRequest{})
		})
	}
}

func TestDevices_LockNode(t *testing.T) {
	prevClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = prevClient })

	dev := &Devices{
		config: VNPUConfig{
			CommonWord:         "Ascend310P",
			ResourceName:       "huawei.com/Ascend310P",
			ResourceMemoryName: "huawei.com/Ascend310P-memory",
		},
	}

	podWithDevice := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ascend-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend310P": resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	t.Run("pod without device skips lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "ascend-node-skip", Annotations: map[string]string{}},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.LockNode(node, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "plain-pod", Namespace: "default"}}))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked := got.Annotations[NodeLockAscend]
		assert.Equal(t, locked, false)
	})

	t.Run("pod with device acquires lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "ascend-node-lock", Annotations: map[string]string{}},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.LockNode(node, podWithDevice))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked := got.Annotations[NodeLockAscend]
		assert.Equal(t, locked, true)
	})

	t.Run("another pod owns the lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		otherLock := time.Now().Format(time.RFC3339) + ",default,other-pod"
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ascend-node-other-owner",
				Annotations: map[string]string{NodeLockAscend: otherLock},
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
		assert.Equal(t, got.Annotations[NodeLockAscend], otherLock)
	})
}

func TestDevices_ReleaseNodeLock(t *testing.T) {
	prevClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = prevClient })

	dev := &Devices{
		config: VNPUConfig{
			CommonWord:         "Ascend310P",
			ResourceName:       "huawei.com/Ascend310P",
			ResourceMemoryName: "huawei.com/Ascend310P-memory",
		},
	}

	podWithDevice := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ascend-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend310P": resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	t.Run("pod without device skips release", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		lockVal := "ts,default,plain-pod"
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ascend-node-skip-release",
				Annotations: map[string]string{NodeLockAscend: lockVal},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.ReleaseNodeLock(node, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "plain-pod", Namespace: "default"}}))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, got.Annotations[NodeLockAscend], lockVal)
	})

	t.Run("pod with device releases its own lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ascend-node-release",
				Annotations: map[string]string{NodeLockAscend: time.Now().Format(time.RFC3339) + ",default,ascend-pod"},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.ReleaseNodeLock(node, podWithDevice))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked := got.Annotations[NodeLockAscend]
		assert.Equal(t, locked, false)
	})

	t.Run("pod with device does not release another pod's lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		otherLock := time.Now().Format(time.RFC3339) + ",default,other-pod"
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ascend-node-other-release",
				Annotations: map[string]string{NodeLockAscend: otherLock},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, dev.ReleaseNodeLock(node, podWithDevice))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, got.Annotations[NodeLockAscend], otherLock)
	})
}

func TestDevices_NodeCleanUp(t *testing.T) {
	prevClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = prevClient })
	client.KubeClient = fake.NewClientset()

	dev := &Devices{handshakeAnno: "hami.io/node-handshake-Ascend310P"}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ascend-node-cleanup",
			Annotations: map[string]string{
				dev.handshakeAnno: "Requesting_2026-01-01 00:00:00",
				"keep":            "yes",
			},
		},
	}
	_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
	assert.NilError(t, err)

	assert.NilError(t, dev.NodeCleanUp(node.Name))

	got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	_, hasHandshake := got.Annotations[dev.handshakeAnno]
	assert.Equal(t, hasHandshake, false)
	assert.Equal(t, got.Annotations["keep"], "yes")
}

func TestDevices_Fit(t *testing.T) {
	configStr := `- chipName: 910A
  commonWord: Ascend910A
  resourceName: huawei.com/Ascend910A
  resourceMemoryName: huawei.com/Ascend910A-memory
  memoryAllocatable: 32768
  memoryCapacity: 32768
  aiCore: 30
  templates:
    - name: vir02
      memory: 2184
      aiCore: 2
    - name: vir04
      memory: 4369
      aiCore: 4
    - name: vir08
      memory: 8738
      aiCore: 8
    - name: vir16
      memory: 17476
      aiCore: 16
- chipName: 910B2
  commonWord: Ascend910B2
  resourceName: huawei.com/Ascend910B2
  resourceMemoryName: huawei.com/Ascend910B2-memory
  memoryAllocatable: 65536
  memoryCapacity: 65536
  aiCore: 24
  aiCPU: 6
  topologyPairs:
    - 1,2,3,4,5,6,7
    - 0,2,3,4,5,6,7
    - 0,1,3,4,5,6,7
    - 0,1,2,4,5,6,7
    - 0,1,2,3,5,6,7
    - 0,1,2,3,4,6,7
    - 0,1,2,3,4,5,7
    - 0,1,2,3,4,5,6
  templates:
    - name: vir03_1c_8g
      memory: 8192
      aiCore: 3
      aiCPU: 1
    - name: vir06_1c_16g
      memory: 16384
      aiCore: 6
      aiCPU: 1
    - name: vir12_3c_32g
      memory: 32768
      aiCore: 12
      aiCPU: 3
- chipName: 910B3
  commonWord: Ascend910B3
  resourceName: huawei.com/Ascend910B3
  resourceMemoryName: huawei.com/Ascend910B3-memory
  memoryAllocatable: 65536
  memoryCapacity: 65536
  aiCore: 20
  aiCPU: 7
  topologyPairs:
    - 1,2,3,4,5,6,7
    - 0,2,3,4,5,6,7
    - 0,1,3,4,5,6,7
    - 0,1,2,4,5,6,7
    - 0,1,2,3,5,6,7
    - 0,1,2,3,4,6,7
    - 0,1,2,3,4,5,7
    - 0,1,2,3,4,5,6
  templates:
    - name: vir05_1c_16g
      memory: 16384
      aiCore: 5
      aiCPU: 1
    - name: vir10_3c_32g
      memory: 32768
      aiCore: 10
      aiCPU: 3
- chipName: 910B4
  commonWord: Ascend910B4
  resourceName: huawei.com/Ascend910B4
  resourceMemoryName: huawei.com/Ascend910B4-memory
  memoryAllocatable: 32768
  memoryCapacity: 32768
  aiCore: 20
  aiCPU: 7
  templates:
    - name: vir05_1c_8g
      memory: 8192
      aiCore: 5
      aiCPU: 1
    - name: vir10_3c_16g
      memory: 16384
      aiCore: 10
      aiCPU: 3
- chipName: 910B4-1
  commonWord: Ascend910B4
  resourceName: huawei.com/Ascend910B4
  resourceMemoryName: huawei.com/Ascend910B4-memory
  memoryAllocatable: 65536
  memoryCapacity: 65536
  aiCore: 20
  aiCPU: 7
  templates:
    - name: vir05_1c_8g
      memory: 8192
      aiCore: 5
      aiCPU: 1
    - name: vir10_3c_16g
      memory: 16384
      aiCore: 10
      aiCPU: 3
- chipName: 310P3
  commonWord: Ascend310P
  resourceName: huawei.com/Ascend310P
  resourceMemoryName: huawei.com/Ascend310P-memory
  memoryAllocatable: 21527
  memoryCapacity: 24576
  aiCore: 8
  aiCPU: 7
  templates:
    - name: vir01
      memory: 3072
      aiCore: 1
      aiCPU: 1
    - name: vir02
      memory: 6144
      aiCore: 2
      aiCPU: 2
    - name: vir04
      memory: 12288
      aiCore: 4
      aiCPU: 4
`

	var config []VNPUConfig
	if err := yaml.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("failed to unmarshal config: %v", err)
	}
	enableAscend = true
	devs := InitDevices(VNPUs{Configs: config})

	tests := []struct {
		name           string
		devices        []*device.DeviceUsage
		request        device.ContainerDeviceRequest
		annos          map[string]string
		nodeAnnotation map[string]string
		wantFit        bool
		wantLen        int
		wantDevIDs     []string
		wantReason     string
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
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{"hami.io/use-Ascend910B2-uuid": "dev-0"},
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{"hami.io/no-use-Ascend910B2-uuid": "dev-0"},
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         120,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         100,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         0,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         20,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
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
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 10,
				Coresreq:         20,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    1,
			wantDevIDs: []string{"dev-0"},
			wantReason: "",
		},
		{
			name: "fit success. schedule by NetworkID",
			devices: []*device.DeviceUsage{
				{
					ID:         "dev-0",
					Index:      0,
					Used:       0,
					Count:      100,
					Usedmem:    0,
					Totalmem:   128,
					Totalcore:  100,
					Usedcores:  0,
					Numa:       0,
					Health:     true,
					CustomInfo: map[string]any{"NetworkID": float64(0)},
				},
				{
					ID:         "dev-1",
					Index:      0,
					Used:       0,
					Count:      100,
					Usedmem:    0,
					Totalmem:   128,
					Totalcore:  100,
					Usedcores:  0,
					Numa:       0,
					Health:     true,
					CustomInfo: map[string]any{"NetworkID": float64(1)},
				},
				{
					ID:         "dev-2",
					Index:      0,
					Used:       0,
					Count:      100,
					Usedmem:    0,
					Totalmem:   128,
					Totalcore:  100,
					Usedcores:  0,
					Numa:       0,
					Health:     true,
					CustomInfo: map[string]any{"NetworkID": float64(1)},
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    2,
			wantDevIDs: []string{"dev-2", "dev-1"},
			wantReason: "",
		},
		{
			name: "fit fail: hami-core pod on legacy node (ModeNotFit)",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 15360, MemPercentagereq: 0, Coresreq: 20,
			},
			annos: map[string]string{
				VNPUModeAnnotation: VNPUModeHamiCore,
			},
			wantFit:        false,
			wantLen:        0,
			wantDevIDs:     []string{},
			wantReason:     "1/1 ModeNotFit",
			nodeAnnotation: map[string]string{},
		},
		{
			name: "fit ok: annotation-less pod on hami-core node follows node",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 8738, MemPercentagereq: 0, Coresreq: 0,
			},
			annos:          map[string]string{},
			wantFit:        true,
			wantLen:        1,
			wantDevIDs:     []string{"dev-0"},
			wantReason:     "",
			nodeAnnotation: map[string]string{VNPUNodeSelectorAnnotation: "true"},
		},
		{
			name: "fit fail: whole-card hami-core pod on legacy node (ModeNotFit)",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 32768, MemPercentagereq: 0, Coresreq: 0,
			},
			annos: map[string]string{
				VNPUModeAnnotation: VNPUModeHamiCore,
			},
			wantFit:        false,
			wantLen:        0,
			wantDevIDs:     []string{},
			wantReason:     "1/1 ModeNotFit",
			nodeAnnotation: map[string]string{},
		},
		{
			name: "fit fail: memory-less hami-core pod on legacy node (ModeNotFit)",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 0, MemPercentagereq: 101, Coresreq: 0,
			},
			annos: map[string]string{
				VNPUModeAnnotation: VNPUModeHamiCore,
			},
			wantFit:        false,
			wantLen:        0,
			wantDevIDs:     []string{},
			wantReason:     "1/1 ModeNotFit",
			nodeAnnotation: map[string]string{},
		},
		{
			name: "fit success: whole-card hami-core pod on hami-core node",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 32768, MemPercentagereq: 0, Coresreq: 0,
			},
			annos: map[string]string{
				VNPUModeAnnotation: VNPUModeHamiCore,
			},
			wantFit:        true,
			wantLen:        1,
			wantDevIDs:     []string{"dev-0"},
			wantReason:     "",
			nodeAnnotation: map[string]string{VNPUNodeSelectorAnnotation: "true"},
		},
		{
			name: "fit success: whole-card legacy pod on hami-core node",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 32768, MemPercentagereq: 0, Coresreq: 0,
			},
			annos:          map[string]string{},
			wantFit:        true,
			wantLen:        1,
			wantDevIDs:     []string{"dev-0"},
			wantReason:     "",
			nodeAnnotation: map[string]string{VNPUNodeSelectorAnnotation: "true"},
		},
		{
			name: "fit fail: template pod on hami-core node (ModeNotFit)",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 8738, MemPercentagereq: 0, Coresreq: 0,
			},
			annos: map[string]string{
				VNPUModeAnnotation: VNPUModeTemplate,
			},
			wantFit:        false,
			wantLen:        0,
			wantDevIDs:     []string{},
			wantReason:     "1/1 ModeNotFit",
			nodeAnnotation: map[string]string{VNPUNodeSelectorAnnotation: "true"},
		},
		{
			name: "fit success: template pod on legacy node",
			devices: []*device.DeviceUsage{{
				ID: "dev-0", Index: 0, Used: 0, Count: 100,
				Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
				Numa: 0, Health: true,
			}},
			request: device.ContainerDeviceRequest{
				Nums: 1, Memreq: 8738, MemPercentagereq: 0, Coresreq: 0,
			},
			annos: map[string]string{
				VNPUModeAnnotation: VNPUModeTemplate,
			},
			wantFit:        true,
			wantLen:        1,
			wantDevIDs:     []string{"dev-0"},
			wantReason:     "",
			nodeAnnotation: map[string]string{},
		},
		{
			name: "mutex policy rejects used device",
			devices: []*device.DeviceUsage{
				{
					ID:        "dev-0",
					Index:     0,
					Used:      1,
					Count:     100,
					Usedmem:   0,
					Totalmem:  128,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{"hami.io/gpu-scheduler-policy": "mutex"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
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
				Health:    false,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardNotHealth",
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
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             3,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         20,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "2/2 AllocatedCardsInsufficientRequest",
		},
	}

	for _, dev := range devs {
		for _, test := range tests {
			if !strings.Contains(test.name, "type mismatch") {
				test.request.Type = dev.config.CommonWord
			}
			if strings.Contains(test.name, "user assign use uuid mismatch") {
				test.annos["hami.io/use-"+dev.config.CommonWord+"-uuid"] = "dev-0"
			}
			if strings.Contains(test.name, "user assign no use uuid match") {
				test.annos["hami.io/no-use-"+dev.config.CommonWord+"-uuid"] = "dev-0"
			}
			for _, d := range test.devices {
				d.Type = dev.config.CommonWord
			}

			t.Run(fmt.Sprintf("%s:%s", dev.config.CommonWord, test.name), func(t *testing.T) {
				annotations := make(map[string]string, len(test.annos)+1)
				maps.Copy(annotations, test.annos)
				// These table cases model requests after template-mode admission.
				// Keep their generic Fit assertions independent of the
				// mode-agnostic path covered below.
				if _, explicit := annotations[VNPUModeAnnotation]; !explicit && test.nodeAnnotation[VNPUNodeSelectorAnnotation] != "true" {
					annotations[VNPUModeAnnotation] = VNPUModeTemplate
				}
				allocated := &device.PodDevices{}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: annotations,
					},
				}
				nodeInfo := &device.NodeInfo{
					ID: "node1",
					Node: &corev1.Node{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: test.nodeAnnotation,
						},
					},
					Devices: map[string][]device.DeviceInfo{
						dev.config.CommonWord: {
							{
								ID:         "dev-0",
								Index:      0,
								Health:     true,
								CustomInfo: map[string]any{"NetworkID": float64(0)},
							},
							{
								ID:         "dev-1",
								Index:      0,
								Numa:       0,
								Health:     true,
								CustomInfo: map[string]any{"NetworkID": float64(1)},
							},
							{
								ID:         "dev-2",
								Index:      0,
								Health:     true,
								CustomInfo: map[string]any{"NetworkID": float64(1)},
							},
						},
					},
				}
				fit, result, reason := dev.Fit(test.devices, test.request, pod, nodeInfo, allocated)
				if fit != test.wantFit {
					t.Errorf("Fit: got %v, want %v", fit, test.wantFit)
				}
				if test.wantFit {
					if len(result[dev.config.CommonWord]) != test.wantLen {
						t.Errorf("expected len: %d, got len %d", test.wantLen, len(result[dev.config.CommonWord]))
					}
					for idx, id := range test.wantDevIDs {
						if id != result[dev.config.CommonWord][idx].UUID {
							t.Errorf("expected device id: %s, got device id %s", id, result[dev.config.CommonWord][idx].UUID)
						}
					}
				}

				if reason != test.wantReason {
					t.Errorf("expected reason: %s, got reason: %s", test.wantReason, reason)
				}
			})
		}
	}
}

func TestDevices_Fit_TemplateModeGlobalVNPUMode(t *testing.T) {
	devices := []*device.DeviceUsage{{
		ID: "dev-0", Index: 0, Used: 0, Count: 100,
		Usedmem: 0, Totalmem: 32768, Totalcore: 100, Usedcores: 0,
		Type: "Ascend910B3", Numa: 0, Health: true,
	}}
	request := device.ContainerDeviceRequest{
		Nums: 1, Type: "Ascend910B3", Memreq: 8738, MemPercentagereq: 0, Coresreq: 0,
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{VNPUModeAnnotation: VNPUModeTemplate},
		},
	}

	tests := []struct {
		name           string
		vnpuMode       string
		nodeAnnotation map[string]string
		wantFit        bool
		wantReason     string
	}{
		{
			name:       "template pod rejected by global core mode",
			vnpuMode:   VNPUModeHamiCore,
			wantFit:    false,
			wantReason: "1/1 ModeNotFit",
		},
		{
			name:           "template pod accepted when node disables global core mode",
			vnpuMode:       VNPUModeHamiCore,
			nodeAnnotation: map[string]string{VNPUNodeSelectorAnnotation: "false"},
			wantFit:        true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := &Devices{
				config:   VNPUConfig{CommonWord: "Ascend910B3"},
				vnpuMode: test.vnpuMode,
			}
			nodeInfo := &device.NodeInfo{
				ID: "node1",
				Node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Annotations: test.nodeAnnotation},
				},
			}
			fit, _, reason := dev.Fit(devices, request, pod, nodeInfo, &device.PodDevices{})
			assert.Equal(t, fit, test.wantFit)
			assert.Equal(t, reason, test.wantReason)
		})
	}
}

func TestDevices_ModeAgnosticMemoryIsResolvedPerCandidateNode(t *testing.T) {
	dev := &Devices{config: VNPUConfig{
		CommonWord:         "Ascend910B4",
		ResourceName:       "huawei.com/Ascend910B4",
		ResourceMemoryName: "huawei.com/Ascend910B4-memory",
		MemoryAllocatable:  16384,
		MemoryCapacity:     16384,
		Templates: []Template{
			{Name: "vir08", Memory: 8192},
			{Name: "vir16", Memory: 16384},
		},
	}}

	newContainer := func() corev1.Container {
		return corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"huawei.com/Ascend910B4":        resource.MustParse("1"),
			"huawei.com/Ascend910B4-memory": resource.MustParse("10000"),
		}}}
	}
	memory := corev1.ResourceName("huawei.com/Ascend910B4-memory")
	for _, test := range []struct {
		name string
		mode string
		want int64
	}{
		{name: "template mode is trimmed at admission", mode: VNPUModeTemplate, want: 16384},
		{name: "hami-core mode preserves exact memory", mode: VNPUModeHamiCore, want: 10000},
		{name: "unspecified mode preserves exact memory", want: 10000},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctr := newContainer()
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
			if test.mode != "" {
				pod.Annotations[VNPUModeAnnotation] = test.mode
			}
			ok, err := dev.MutateAdmission(&ctr, &pod)
			assert.NilError(t, err)
			assert.Assert(t, ok)
			limit := ctr.Resources.Limits[memory]
			request := ctr.Resources.Requests[memory]
			assert.Equal(t, limit.Value(), test.want)
			assert.Equal(t, request.Value(), test.want)
		})
	}

	request := device.ContainerDeviceRequest{Nums: 1, Type: dev.CommonWord(), Memreq: 10000}
	devices := []*device.DeviceUsage{{
		ID: "dev-0", Type: dev.CommonWord(), Index: 0, Count: 1,
		Totalmem: 16384, Totalcore: 100, Health: true,
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}
	templateNode := &device.NodeInfo{Node: &corev1.Node{}}
	fit, allocation, reason := dev.Fit(devices, request, pod, templateNode, &device.PodDevices{})
	assert.Assert(t, fit, reason)
	assert.Equal(t, allocation[dev.CommonWord()][0].Usedmem, int64(16384))
	templateAllocation := allocation
	// Fit must not mutate the request reused for another candidate node.
	assert.Equal(t, request.Memreq, int64(10000))

	hamiCoreNode := &device.NodeInfo{Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		VNPUNodeSelectorAnnotation: "true",
	}}}}
	fit, allocation, reason = dev.Fit(devices, request, pod, hamiCoreNode, &device.PodDevices{})
	assert.Assert(t, fit, reason)
	assert.Equal(t, allocation[dev.CommonWord()][0].Usedmem, int64(10000))
	hamiCoreAllocation := allocation

	for _, test := range []struct {
		name       string
		node       *device.NodeInfo
		want       bool
		wantReason string
	}{
		{name: "template node rejects a fractional multi-device request", node: templateNode, want: false,
			wantReason: common.GenReason(map[string]int{common.ModeNotFit: 2}, 2)},
		{name: "hami-core node accepts an exact multi-device request", node: hamiCoreNode, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			multiRequest := request
			multiRequest.Nums = 2
			// 8000 rounds to the 8192 template rather than the full 16384
			// allocation. This is the fractional multi-device case that template
			// nodes must reject, while hami-core nodes keep the exact request.
			multiRequest.Memreq = 8000
			multiDevices := append([]*device.DeviceUsage{}, devices...)
			multiDevices = append(multiDevices, &device.DeviceUsage{
				ID: "dev-1", Type: dev.CommonWord(), Index: 1, Count: 1,
				Totalmem: 16384, Totalcore: 100, Health: true,
			})
			fit, result, reason := dev.Fit(multiDevices, multiRequest, pod, test.node, &device.PodDevices{})
			assert.Equal(t, fit, test.want, reason)
			assert.Equal(t, reason, test.wantReason)
			if test.want {
				assert.Equal(t, len(result[dev.CommonWord()]), 2)
				assert.Equal(t, result[dev.CommonWord()][0].Usedmem, int64(8000))
			}
		})
	}

	ctr := newContainer()
	ctr.Resources.Limits[corev1.ResourceName(dev.config.ResourceName)] = resource.MustParse("2")
	found, err := dev.MutateAdmission(&ctr, &corev1.Pod{})
	assert.Assert(t, found)
	assert.NilError(t, err)

	emptyTemplateDev := &Devices{config: VNPUConfig{
		CommonWord: dev.CommonWord(), MemoryAllocatable: 16384, MemoryCapacity: 16384,
	}}
	fit, emptyTemplateAllocation, reason := emptyTemplateDev.Fit(devices, request, pod, templateNode, &device.PodDevices{})
	assert.Assert(t, fit, reason)
	assert.Equal(t, emptyTemplateAllocation[dev.CommonWord()][0].Usedmem, int64(16384))

	for _, test := range []struct {
		name       string
		allocation map[string]device.ContainerDevices
		wantTemp   bool
	}{
		{name: "template runtime metadata includes a template", allocation: templateAllocation, wantTemp: true},
		{name: "hami-core runtime metadata has no template", allocation: hamiCoreAllocation, wantTemp: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			annotations := map[string]string{}
			dev.PatchAnnotations(pod, &annotations, device.PodDevices{dev.CommonWord(): device.PodSingleDevice{test.allocation[dev.CommonWord()]}})
			runtime := annotations["huawei.com/"+dev.CommonWord()]
			assert.Equal(t, strings.Contains(runtime, `"temp"`), test.wantTemp)
		})
	}
}

func TestDevices_Fit_HamiCoreOversell(t *testing.T) {
	enableAscend = true
	cfg := []VNPUConfig{{
		CommonWord:         "Ascend910B3",
		ChipName:           "910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		Templates:          []Template{{Name: "vir05", Memory: 16384}},
	}}
	base := device.DeviceUsage{
		ID: "dev-0", Index: 0, Type: "Ascend910B3",
		Used: 3, Count: 4,
		Usedmem: 3072, Totalmem: 65536,
		Usedcores: 90, Health: true,
	}
	req := device.ContainerDeviceRequest{
		Nums: 1, Type: "Ascend910B3",
		Memreq: 1024, MemPercentagereq: 0, Coresreq: 20,
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		VNPUModeAnnotation: VNPUModeHamiCore,
	}}}
	nodeInfo := &device.NodeInfo{
		ID: "node1",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			VNPUNodeSelectorAnnotation: "true",
		}}},
	}

	t.Run("normalized 100-point budget admits Coresreq 30", func(t *testing.T) {
		c := base
		c.Used = 0
		c.Usedmem = 0
		c.Usedcores = 0
		c.Totalcore = 100
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		req30 := req
		req30.Coresreq = 30
		fit, result, reason := dev.Fit([]*device.DeviceUsage{&c}, req30, pod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected admit against 100-point budget, got reason=%s", reason)
		}
		if len(result["Ascend910B3"]) != 1 || result["Ascend910B3"][0].UUID != "dev-0" {
			t.Fatalf("unexpected result %#v", result)
		}
	})
	t.Run("GetNodeDevices remaps physical 20 then Fit admits 30", func(t *testing.T) {
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		n := corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "node1",
			Annotations: map[string]string{
				dev.nodeRegisterAnno:       `[{"ID":"dev-0","Count":4,"Devmem":65536,"Devcore":20,"Type":"Ascend910B3","Numa":0,"Health":true}]`,
				VNPUNodeSelectorAnnotation: "true",
			},
		}}
		infos, err := dev.GetNodeDevices(n)
		if err != nil || len(infos) != 1 || infos[0].Devcore != 100 {
			t.Fatalf("expected remapped Devcore=100, err=%v infos=%#v", err, infos)
		}
		c := base
		c.Used = 0
		c.Usedmem = 0
		c.Usedcores = 0
		c.Totalcore = infos[0].Devcore
		req30 := req
		req30.Coresreq = 30
		fit, _, reason := dev.Fit([]*device.DeviceUsage{&c}, req30, pod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected admit after inventory remap 20->100, got reason=%s", reason)
		}
	})
	t.Run("normalized 100-point budget rejects 90+20", func(t *testing.T) {
		c := base
		c.Totalcore = 100
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{&c}, req, pod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected reject at 110>100, got fit reason=%s", reason)
		}
		if reason != "1/1 CardInsufficientCore" {
			t.Fatalf("expected CardInsufficientCore, got %s", reason)
		}
	})
	t.Run("plugin advertises 100 rejects 90+20", func(t *testing.T) {
		c := base
		c.Totalcore = 100
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{&c}, req, pod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected reject at 110>100, got fit reason=%s", reason)
		}
		if reason != "1/1 CardInsufficientCore" {
			t.Fatalf("expected CardInsufficientCore, got %s", reason)
		}
	})
	t.Run("plugin advertises 150 admits 90+20", func(t *testing.T) {
		c := base
		c.Totalcore = 150
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, result, reason := dev.Fit([]*device.DeviceUsage{&c}, req, pod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected admit at 110<=150, got reason=%s", reason)
		}
		if len(result["Ascend910B3"]) != 1 || result["Ascend910B3"][0].UUID != "dev-0" {
			t.Fatalf("unexpected result %#v", result)
		}
	})
	t.Run("default budget 100 keeps CardComputeUnitsExhausted for a full card", func(t *testing.T) {
		full := []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 8,
			Usedmem: 8192, Totalmem: 65536,
			Usedcores: 100, Totalcore: 100,
			Health: true,
		}}
		zeroCore := device.ContainerDeviceRequest{
			Nums: 1, Type: "Ascend910B3",
			Memreq: 1024, MemPercentagereq: 0, Coresreq: 0,
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit(full, zeroCore, pod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected a full card to reject the request")
		}
		if reason != "1/1 CardComputeUnitsExhausted" {
			t.Fatalf("expected CardComputeUnitsExhausted without oversell, got %s", reason)
		}
	})
	t.Run("advertised 150 admits a second tenant below the exclusive threshold", func(t *testing.T) {
		partial := []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 8,
			Usedmem: 8192, Totalmem: 65536,
			Usedcores: 60, Totalcore: 150,
			Health: true,
		}}
		share := device.ContainerDeviceRequest{
			Nums: 1, Type: "Ascend910B3",
			Memreq: 8192, MemPercentagereq: 0, Coresreq: 50,
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit(partial, share, pod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected 60+50 to fit a 150 budget, got reason=%s", reason)
		}
	})
	t.Run("advertised 150 exclusive occupant rejects a legacy vnpu pod", func(t *testing.T) {
		exclusive := []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 8,
			Usedmem: 8192, Totalmem: 65536,
			Usedcores: 100, Totalcore: 150,
			Health: true,
		}}
		// No vnpu-mode annotation: Fit only filters hami-core pods off
		// non-hami-core nodes, so this pod still reaches the oversold card.
		legacyPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{}}
		zeroCore := device.ContainerDeviceRequest{
			Nums: 1, Type: "Ascend910B3",
			Memreq: 1024, MemPercentagereq: 0, Coresreq: 0,
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit(exclusive, zeroCore, legacyPod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected exclusive occupant to reject a legacy vNPU pod, got reason=%s", reason)
		}
		if reason != "1/1 ExclusiveDeviceAllocateConflict" {
			t.Fatalf("expected ExclusiveDeviceAllocateConflict, got %s", reason)
		}
	})
	t.Run("advertised 150 exclusive occupant rejects later share", func(t *testing.T) {
		exclusive := []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 8,
			Usedmem: 8192, Totalmem: 65536,
			Usedcores: 100, Totalcore: 150,
			Health: true,
		}}
		share := device.ContainerDeviceRequest{
			Nums: 1, Type: "Ascend910B3",
			Memreq: 8192, MemPercentagereq: 0, Coresreq: 50,
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit(exclusive, share, pod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected exclusive occupant to reject 50-core share, got reason=%s", reason)
		}
		if reason != "1/1 ExclusiveDeviceAllocateConflict" {
			t.Fatalf("expected ExclusiveDeviceAllocateConflict, got %s", reason)
		}
	})
}

func TestDevices_Fit_HamiCoreMemoryOversell(t *testing.T) {
	enableAscend = true
	cfg := []VNPUConfig{{
		CommonWord:         "Ascend910B3",
		ChipName:           "910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		Templates:          []Template{{Name: "vir05", Memory: 16384}},
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		VNPUModeAnnotation: VNPUModeHamiCore,
	}}}
	nodeInfo := &device.NodeInfo{
		ID: "node1",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			VNPUNodeSelectorAnnotation: "true",
		}}},
	}
	share := device.ContainerDeviceRequest{
		Nums: 1, Type: "Ascend910B3",
		Memreq: 32768, MemPercentagereq: 0, Coresreq: 20,
	}

	t.Run("physical 65536 rejects a 32768 share after a full-card occupant", func(t *testing.T) {
		c := device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 4,
			Usedmem: 65536, Totalmem: 65536,
			Usedcores: 50, Totalcore: 100,
			Health: true,
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{&c}, share, pod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected reject at 65536+32768>65536, got reason=%s", reason)
		}
		if reason != "1/1 CardInsufficientMemory" {
			t.Fatalf("expected CardInsufficientMemory, got %s", reason)
		}
	})
	t.Run("plugin advertises 98304 admits 65536+32768", func(t *testing.T) {
		c := device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 4,
			Usedmem: 65536, Totalmem: 98304,
			Usedcores: 50, Totalcore: 100,
			Health: true,
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, result, reason := dev.Fit([]*device.DeviceUsage{&c}, share, pod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected admit at 65536+32768<=98304, got reason=%s", reason)
		}
		if len(result["Ascend910B3"]) != 1 || result["Ascend910B3"][0].UUID != "dev-0" {
			t.Fatalf("unexpected result %#v", result)
		}
	})
	t.Run("plugin advertises 98304 rejects 65536+40000", func(t *testing.T) {
		c := device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 4,
			Usedmem: 65536, Totalmem: 98304,
			Usedcores: 50, Totalcore: 100,
			Health: true,
		}
		over := share
		over.Memreq = 40000
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{&c}, over, pod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected reject at 65536+40000>98304, got reason=%s", reason)
		}
		if reason != "1/1 CardInsufficientMemory" {
			t.Fatalf("expected CardInsufficientMemory, got %s", reason)
		}
	})
}

func TestHamiCorePercentBudget(t *testing.T) {
	cases := []struct {
		in   int64
		want int64
	}{
		{0, 100},
		{20, 100},
		{32, 100},
		{100, 100},
		{150, 150},
		{200, 200},
	}
	for _, tc := range cases {
		if got := hamiCorePercentBudget(tc.in); got != tc.want {
			t.Fatalf("hamiCorePercentBudget(%d)=%d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestDevices_Fit_910C(t *testing.T) {
	configStr := `- chipName: Ascend910
  commonWord: Ascend910C
  resourceName: huawei.com/Ascend910C
  resourceMemoryName: huawei.com/Ascend910C-memory
  memoryAllocatable: 65536
  memoryCapacity: 65536
  aiCore: 20
  aiCPU: 7
  superPod: true
`

	var config []VNPUConfig
	if err := yaml.Unmarshal([]byte(configStr), &config); err != nil {
		t.Fatalf("failed to unmarshal config: %v", err)
	}
	enableAscend = true
	devs := InitDevices(VNPUs{Configs: config})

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
			name: "fit success: Ascend910C topology-aware allocation (full modules only)",
			devices: []*device.DeviceUsage{
				{
					ID:         "dev-0",
					Index:      0,
					Used:       0,
					Count:      100,
					Usedmem:    0,
					Totalmem:   65536,
					Totalcore:  100,
					Usedcores:  0,
					Numa:       0,
					Health:     true,
					CustomInfo: map[string]any{"NetworkID": float64(0)},
				},
				{
					ID:         "dev-1",
					Index:      1,
					Used:       0,
					Count:      100,
					Usedmem:    0,
					Totalmem:   65536,
					Totalcore:  100,
					Usedcores:  0,
					Numa:       0,
					Health:     true,
					CustomInfo: map[string]any{"NetworkID": float64(0)},
				},
				{
					ID:         "dev-2",
					Index:      2,
					Used:       0,
					Count:      100,
					Usedmem:    0,
					Totalmem:   65536,
					Totalcore:  100,
					Usedcores:  0,
					Numa:       0,
					Health:     true,
					CustomInfo: map[string]any{"NetworkID": float64(0)},
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           65536,
				MemPercentagereq: 0,
				Coresreq:         100,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    2,
			wantDevIDs: []string{"dev-1", "dev-0"},
			wantReason: "",
		},
	}

	for _, dev := range devs {
		for _, test := range tests {
			if !strings.Contains(test.name, "type mismatch") {
				test.request.Type = dev.config.CommonWord
			}

			for _, d := range test.devices {
				d.Type = dev.config.CommonWord
			}

			t.Run(fmt.Sprintf("%s:%s", dev.config.CommonWord, test.name), func(t *testing.T) {
				allocated := &device.PodDevices{}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: test.annos,
					},
				}
				nodeInfo := &device.NodeInfo{
					ID: "node1",
					Devices: map[string][]device.DeviceInfo{
						dev.config.CommonWord: {
							{
								ID:         "dev-0",
								Index:      0,
								Health:     true,
								CustomInfo: map[string]any{"NetworkID": float64(0)},
							},
							{
								ID:         "dev-1",
								Index:      0,
								Numa:       0,
								Health:     true,
								CustomInfo: map[string]any{"NetworkID": float64(0)},
							},
							{
								ID:         "dev-2",
								Index:      0,
								Health:     true,
								CustomInfo: map[string]any{"NetworkID": float64(0)},
							},
						},
					},
				}
				fit, result, reason := dev.Fit(test.devices, test.request, pod, nodeInfo, allocated)
				klog.Infof("Result>>>> %d Ascend device plugins: %+v", len(result), result)
				if fit != test.wantFit {
					t.Errorf("Fit: got %v, want %v", fit, test.wantFit)
				}
				if test.wantFit {
					if len(result[dev.config.CommonWord]) != test.wantLen {
						t.Errorf("expected len: %d, got len %d", test.wantLen, len(result[dev.config.CommonWord]))
					}
					for idx, id := range test.wantDevIDs {
						if id != result[dev.config.CommonWord][idx].UUID {
							t.Errorf("expected device id: %s, got device id %s", id, result[dev.config.CommonWord][idx].UUID)
						}
					}
				}

				if reason != test.wantReason {
					t.Errorf("expected reason: %s, got reason: %s", test.wantReason, reason)
				}
			})
		}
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
			dev := &Devices{}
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

func Test_GenerateResourceRequests_CoresValidation(t *testing.T) {
	dev := &Devices{
		config: VNPUConfig{
			CommonWord:       "Ascend910A",
			ResourceName:     "huawei.com/Ascend910",
			ResourceCoreName: "huawei.com/Ascend910-core",
		},
	}

	tests := []struct {
		name    string
		cores   int64
		rawCore string
		wantReq bool
	}{
		{
			name:    "cores 0 accepted",
			cores:   0,
			wantReq: true,
		},
		{
			name:    "cores 50 accepted",
			cores:   50,
			wantReq: true,
		},
		{
			name:    "cores 100 accepted",
			cores:   100,
			wantReq: true,
		},
		{
			name:    "cores 101 rejected",
			cores:   101,
			wantReq: false,
		},
		{
			name:    "cores 150 rejected",
			cores:   150,
			wantReq: false,
		},
		{
			name:    "cores 200 rejected",
			cores:   200,
			wantReq: false,
		},
		{
			name:    "negative cores -1 rejected",
			cores:   -1,
			wantReq: false,
		},
		{
			name:    "fractional cores 50m rejected",
			rawCore: "50m",
			wantReq: false,
		},
		{
			name:    "fractional cores 99.1 rejected",
			rawCore: "99.1",
			wantReq: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			coreQty := *resource.NewQuantity(tt.cores, resource.DecimalSI)
			if tt.rawCore != "" {
				coreQty = resource.MustParse(tt.rawCore)
			}
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910":      resource.MustParse("1"),
						"huawei.com/Ascend910-core": coreQty,
					},
				},
			}
			req, _ := dev.GenerateResourceRequests(ctr)
			if tt.wantReq {
				assert.Equal(t, int64(1), req.Nums)
				assert.Equal(t, tt.cores, req.Coresreq)
			} else {
				assert.DeepEqual(t, req, device.ContainerDeviceRequest{})
			}
		})
	}
}

func TestFit_CoresValidation(t *testing.T) {
	dev := &Devices{
		config: VNPUConfig{
			CommonWord: "Ascend910A",
		},
	}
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
			Type:      "Ascend910A",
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
				Type:     "Ascend910A",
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
			Type:     "Ascend910A",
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
			Type:     "Ascend910A",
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

// TestDevices_Fit_HamiCoreOversellInitContainerExclusivity keeps a full-core
// init-container reservation exclusive once the plugin advertises an oversold
// budget. CollapseInitContainerUsage tracks the peak core usage and the peak
// slot count independently, so a Pod whose init container reserves the whole
// card and whose app containers then run alongside is stored as Usedcores=100
// with Slots=2, which the scheduler reconstructs as dev.Used=2.
func TestDevices_Fit_HamiCoreOversellInitContainerExclusivity(t *testing.T) {
	enableAscend = true
	cfg := []VNPUConfig{{
		CommonWord:         "Ascend910B3",
		ChipName:           "910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		Templates:          []Template{{Name: "vir05", Memory: 16384}},
	}}
	nodeInfo := &device.NodeInfo{
		ID: "node1",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			VNPUNodeSelectorAnnotation: "true",
		}}},
	}
	hamiCorePod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		VNPUModeAnnotation: VNPUModeHamiCore,
	}}}
	share := device.ContainerDeviceRequest{
		Nums: 1, Type: "Ascend910B3",
		Memreq: 8192, MemPercentagereq: 0, Coresreq: 50,
	}

	// applyUsage rebuilds node usage from a collapsed allocation the way the
	// scheduler does: slots feed Used, and the Pod is recorded on the device.
	applyUsage := func(dev *device.DeviceUsage, pi *device.PodInfo) {
		for _, podSingle := range pi.Devices {
			for _, ctrDevs := range podSingle {
				for _, cd := range ctrDevs {
					if cd.UUID != dev.ID {
						continue
					}
					dev.Used += max(cd.Slots, 1)
					dev.Usedmem += cd.Usedmem
					dev.Usedcores += cd.Usedcores
					dev.PodInfos = append(dev.PodInfos, pi)
				}
			}
		}
	}

	t.Run("init container holding the full card stays exclusive", func(t *testing.T) {
		holder := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "holder", Namespace: "default"},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init"}},
				Containers:     []corev1.Container{{Name: "app-0"}, {Name: "app-1"}},
			},
		}
		collapsed := device.CollapseInitContainerUsage(holder, device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 100}},
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 30}},
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 30}},
			},
		})
		entry := collapsed["Ascend910B3"][0][0]
		if entry.Usedcores != hamiCorePercentBase || entry.Slots != 2 {
			t.Fatalf("collapsed usage changed: Usedcores=%d Slots=%d, want %d and 2",
				entry.Usedcores, entry.Slots, hamiCorePercentBase)
		}

		held := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}
		applyUsage(held, &device.PodInfo{Pod: holder, NodeID: "node1", Devices: collapsed})
		if held.Used != 2 || held.Usedcores != hamiCorePercentBase {
			t.Fatalf("reconstructed usage changed: Used=%d Usedcores=%d, want 2 and %d",
				held.Used, held.Usedcores, hamiCorePercentBase)
		}

		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{held}, share, hamiCorePod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected the exclusive init reservation to reject a 50-core share")
		}
		if reason != "1/1 ExclusiveDeviceAllocateConflict" {
			t.Fatalf("expected ExclusiveDeviceAllocateConflict, got %s", reason)
		}
	})

	t.Run("two half-card tenants keep sharing the oversold card", func(t *testing.T) {
		shared := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}
		for _, name := range []string{"tenant-a", "tenant-b"} {
			tenant := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			}
			collapsed := device.CollapseInitContainerUsage(tenant, device.PodDevices{
				"Ascend910B3": device.PodSingleDevice{
					{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 50}},
				},
			})
			applyUsage(shared, &device.PodInfo{Pod: tenant, NodeID: "node1", Devices: collapsed})
		}
		if shared.Used != 2 || shared.Usedcores != hamiCorePercentBase {
			t.Fatalf("reconstructed usage changed: Used=%d Usedcores=%d, want 2 and %d",
				shared.Used, shared.Usedcores, hamiCorePercentBase)
		}

		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{shared}, share, hamiCorePod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected 50+50+50 to fit a 150 budget, got reason=%s", reason)
		}
	})
}

// TestDevices_Fit_HamiCoreOversellIncomingPodTotalExclusivity applies the
// same occupant rule to an incoming pod: a pod-total of 100 on one card
// cannot share oversell with another tenant, regardless of arrival order.
func TestDevices_Fit_HamiCoreOversellIncomingPodTotalExclusivity(t *testing.T) {
	enableAscend = true
	cfg := []VNPUConfig{{
		CommonWord:         "Ascend910B3",
		ChipName:           "910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		Templates:          []Template{{Name: "vir05", Memory: 16384}},
	}}
	nodeInfo := &device.NodeInfo{
		ID: "node1",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			VNPUNodeSelectorAnnotation: "true",
		}}},
	}
	hamiCorePod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		VNPUModeAnnotation: VNPUModeHamiCore,
	}}}
	share50 := device.ContainerDeviceRequest{
		Nums: 1, Type: "Ascend910B3",
		Memreq: 4096, MemPercentagereq: 0, Coresreq: 50,
	}
	applyUsage := func(dev *device.DeviceUsage, pi *device.PodInfo) {
		for _, podSingle := range pi.Devices {
			for _, ctrDevs := range podSingle {
				for _, cd := range ctrDevs {
					if cd.UUID != dev.ID {
						continue
					}
					dev.Used += max(cd.Slots, 1)
					dev.Usedmem += cd.Usedmem
					dev.Usedcores += cd.Usedcores
					dev.PodInfos = append(dev.PodInfos, pi)
				}
			}
		}
	}
	collapsedOn := func(pod *corev1.Pod, cores int64) device.PodDevices {
		return device.CollapseInitContainerUsage(pod, device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: cores}},
			},
		})
	}

	t.Run("A then B rejects B after A occupies 100 across two containers", func(t *testing.T) {
		holder := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-a", Namespace: "default"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c0"}, {Name: "c1"}}},
		}
		collapsed := device.CollapseInitContainerUsage(holder, device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 50}},
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 50}},
			},
		})
		held := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}
		applyUsage(held, &device.PodInfo{Pod: holder, NodeID: "node1", Devices: collapsed})
		if held.Usedcores != hamiCorePercentBase {
			t.Fatalf("collapsed A usage: Usedcores=%d, want %d", held.Usedcores, hamiCorePercentBase)
		}

		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{held}, share50, hamiCorePod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected B to be rejected after A already holds 100")
		}
		if reason != "1/1 ExclusiveDeviceAllocateConflict" {
			t.Fatalf("expected ExclusiveDeviceAllocateConflict, got %s", reason)
		}
	})

	t.Run("B then A admits A's first 50 and rejects A's second 50", func(t *testing.T) {
		tenantB := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-b", Namespace: "default"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		}
		held := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}
		applyUsage(held, &device.PodInfo{Pod: tenantB, NodeID: "node1", Devices: collapsedOn(tenantB, 50)})

		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{held}, share50, hamiCorePod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected A's first 50 to fit beside B, got reason=%s", reason)
		}

		// score.AddResourceUsage records the first container before Fit sees
		// the second. allocated carries that prior request so the incoming
		// occupant rule can see the pod-total of 100.
		held.Used++
		held.Usedcores += 50
		held.Usedmem += 4096
		allocated := &device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 50}},
			},
		}
		fit, _, reason = dev.Fit([]*device.DeviceUsage{held}, share50, hamiCorePod, nodeInfo, allocated)
		if fit {
			t.Fatalf("expected A's second 50 to be exclusive against B")
		}
		if reason != "1/1 ExclusiveDeviceAllocateConflict" {
			t.Fatalf("expected ExclusiveDeviceAllocateConflict, got %s", reason)
		}
	})

	t.Run("same pod can place a second 50 on an empty oversold card", func(t *testing.T) {
		held := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
			Used: 1, Usedmem: 4096, Usedcores: 50,
		}
		allocated := &device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 50}},
			},
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{held}, share50, hamiCorePod, nodeInfo, allocated)
		if !fit {
			t.Fatalf("expected the same pod's second 50 to fit, got reason=%s", reason)
		}
	})

	t.Run("in-flight same-pod usage without PodInfos is not another tenant", func(t *testing.T) {
		// Sidecar / prior containers stay on Usedcores via AddResourceUsage
		// but are not in the app-phase allocated map. They must not look like
		// another tenant or the same pod's later 50 is rejected.
		held := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
			Used: 2, Usedmem: 8192, Usedcores: 100,
		}
		allocated := &device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: 50}},
			},
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{held}, share50, hamiCorePod, nodeInfo, allocated)
		if !fit {
			t.Fatalf("expected same-pod in-flight 50+50 to fit, got reason=%s", reason)
		}
	})

	t.Run("two 50-core tenants still admit a third 50", func(t *testing.T) {
		shared := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}
		for _, name := range []string{"tenant-a", "tenant-b"} {
			tenant := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			}
			applyUsage(shared, &device.PodInfo{Pod: tenant, NodeID: "node1", Devices: collapsedOn(tenant, 50)})
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{shared}, share50, hamiCorePod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected 50+50+50 to fit a 150 budget, got reason=%s", reason)
		}
	})
}

// TestDevices_Fit_HamiCoreOversellLegacyFullCore keeps a full-core request
// exclusive on a hami-core node even when the requesting Pod carries no
// vnpu-mode annotation. Without the annotation isHAMiCore is false, so the
// budget stays at the advertised Totalcore and the base-equality arm of the
// exclusivity guard no longer holds once the plugin oversells.

// TestDevices_Fit_HamiCoreOversellSequentialInitConcurrency covers the two
// lifecycle mistakes of summing every allocated row:
//
// Ordinary init containers run one at a time, so an init container that has
// been placed has already exited when the next container is fitted. Counting its
// rows as live usage makes sequential init containers look like concurrent
// tenants and wrongly rejects a pod from an oversold card it can use.
// alwaysRestartPolicy marks a container as a sidecar (restartPolicy Always).
var alwaysRestartPolicy = corev1.ContainerRestartPolicyAlways

func TestDevices_Fit_HamiCoreOversellSequentialInitConcurrency(t *testing.T) {
	enableAscend = true
	cfg := []VNPUConfig{{
		CommonWord:         "Ascend910B3",
		ChipName:           "910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		Templates:          []Template{{Name: "vir05", Memory: 16384}},
	}}
	nodeInfo := &device.NodeInfo{
		ID: "node1",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			VNPUNodeSelectorAnnotation: "true",
		}}},
	}
	hamiCorePod := func(pod *corev1.Pod) *corev1.Pod {
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[VNPUModeAnnotation] = VNPUModeHamiCore
		return pod
	}
	share := device.ContainerDeviceRequest{
		Nums: 1, Type: "Ascend910B3",
		Memreq: 8192, MemPercentagereq: 0, Coresreq: 50,
	}
	applyTenant := func(dev *device.DeviceUsage, cores int64) {
		tenant := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant", Namespace: "default", UID: "tenant-uid"},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		}
		dev.Used++
		dev.Usedcores += cores
		dev.Usedmem += 4096
		dev.PodInfos = append(dev.PodInfos, &device.PodInfo{
			Pod:    tenant,
			NodeID: "node1",
			Devices: device.PodDevices{
				"Ascend910B3": device.PodSingleDevice{
					{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 4096, Usedcores: cores}},
				},
			},
		})
	}

	t.Run("sequential init containers are not concurrent tenants", func(t *testing.T) {
		pod := hamiCorePod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "seq-init", Namespace: "default"},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init-a"}, {Name: "init-b"}},
				Containers:     []corev1.Container{{Name: "app"}},
			},
		})
		allocated := device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 50}},
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 50}},
			},
		}
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}}, share, pod, nodeInfo, &allocated)
		if !fit {
			t.Fatalf("exited init containers must not block the app container, got reason=%s", reason)
		}
	})

	t.Run("a resident sidecar is counted while its app container is fitted", func(t *testing.T) {
		pod := hamiCorePod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "sidecar-app", Namespace: "default"},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "sc", RestartPolicy: &alwaysRestartPolicy}},
				Containers:     []corev1.Container{{Name: "app"}},
			},
		})
		allocated := device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 60}},
			},
		}
		if got := incomingHamiCoreOnDevice("dev-0", &allocated, nil, pod); got != 60 {
			t.Fatalf("a resident sidecar must be counted, got %d want 60", got)
		}
	})

	t.Run("exited ordinary init containers are not counted", func(t *testing.T) {
		pod := hamiCorePod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "seq-init", Namespace: "default"},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init-a"}, {Name: "init-b"}},
				Containers:     []corev1.Container{{Name: "app"}},
			},
		})
		allocated := device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 50}},
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 50}},
			},
		}
		if got := incomingHamiCoreOnDevice("dev-0", &allocated, nil, pod); got != 0 {
			t.Fatalf("exited ordinary init containers must not be summed, got %d want 0", got)
		}
	})

	t.Run("regular containers are concurrent with each other", func(t *testing.T) {
		pod := hamiCorePod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "two-apps", Namespace: "default"},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app-a"}, {Name: "app-b"}},
			},
		})
		allocated := device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 40}},
			},
		}
		if got := incomingHamiCoreOnDevice("dev-0", &allocated, nil, pod); got != 40 {
			t.Fatalf("app containers run together, got %d want 40", got)
		}
	})

	t.Run("a sidecar plus app reaching the base refuses another tenant", func(t *testing.T) {
		pod := hamiCorePod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "sidecar-app", Namespace: "default", UID: "incoming-uid"},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "sc", RestartPolicy: &alwaysRestartPolicy}},
				Containers:     []corev1.Container{{Name: "app"}},
			},
		})
		allocated := device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 50}},
			},
		}
		held := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}
		applyTenant(held, 50)
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{held}, share, pod, nodeInfo, &allocated)
		if fit {
			t.Fatalf("sidecar 50 + app 50 must not share with another tenant")
		}
		if reason != "1/1 ExclusiveDeviceAllocateConflict" {
			t.Fatalf("expected ExclusiveDeviceAllocateConflict, got %s", reason)
		}
	})

	t.Run("sequential inits with another tenant still admit the app", func(t *testing.T) {
		pod := hamiCorePod(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "seq-init", Namespace: "default", UID: "incoming-uid"},
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init-a"}, {Name: "init-b"}},
				Containers:     []corev1.Container{{Name: "app"}},
			},
		})
		allocated := device.PodDevices{
			"Ascend910B3": device.PodSingleDevice{
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 60}},
				{{UUID: "dev-0", Type: "Ascend910B3", Usedmem: 8192, Usedcores: 60}},
			},
		}
		held := &device.DeviceUsage{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Count: 8, Totalmem: 65536, Totalcore: 150, Health: true,
		}
		applyTenant(held, 50)
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit([]*device.DeviceUsage{held}, share, pod, nodeInfo, &allocated)
		if !fit {
			t.Fatalf("exited sequential inits must not make the pod exclusive, got reason=%s", reason)
		}
	})
}

func TestDevices_Fit_HamiCoreOversellLegacyFullCore(t *testing.T) {
	enableAscend = true
	cfg := []VNPUConfig{{
		CommonWord:         "Ascend910B3",
		ChipName:           "910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		Templates:          []Template{{Name: "vir05", Memory: 16384}},
	}}
	nodeInfo := &device.NodeInfo{
		ID: "node1",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			VNPUNodeSelectorAnnotation: "true",
		}}},
	}
	// No vnpu-mode annotation: Fit only filters hami-core pods off
	// non-hami-core nodes, so this pod still reaches a hami-core card.
	legacyPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{}}
	fullCore := device.ContainerDeviceRequest{
		Nums: 1, Type: "Ascend910B3",
		Memreq: 8192, MemPercentagereq: 0, Coresreq: 100,
	}

	partial := func(totalcore int64) []*device.DeviceUsage {
		return []*device.DeviceUsage{{
			ID: "dev-0", Index: 0, Type: "Ascend910B3",
			Used: 1, Count: 8,
			Usedmem: 8192, Totalmem: 65536,
			Usedcores: 50, Totalcore: totalcore,
			Health: true,
		}}
	}

	// Without oversell the capacity check already stops this request, which is
	// why the exclusivity guard was never exercised on the base budget.
	t.Run("advertised 100 rejects a legacy full-core request on capacity", func(t *testing.T) {
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit(partial(100), fullCore, legacyPod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected a partially used card to reject a full-core request")
		}
		if reason != "1/1 CardInsufficientCore" {
			t.Fatalf("expected CardInsufficientCore, got %s", reason)
		}
	})

	t.Run("advertised 150 still rejects a legacy full-core request", func(t *testing.T) {
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		fit, _, reason := dev.Fit(partial(150), fullCore, legacyPod, nodeInfo, &device.PodDevices{})
		if fit {
			t.Fatalf("expected oversell to keep a full-core request exclusive")
		}
		if reason != "1/1 ExclusiveDeviceAllocateConflict" {
			t.Fatalf("expected ExclusiveDeviceAllocateConflict, got %s", reason)
		}
	})

	t.Run("advertised 150 still admits a legacy partial request", func(t *testing.T) {
		dev := InitDevices(VNPUs{HamiVnpuCore: true, Configs: cfg})[0]
		share := fullCore
		share.Coresreq = 50
		fit, _, reason := dev.Fit(partial(150), share, legacyPod, nodeInfo, &device.PodDevices{})
		if !fit {
			t.Fatalf("expected 50+50 to fit a 150 budget, got reason=%s", reason)
		}
	})
}

// Test_InitDevices_GlobalOverwriteEnvPropagation verifies the global vnpus
// overwriteEnv and runtimeClassName settings reach every Devices instance.
func Test_InitDevices_GlobalOverwriteEnvPropagation(t *testing.T) {
	chip := VNPUConfig{
		ChipName:           "910A",
		CommonWord:         "Ascend910A",
		ResourceName:       "huawei.com/Ascend910A",
		ResourceMemoryName: "huawei.com/Ascend910A-memory",
	}
	enable := true
	defer func() { enableAscend = enable }()
	enableAscend = true

	devs := InitDevices(VNPUs{
		OverwriteEnv:     true,
		RuntimeClassName: "ascend-rc",
		Configs:          []VNPUConfig{chip},
	})
	assert.Assert(t, len(devs) == 1, "expected one device")
	assert.Equal(t, devs[0].overwriteEnv, true)
	assert.Equal(t, devs[0].runtimeClassName, "ascend-rc")
}

// An empty inventory is a valid answer: the scheduler then drops the node's
// cached devices instead of keeping them as it does on a decode error.
func TestGetNodeDevicesEmptyInventory(t *testing.T) {
	dev := Devices{}
	for _, encoded := range []string{"[]", "[null]", "null"} {
		got, err := dev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "node-empty",
			Annotations: map[string]string{dev.nodeRegisterAnno: encoded},
		}})
		assert.NilError(t, err, "annotation %q", encoded)
		assert.Equal(t, len(got), 0)
	}
	_, err := dev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "node-invalid",
		Annotations: map[string]string{dev.nodeRegisterAnno: "invalid"},
	}})
	assert.Assert(t, err != nil)
}

func Test_GenerateResourceRequests_NonIntegerMemory(t *testing.T) {
	dev := Devices{config: VNPUConfig{
		CommonWord:         "Ascend910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceCoreName:   "huawei.com/Ascend910B3-core",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		MemoryCapacity:     65536,
	}}
	for _, raw := range []string{"100m", "1.5", "1e19"} {
		t.Run(raw, func(t *testing.T) {
			ctr := &corev1.Container{
				Name: "c",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-memory": resource.MustParse(raw),
					},
				},
			}
			got, err := dev.GenerateResourceRequests(ctr)
			assert.ErrorContains(t, err, "is not a plain integer")
			assert.Equal(t, got, device.ContainerDeviceRequest{})
		})
	}
	for _, tc := range []struct {
		raw      string
		wantMem  int64
		wantMemP int64
	}{
		{raw: "0m", wantMem: 0, wantMemP: 100},
		{raw: "1000m", wantMem: 1, wantMemP: 0},
		{raw: "1.0", wantMem: 1, wantMemP: 0},
	} {
		t.Run("exact-"+tc.raw, func(t *testing.T) {
			ctr := &corev1.Container{
				Name: "c",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-memory": resource.MustParse(tc.raw),
					},
				},
			}
			got, err := dev.GenerateResourceRequests(ctr)
			assert.NilError(t, err)
			assert.Equal(t, got.Memreq, tc.wantMem)
			assert.Equal(t, got.MemPercentagereq, tc.wantMemP)
		})
	}
}

func Test_MutateAdmission_RejectsFractionalMemory(t *testing.T) {
	dev := Devices{config: VNPUConfig{
		CommonWord:         "Ascend910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceCoreName:   "huawei.com/Ascend910B3-core",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		MemoryAllocatable:  65536,
		MemoryCapacity:     65536,
	}}
	for _, raw := range []string{"100m", "1.5"} {
		t.Run(raw, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}
			ctr := &corev1.Container{
				Name: "c",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"huawei.com/Ascend910B3":        resource.MustParse("1"),
						"huawei.com/Ascend910B3-memory": resource.MustParse(raw),
					},
				},
			}
			ok, err := dev.MutateAdmission(ctr, pod)
			assert.Equal(t, ok, false)
			assert.ErrorContains(t, err, "is not a plain integer")
		})
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p-ok", Namespace: "default"}}
	ctr := &corev1.Container{
		Name: "c",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"huawei.com/Ascend910B3":        resource.MustParse("1"),
				"huawei.com/Ascend910B3-memory": resource.MustParse("1024"),
			},
		},
	}
	ok, err := dev.MutateAdmission(ctr, pod)
	assert.NilError(t, err)
	assert.Equal(t, ok, true)
}

// Kubernetes sets no limit from a request, so memory given only in requests has
// to be read there. It used to be replaced with the whole card.
func Test_MutateAdmission_MemoryOnlyInRequests(t *testing.T) {
	const memory = corev1.ResourceName("huawei.com/Ascend910B3-memory")
	dev := Devices{config: VNPUConfig{
		CommonWord:         "Ascend910B3",
		ResourceName:       "huawei.com/Ascend910B3",
		ResourceMemoryName: string(memory),
		MemoryAllocatable:  65536,
		MemoryCapacity:     65536,
	}}
	container := func(raw string) *corev1.Container {
		return &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{
			Limits:   corev1.ResourceList{"huawei.com/Ascend910B3": resource.MustParse("1")},
			Requests: corev1.ResourceList{memory: resource.MustParse(raw)},
		}}
	}

	_, err := dev.MutateAdmission(container("100m"), &corev1.Pod{})
	assert.ErrorContains(t, err, "is not a plain integer")

	ctr := container("1024")
	_, err = dev.MutateAdmission(ctr, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, ctr.Resources.Limits.Name(memory, resource.DecimalSI).Value(), int64(1024))
	assert.Equal(t, ctr.Resources.Requests.Name(memory, resource.DecimalSI).Value(), int64(1024))
}

// Cards that share a network must win under both node policies.
func Test_ScoreNode_PrefersOneNetwork(t *testing.T) {
	dev := &Devices{config: VNPUConfig{CommonWord: Ascend910CType}}
	score := func(policy util.SchedulerPolicyName, networks ...float64) float32 {
		var ctr device.ContainerDevices
		for _, id := range networks {
			ctr = append(ctr, device.ContainerDevice{CustomInfo: map[string]any{"NetworkID": id}})
		}
		return dev.ScoreNode(&corev1.Node{}, device.PodSingleDevice{ctr}, nil, policy.String())
	}
	binpack, spread := util.NodeSchedulerPolicyBinpack, util.NodeSchedulerPolicySpread
	assert.Assert(t, score(binpack, 0, 0) > score(binpack, 0, 1), "binpack takes the highest score")
	assert.Assert(t, score(spread, 0, 0) < score(spread, 0, 1), "spread takes the lowest score")
}
