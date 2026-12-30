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

package enflame

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"strings"
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestEnflameDevices_CheckHealth(t *testing.T) {
	// CheckHealth remembers each node's register annotation for the whole
	// process. Forget these nodes before and after the test, or a second run
	// (go test -count=2) sees them as already registered.
	for _, name := range []string{"enflame-health-none", "enflame-health-count-only", "enflame-health-mem", "enflame-health-core"} {
		device.ForgetRegisteredDevices(EnflameVGCUCommonWord, name)
		t.Cleanup(func() { device.ForgetRegisteredDevices(EnflameVGCUCommonWord, name) })
	}
	InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	dev := &EnflameDevices{}
	oneCard := `{"devices":[{"index":"0","minor":"0","capacity":6}],"profiles":{"1g.6gb":"0"}}`
	twoCards := `{"devices":[{"index":"0","minor":"0","capacity":6},{"index":"1","minor":"1","capacity":6}],"profiles":{"1g.6gb":"0"}}`

	node := func(name string, mem, core int64, capacity string) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}},
			Status:     corev1.NodeStatus{Allocatable: corev1.ResourceList{}},
		}
		if capacity != "" {
			n.Annotations[GCUDrsCapacity] = capacity
		}
		if mem > 0 {
			n.Status.Allocatable[corev1.ResourceName(EnflameResourceNameGCUMemory)] = *resource.NewQuantity(mem, resource.DecimalSI)
		}
		if core > 0 {
			n.Status.Allocatable[corev1.ResourceName(EnflameResourceNameGCUCore)] = *resource.NewQuantity(core, resource.DecimalSI)
		}
		return n
	}

	healthy, needUpdate := dev.CheckHealth(EnflameVGCUCommonWord, node("enflame-health-none", 0, 0, oneCard))
	assert.Equal(t, healthy, false)
	assert.Equal(t, needUpdate, false)

	countOnly := node("enflame-health-count-only", 0, 0, oneCard)
	countOnly.Status.Allocatable[corev1.ResourceName(EnflameResourceNameDRSGCU)] = *resource.NewQuantity(2, resource.DecimalSI)
	healthy, needUpdate = dev.CheckHealth(EnflameVGCUCommonWord, countOnly)
	assert.Equal(t, healthy, false)
	assert.Equal(t, needUpdate, false)

	present := node("enflame-health-mem", 40960, 0, oneCard)
	healthy, needUpdate = dev.CheckHealth(EnflameVGCUCommonWord, present)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, true)
	healthy, needUpdate = dev.CheckHealth(EnflameVGCUCommonWord, present)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, false)

	present.Annotations[GCUDrsCapacity] = twoCards
	healthy, needUpdate = dev.CheckHealth(EnflameVGCUCommonWord, present)
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, true)

	healthy, needUpdate = dev.CheckHealth(EnflameVGCUCommonWord, node("enflame-health-core", 0, 100, oneCard))
	assert.Equal(t, healthy, true)
	assert.Equal(t, needUpdate, true)
}

func TestGetNodeDevices_DRSAnnotation(t *testing.T) {
	InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	dev := &EnflameDevices{}
	node := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
			Annotations: map[string]string{
				GCUDrsCapacity: `{"devices":[{"index":"0","minor":"0","capacity":6}],"profiles":{"1g.6gb":"0","3g.20gb":"1","6g.40gb":"2"}}`,
			},
		},
	}

	got, err := dev.GetNodeDevices(node)
	assert.NilError(t, err)
	assert.Equal(t, len(got), 1)
	assert.Equal(t, got[0].Type, EnflameVGCUDevice)
	assert.Equal(t, got[0].Devmem, int64(40960))
	assert.Equal(t, got[0].Count, int64(6))
	assert.Equal(t, got[0].CustomInfo["minor"], "0")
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
					Type: EnflameVGCUDevice,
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
					Type: "test123",
				},
			},
			want1: false,
			want2: false,
			want3: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dev := EnflameDevices{}
			result1, result2, result3 := dev.checkType(test.args.annos, test.args.d, test.args.n)
			assert.Equal(t, result1, test.want1)
			assert.Equal(t, result2, test.want2)
			assert.Equal(t, result3, test.want3)
		})
	}
}

func TestGenerateResourceRequests(t *testing.T) {
	InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	config := EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	}
	dev := InitEnflameDevice(config)
	container := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"enflame.com/drs-gcu": resource.MustParse("3"),
			},
		},
	}
	req, _ := dev.GenerateResourceRequests(container)
	assert.Equal(t, req.Nums, int64(1))
	assert.Equal(t, req.Memreq, int64(3))
	assert.Equal(t, req.MemPercentagereq, enflameRequestModeDirect)
	assert.Equal(t, req.Type, EnflameVGCUDevice)
}

func TestGenerateResourceRequests_ByMemoryCore(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	container := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"enflame.com/gcu-memory": resource.MustParse("20480"),
				"enflame.com/gcu-core":   resource.MustParse("40"),
			},
		},
	}
	req, _ := dev.GenerateResourceRequests(container)
	assert.Equal(t, req.Nums, int64(1))
	assert.Equal(t, req.Type, EnflameVGCUDevice)
	assert.Equal(t, req.Memreq, int64(20480))
	assert.Equal(t, req.Coresreq, int64(40))
	assert.Equal(t, req.MemPercentagereq, enflameRequestModeBySpec)
}

func TestFit_SelectProfileByRequest(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	devices := []*device.DeviceUsage{
		{
			ID:       "node-a-enflame-drs-0",
			Index:    0,
			Count:    6,
			Used:     0,
			Totalmem: 40960,
			Type:     EnflameVGCUDevice,
			Health:   true,
			CustomInfo: map[string]any{
				"minor": "0",
				"index": "0",
				"profiles": map[string]string{
					"1g.6gb":  "0",
					"3g.20gb": "1",
					"6g.40gb": "2",
				},
			},
		},
	}
	req := device.ContainerDeviceRequest{
		Nums:   1,
		Type:   EnflameVGCUDevice,
		Memreq: 3,
	}
	fit, result, reason := dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true)
	assert.Equal(t, reason, "")
	assert.Equal(t, len(result[EnflameVGCUDevice]), 1)
	assert.Equal(t, result[EnflameVGCUDevice][0].Usedmem, int64(20480))
	assert.Equal(t, result[EnflameVGCUDevice][0].Usedcores, int64(50))
	assert.Equal(t, result[EnflameVGCUDevice][0].CustomInfo["profileName"], "3g.20gb")
	assert.Equal(t, result[EnflameVGCUDevice][0].CustomInfo["profileID"], "1")
}

func TestFit_SelectProfileByMemoryCoreRequest(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	devices := []*device.DeviceUsage{
		{
			ID:       "node-a-enflame-drs-0",
			Index:    0,
			Count:    6,
			Used:     0,
			Totalmem: 40960,
			Type:     EnflameVGCUDevice,
			Health:   true,
			CustomInfo: map[string]any{
				"minor": "0",
				"index": "0",
				"profiles": map[string]string{
					"1g.6gb":  "0",
					"3g.20gb": "1",
					"6g.40gb": "2",
				},
			},
		},
	}
	req := device.ContainerDeviceRequest{
		Nums:             1,
		Type:             EnflameVGCUDevice,
		Memreq:           20480, // MiB -> 20GB
		Coresreq:         40,    // 40% core requirement
		MemPercentagereq: enflameRequestModeBySpec,
	}
	fit, result, reason := dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, true)
	assert.Equal(t, reason, "")
	assert.Equal(t, len(result[EnflameVGCUDevice]), 1)
	assert.Equal(t, result[EnflameVGCUDevice][0].Usedmem, int64(20480))
	assert.Equal(t, result[EnflameVGCUDevice][0].Usedcores, int64(50))
	assert.Equal(t, result[EnflameVGCUDevice][0].CustomInfo["profileName"], "3g.20gb")
	assert.Equal(t, result[EnflameVGCUDevice][0].CustomInfo["profileID"], "1")
}

func TestMutateAdmission_ByMemoryCoreAPI(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	container := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"enflame.com/gcu-memory": resource.MustParse("20480"),
				"enflame.com/gcu-core":   resource.MustParse("50"),
			},
		},
	}
	found, err := dev.MutateAdmission(container, &corev1.Pod{})
	assert.NilError(t, err)
	assert.Equal(t, found, true)
}

func TestFit_ProfileNotFound(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	devices := []*device.DeviceUsage{
		{
			ID:       "node-a-enflame-drs-0",
			Index:    0,
			Count:    6,
			Used:     0,
			Totalmem: 40960,
			Type:     EnflameVGCUDevice,
			CustomInfo: map[string]any{
				"minor": "0",
				"index": "0",
				"profiles": map[string]string{
					"1g.6gb": "0",
				},
			},
		},
	}
	req := device.ContainerDeviceRequest{
		Nums:   1,
		Type:   EnflameVGCUDevice,
		Memreq: 3,
	}
	fit, _, reason := dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, strings.Contains(reason, "ModeNotFit"))
}

// TestFit_RespectsCoreQuota checks that Fit enforces a namespace ResourceQuota
// on enflame.com/gcu-core. The 3g.20gb profile costs 50% of the card's cores.
func TestFit_RespectsCoreQuota(t *testing.T) {
	oldDevices := device.DevicesMap
	oldRequests, oldSupport := maps.Clone(device.InRequestDevices), maps.Clone(device.SupportDevices)
	t.Cleanup(func() {
		device.DevicesMap = oldDevices
		device.InRequestDevices, device.SupportDevices = oldRequests, oldSupport
	})
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	device.DevicesMap = map[string]device.Devices{EnflameVGCUDevice: dev}

	// An earlier container of the same pod already holds a 50% profile.
	earlierContainer := device.PodDevices{EnflameVGCUDevice: device.PodSingleDevice{
		{{UUID: "node-a-enflame-drs-0", Type: EnflameVGCUDevice, Usedmem: 20480, Usedcores: 50}},
	}}

	tests := []struct {
		name      string
		coreLimit int64
		allocated device.PodDevices
		wantFit   bool
	}{
		{name: "core quota has room for the profile", coreLimit: 100, wantFit: true},
		{name: "core quota smaller than the profile", coreLimit: 25, wantFit: false},
		{name: "profile alone fits the core quota", coreLimit: 75, wantFit: true},
		{name: "earlier container uses up the core quota", coreLimit: 75, allocated: earlierContainer, wantFit: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "enflame-quota-" + tt.name}}
			quota := &corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "core-quota", Namespace: pod.Namespace},
				Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
					corev1.ResourceName("limits." + EnflameResourceNameGCUCore): *resource.NewQuantity(tt.coreLimit, resource.DecimalSI),
				}},
			}
			device.NewQuotaManager().AddQuota(quota)
			t.Cleanup(func() { device.GetLocalCache().DelQuota(quota) })

			devices := []*device.DeviceUsage{
				{
					ID:       "node-a-enflame-drs-0",
					Index:    0,
					Count:    6,
					Totalmem: 40960,
					Type:     EnflameVGCUDevice,
					Health:   true,
					CustomInfo: map[string]any{
						"minor": "0",
						"index": "0",
						"profiles": map[string]string{
							"1g.6gb":  "0",
							"3g.20gb": "1",
							"6g.40gb": "2",
						},
					},
				},
			}
			req := device.ContainerDeviceRequest{Nums: 1, Type: EnflameVGCUDevice, Memreq: 3}

			allocated := tt.allocated
			if allocated == nil {
				allocated = device.PodDevices{}
			}
			fit, result, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &allocated)
			var gotCores int64
			if len(result[EnflameVGCUDevice]) > 0 {
				gotCores = result[EnflameVGCUDevice][0].Usedcores
			}
			t.Logf("core quota limit=%d, profile core cost=%d, fit=%v, reason=%q", tt.coreLimit, gotCores, fit, reason)
			assert.Equal(t, fit, tt.wantFit, "reason: %q", reason)
			if !tt.wantFit {
				assert.Assert(t, strings.Contains(reason, common.ResourceQuotaNotFit), "reason: %q", reason)
			}
		})
	}
}

func TestFit_MutexRejectsUsedDevice(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	devices := []*device.DeviceUsage{
		{
			ID: "node-a-enflame-drs-0",
			// 5 of 6 slices free, so the 3-slice profile clears the slice guard
			// and the mutex check is the binding constraint.
			Index:    0,
			Count:    6,
			Used:     1,
			Totalmem: 40960,
			Type:     EnflameVGCUDevice,
			Health:   true,
			CustomInfo: map[string]any{
				"minor": "0",
				"index": "0",
				"profiles": map[string]string{
					"1g.6gb":  "0",
					"3g.20gb": "1",
					"6g.40gb": "2",
				},
			},
		},
	}
	req := device.ContainerDeviceRequest{
		Nums:   1,
		Type:   EnflameVGCUDevice,
		Memreq: 3,
	}
	annos := map[string]string{"hami.io/gpu-scheduler-policy": "mutex"}
	fit, _, reason := dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annos}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Equal(t, reason, "1/1 ExclusiveDeviceAllocateConflict")
}

func TestFit_UnhealthyDeviceRejected(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	devices := []*device.DeviceUsage{
		{
			ID:       "node-a-enflame-drs-0",
			Index:    0,
			Count:    6,
			Used:     0,
			Totalmem: 40960,
			Type:     EnflameVGCUDevice,
			Health:   false,
			CustomInfo: map[string]any{
				"minor": "0",
				"index": "0",
				"profiles": map[string]string{
					"1g.6gb":  "0",
					"3g.20gb": "1",
					"6g.40gb": "2",
				},
			},
		},
	}
	req := device.ContainerDeviceRequest{
		Nums:   1,
		Type:   EnflameVGCUDevice,
		Memreq: 3,
	}
	fit, _, reason := dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Assert(t, strings.Contains(reason, "CardNotHealth"))
}

func TestPatchAnnotations_DRSFields(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "pod-gcu-example1"},
			},
		},
	}
	annoInput := map[string]string{}
	podDevices := device.PodDevices{
		EnflameVGCUDevice: {
			{
				{
					Idx:       0,
					UUID:      "node-a-enflame-drs-0",
					Type:      EnflameVGCUDevice,
					Usedmem:   20480,
					Usedcores: 50,
					CustomInfo: map[string]any{
						"minor":       "0",
						"index":       "0",
						"profileName": "3g.20gb",
						"profileID":   "1",
						"drsSlice":    3,
					},
				},
			},
		},
	}

	got := dev.PatchAnnotations(pod, &annoInput, podDevices)
	assert.Assert(t, strings.Contains(got[device.SupportDevices[EnflameVGCUDevice]], ",20480,50"))
	assert.Equal(t, got[PodHasAssignedGCU], "false")
	assert.Equal(t, got[PodAssignedGCUIdx], "0")
	assert.Equal(t, got[PodAssignedGCUMin], "0")
	assert.Equal(t, got[PodRequestGCUSize], "3")
	assert.Assert(t, got[PodAssignedGCUTime] != "")
	assert.Assert(t, got[AssignedContainers] != "")

	assigned := map[string]assignedContainerInfo{}
	err := json.Unmarshal([]byte(got[AssignedContainers]), &assigned)
	assert.NilError(t, err)
	assert.Equal(t, assigned["pod-gcu-example1"].Allocated, false)
	assert.Equal(t, assigned["pod-gcu-example1"].Request, int64(3))
	assert.Equal(t, assigned["pod-gcu-example1"].ProfileName, "3g.20gb")
	assert.Equal(t, assigned["pod-gcu-example1"].ProfileID, "1")
}

func TestAddResourceUsage_AccumulatesSlices(t *testing.T) {
	dev := &EnflameDevices{}
	n := &device.DeviceUsage{}
	ctr := &device.ContainerDevice{
		CustomInfo: map[string]any{"drsSlice": 3},
	}

	err := dev.AddResourceUsage(&corev1.Pod{}, n, ctr)
	assert.NilError(t, err)
	assert.Equal(t, n.Used, int64(3))

	err = dev.AddResourceUsage(&corev1.Pod{}, n, ctr)
	assert.NilError(t, err)
	assert.Equal(t, n.Used, int64(6))
}

func TestParseDRSCapacity_RejectsNaNAndInf(t *testing.T) {
	_, err := parseDRSCapacity(math.NaN())
	assert.Assert(t, err != nil)

	_, err = parseDRSCapacity(math.Inf(1))
	assert.Assert(t, err != nil)

	_, err = parseDRSCapacity(1e300)
	assert.Assert(t, err != nil)

	capacity, err := parseDRSCapacity(float64(42))
	assert.NilError(t, err)
	assert.Equal(t, capacity, int64(42))

	capacity, err = parseDRSCapacity("2147483648")
	assert.NilError(t, err)
	assert.Equal(t, capacity, int64(2147483648))
}

func TestReadCustomInfoInt_RejectsNaNAndInf(t *testing.T) {
	assert.Equal(t, readCustomInfoInt(map[string]any{"k": math.NaN()}, "k"), int64(0))
	assert.Equal(t, readCustomInfoInt(map[string]any{"k": math.Inf(-1)}, "k"), int64(0))
	assert.Equal(t, readCustomInfoInt(map[string]any{"k": 1e300}, "k"), int64(0))
	assert.Equal(t, readCustomInfoInt(map[string]any{"k": float64(7)}, "k"), int64(7))
	assert.Equal(t, readCustomInfoInt(map[string]any{"k": "7"}, "k"), int64(7))
}

func TestAddResourceUsage_ReadsSliceString(t *testing.T) {
	dev := &EnflameDevices{}
	n := &device.DeviceUsage{}
	ctr := &device.ContainerDevice{
		CustomInfo: map[string]any{"drsSlice": "2147483648"},
	}

	err := dev.AddResourceUsage(&corev1.Pod{}, n, ctr)
	assert.NilError(t, err)
	assert.Equal(t, n.Used, int64(2147483648))
}

func TestFit_OversizedProfileRejected(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	devices := []*device.DeviceUsage{
		{
			ID:       "node-a-enflame-drs-0",
			Index:    0,
			Count:    6,
			Used:     0,
			Totalmem: 40960,
			Type:     EnflameVGCUDevice,
			CustomInfo: map[string]any{
				"minor":    "0",
				"index":    "0",
				"profiles": map[string]string{"4294967299g.4294967299gb": "0"},
			},
		},
	}
	req := device.ContainerDeviceRequest{Nums: 1, Type: EnflameVGCUDevice, Memreq: 3, MemPercentagereq: 101}
	fit, result, _ := dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Equal(t, len(result[EnflameVGCUDevice]), 0)

	devices[0].CustomInfo["profiles"] = map[string]string{"4294967299g.20gb": "0"}
	fit, result, _ = dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Equal(t, len(result[EnflameVGCUDevice]), 0)

	devices[0].CustomInfo["profiles"] = map[string]string{"2g.4294967299gb": "0"}
	fit, result, _ = dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Equal(t, len(result[EnflameVGCUDevice]), 0)

	devices[0].CustomInfo["maxSlice"] = "1"
	devices[0].CustomInfo["profiles"] = map[string]string{"2147483647g.20gb": "0"}
	fit, result, _ = dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Equal(t, len(result[EnflameVGCUDevice]), 0)

	// MemoryGB above MaxInt64/1024. Multiplying by 1024 would wrap negative and
	// the card would look large enough.
	devices[0].CustomInfo["maxSlice"] = ""
	devices[0].CustomInfo["profiles"] = map[string]string{"1g.9007199254740992gb": "0"}
	fit, result, _ = dev.Fit(devices, req, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}}, &device.NodeInfo{}, &device.PodDevices{})
	assert.Equal(t, fit, false)
	assert.Equal(t, len(result[EnflameVGCUDevice]), 0)
}

func TestAddResourceUsage_RejectsOverflow(t *testing.T) {
	dev := &EnflameDevices{}
	n := &device.DeviceUsage{Used: math.MaxInt64}
	ctr := &device.ContainerDevice{Slots: 1}

	err := dev.AddResourceUsage(&corev1.Pod{}, n, ctr)
	assert.Assert(t, err != nil)
	assert.Equal(t, n.Used, int64(math.MaxInt64))
}

func Test_GenerateResourceRequests_CoresValidation(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})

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
						"enflame.com/gcu-memory": resource.MustParse("20480"),
						"enflame.com/gcu-core":   coreQty,
					},
				},
			}
			req, _ := dev.GenerateResourceRequests(ctr)
			if tt.wantReq {
				assert.Equal(t, req.Nums, int64(1))
				assert.Equal(t, req.Coresreq, tt.cores)
			} else {
				assert.Equal(t, req.Nums, int64(0))
			}
		})
	}
}

func Test_GenerateResourceRequests_InvalidDRSAndMemoryFailClosed(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})

	tests := []struct {
		name    string
		limits  corev1.ResourceList
		wantQty string
	}{
		{
			name: "negative drs-gcu count",
			limits: corev1.ResourceList{
				"enflame.com/drs-gcu": resource.MustParse("-1"),
			},
			wantQty: "-1",
		},
		{
			name: "zero gcu-memory",
			limits: corev1.ResourceList{
				"enflame.com/gcu-memory": resource.MustParse("0"),
			},
			wantQty: "0",
		},
		{
			name: "negative gcu-memory",
			limits: corev1.ResourceList{
				"enflame.com/gcu-memory": resource.MustParse("-1"),
			},
			wantQty: "-1",
		},
		{
			name: "fractional gcu-memory",
			limits: corev1.ResourceList{
				"enflame.com/gcu-memory": resource.MustParse("500m"),
			},
			wantQty: "500m",
		},
		{
			name: "int64-overflow gcu-memory",
			limits: corev1.ResourceList{
				"enflame.com/gcu-memory": resource.MustParse("1e19"),
			},
			wantQty: "10e18",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctr := &corev1.Container{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: tt.limits,
				},
			}
			req, err := dev.GenerateResourceRequests(ctr)
			var invalidErr *device.ErrInvalidDeviceRequest
			assert.Assert(t, errors.As(err, &invalidErr), "expected ErrInvalidDeviceRequest, got %v", err)
			assert.Assert(t, strings.Contains(invalidErr.Reason, tt.wantQty), "expected %q in reason %q", tt.wantQty, invalidErr.Reason)
			assert.Equal(t, req.Nums, int64(0))
		})
	}
}

func TestMutateAdmission_CoresValidation(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})

	tests := []struct {
		name      string
		cores     string
		wantValid bool
	}{
		{name: "0 cores accepted", cores: "0", wantValid: true},
		{name: "50 cores accepted", cores: "50", wantValid: true},
		{name: "100 cores accepted", cores: "100", wantValid: true},
		{name: "-1 cores rejected", cores: "-1", wantValid: false},
		{name: "101 cores rejected", cores: "101", wantValid: false},
		{name: "50m cores rejected", cores: "50m", wantValid: false},
		{name: "99.1 cores rejected", cores: "99.1", wantValid: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"enflame.com/gcu-core": resource.MustParse(tt.cores),
					},
				},
			}
			_, err := dev.MutateAdmission(ctr, &corev1.Pod{})
			if tt.wantValid {
				assert.NilError(t, err)
			} else {
				assert.ErrorContains(t, err, "must be in range [0,100]")
			}
		})
	}
}

func TestFit_CoresValidation(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
	}

	t.Run("empty devices with invalid coresreq returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{
			Nums:     1,
			Type:     EnflameVGCUDevice,
			Memreq:   1024,
			Coresreq: 150,
		}
		ok, _, reason := dev.Fit([]*device.DeviceUsage{}, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, ok, false)
		assert.Equal(t, reason, "core limit out of range")
	})

	t.Run("negative coresreq with empty devices returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{
			Nums:     1,
			Type:     EnflameVGCUDevice,
			Memreq:   1024,
			Coresreq: -1,
		}
		ok, _, reason := dev.Fit([]*device.DeviceUsage{}, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, ok, false)
		assert.Equal(t, reason, "core limit out of range")
	})
}

// An empty DRS inventory is a valid answer: the scheduler then drops the
// node's cached cards instead of keeping them as it does on a decode error.
func TestGetNodeDevices_DRSEmptyInventory(t *testing.T) {
	dev := &EnflameDevices{}
	for _, encoded := range []string{
		`{"devices":[],"profiles":{"1g.6gb":"0"}}`,
		`{"devices":[],"profiles":{}}`,
		`{"devices":[]}`,
		`{}`,
	} {
		got, err := dev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "node-empty",
			Annotations: map[string]string{GCUDrsCapacity: encoded},
		}})
		assert.NilError(t, err, "annotation %q", encoded)
		assert.Equal(t, len(got), 0)
	}
	for _, encoded := range []string{
		"invalid",
		`{"devices":[],"profiles":{"bogus":"0"}}`,
	} {
		_, err := dev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "node-invalid",
			Annotations: map[string]string{GCUDrsCapacity: encoded},
		}})
		assert.Assert(t, err != nil, "annotation %q", encoded)
	}
}

func TestParseProfilesFromCustomInfo(t *testing.T) {
	tests := []struct {
		name       string
		customInfo map[string]any
		want       map[string]string
	}{
		{
			name:       "nil customInfo returns empty map",
			customInfo: nil,
			want:       map[string]string{},
		},
		{
			name:       "missing profiles key returns empty map",
			customInfo: map[string]any{"other": "value"},
			want:       map[string]string{},
		},
		{
			name: "map[string]string is returned as-is",
			customInfo: map[string]any{
				"profiles": map[string]string{"1g.6gb": "0", "2g.12gb": "1"},
			},
			want: map[string]string{"1g.6gb": "0", "2g.12gb": "1"},
		},
		{
			name: "map[string]any keeps string values and skips non-strings",
			customInfo: map[string]any{
				"profiles": map[string]any{"1g.6gb": "0", "bad": 42},
			},
			want: map[string]string{"1g.6gb": "0"},
		},
		{
			name:       "unexpected type returns empty map",
			customInfo: map[string]any{"profiles": []string{"1g.6gb"}},
			want:       map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseProfilesFromCustomInfo(tt.customInfo)
			assert.DeepEqual(t, got, tt.want)
		})
	}
}

func TestParseDRSCapacity(t *testing.T) {
	tests := []struct {
		name    string
		raw     any
		want    int64
		wantErr bool
	}{
		{name: "valid float64", raw: float64(6), want: 6},
		{name: "NaN float64 errors", raw: math.NaN(), wantErr: true},
		{name: "overflow float64 errors", raw: math.Inf(1), wantErr: true},
		{name: "int", raw: int(4), want: 4},
		{name: "int32", raw: int32(8), want: 8},
		{name: "int64", raw: int64(12), want: 12},
		{name: "trimmed numeric string", raw: " 16 ", want: 16},
		{name: "non-numeric string errors", raw: "abc", wantErr: true},
		{name: "unknown type errors", raw: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDRSCapacity(tt.raw)
			if tt.wantErr {
				assert.Assert(t, err != nil)
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestNormalizeMemoryRequestToGB(t *testing.T) {
	tests := []struct {
		name               string
		rawMemory          int64
		maxProfileMemoryGB int64
		want               int64
	}{
		{name: "non-positive request returns 0", rawMemory: 0, maxProfileMemoryGB: 24, want: 0},
		{name: "negative request returns 0", rawMemory: -10, maxProfileMemoryGB: 24, want: 0},
		{name: "non-positive maxProfile returns raw", rawMemory: 8, maxProfileMemoryGB: 0, want: 8},
		{name: "overflow guard on maxProfile returns raw", rawMemory: 8, maxProfileMemoryGB: math.MaxInt64, want: 8},
		{name: "request within 2x maxProfile stays GB", rawMemory: 24, maxProfileMemoryGB: 24, want: 24},
		{name: "request at exact 2x maxProfile boundary stays GB", rawMemory: 48, maxProfileMemoryGB: 24, want: 48},
		{name: "request just above 2x maxProfile converts MiB with ceil", rawMemory: 49, maxProfileMemoryGB: 24, want: 1},
		{name: "request above 2x maxProfile converts MiB with ceil", rawMemory: 1500, maxProfileMemoryGB: 24, want: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, normalizeMemoryRequestToGB(tt.rawMemory, tt.maxProfileMemoryGB), tt.want)
		})
	}
}

func TestReadCustomInfoHelpers(t *testing.T) {
	t.Run("readCustomInfoString", func(t *testing.T) {
		assert.Equal(t, readCustomInfoString(nil, "k"), "")
		assert.Equal(t, readCustomInfoString(map[string]any{}, "k"), "")
		assert.Equal(t, readCustomInfoString(map[string]any{"k": "val"}, "k"), "val")
		assert.Equal(t, readCustomInfoString(map[string]any{"k": int(7)}, "k"), "7")
		assert.Equal(t, readCustomInfoString(map[string]any{"k": int32(8)}, "k"), "8")
		assert.Equal(t, readCustomInfoString(map[string]any{"k": int64(9)}, "k"), "9")
		assert.Equal(t, readCustomInfoString(map[string]any{"k": float64(10)}, "k"), "10")
		assert.Equal(t, readCustomInfoString(map[string]any{"k": true}, "k"), "true")
	})

	t.Run("readCustomInfoInt", func(t *testing.T) {
		assert.Equal(t, readCustomInfoInt(nil, "k"), int64(0))
		assert.Equal(t, readCustomInfoInt(map[string]any{}, "k"), int64(0))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": int(7)}, "k"), int64(7))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": int32(8)}, "k"), int64(8))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": int64(9)}, "k"), int64(9))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": float64(10)}, "k"), int64(10))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": math.NaN()}, "k"), int64(0))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": " 11 "}, "k"), int64(11))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": "bad"}, "k"), int64(0))
		assert.Equal(t, readCustomInfoInt(map[string]any{"k": true}, "k"), int64(0))
	})
}

func TestContainerNameByIndex(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init-0"}},
			Containers:     []corev1.Container{{Name: "app-0"}, {Name: "app-1"}},
		},
	}

	assert.Equal(t, containerNameByIndex(nil, 2), "container-2")
	assert.Equal(t, containerNameByIndex(pod, 0), "init-0")
	assert.Equal(t, containerNameByIndex(pod, 1), "app-0")
	assert.Equal(t, containerNameByIndex(pod, 2), "app-1")
	assert.Equal(t, containerNameByIndex(pod, 5), "container-5")
}

func TestGetContainerResourceRequest(t *testing.T) {
	const resName = corev1.ResourceName("enflame.com/drs-gcu")

	val, ok := getContainerResourceRequest(nil, resName)
	assert.Equal(t, ok, false)
	assert.Equal(t, val, int64(0))

	val, ok = getContainerResourceRequest(&corev1.Container{}, "")
	assert.Equal(t, ok, false)
	assert.Equal(t, val, int64(0))

	val, ok = getContainerResourceRequest(&corev1.Container{}, resName)
	assert.Equal(t, ok, false)
	assert.Equal(t, val, int64(0))

	limitCtr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{resName: resource.MustParse("2")},
		},
	}
	val, ok = getContainerResourceRequest(limitCtr, resName)
	assert.Equal(t, ok, true)
	assert.Equal(t, val, int64(2))

	fracLimitCtr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{resName: resource.MustParse("1500m")},
		},
	}
	val, ok = getContainerResourceRequest(fracLimitCtr, resName)
	assert.Equal(t, ok, true)
	assert.Equal(t, val, int64(-1))

	reqCtr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{resName: resource.MustParse("3")},
		},
	}
	val, ok = getContainerResourceRequest(reqCtr, resName)
	assert.Equal(t, ok, true)
	assert.Equal(t, val, int64(3))

	fracReqCtr := &corev1.Container{
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{resName: resource.MustParse("500m")},
		},
	}
	val, ok = getContainerResourceRequest(fracReqCtr, resName)
	assert.Equal(t, ok, true)
	assert.Equal(t, val, int64(-1))
}

func TestMutateAdmission_DirectAndUnifiedMirroring(t *testing.T) {
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})

	t.Run("no enflame resources returns false", func(t *testing.T) {
		ctr := &corev1.Container{}
		found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, found, false)
	})

	t.Run("direct DRS count < 0 returns error", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"enflame.com/drs-gcu": resource.MustParse("-1"),
				},
			},
		}
		found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.Equal(t, found, false)
		assert.ErrorContains(t, err, "must be greater than 0")
	})

	t.Run("direct DRS in Requests only mirrors to Limits", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					"enflame.com/drs-gcu": resource.MustParse("2"),
				},
			},
		}
		found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		lim := ctr.Resources.Limits["enflame.com/drs-gcu"]
		assert.Equal(t, lim.Value(), int64(2))
	})

	t.Run("direct DRS in Limits only mirrors to Requests", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"enflame.com/drs-gcu": resource.MustParse("3"),
				},
			},
		}
		found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		req := ctr.Resources.Requests["enflame.com/drs-gcu"]
		assert.Equal(t, req.Value(), int64(3))
	})

	t.Run("unified memory <= 0 returns error", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"enflame.com/gcu-memory": resource.MustParse("0"),
				},
			},
		}
		found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.Equal(t, found, false)
		assert.ErrorContains(t, err, "must be greater than 0")
	})

	t.Run("unified memory and core in Requests only mirror to Limits", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					"enflame.com/gcu-memory": resource.MustParse("12"),
					"enflame.com/gcu-core":   resource.MustParse("50"),
				},
			},
		}
		found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		limMem := ctr.Resources.Limits["enflame.com/gcu-memory"]
		limCore := ctr.Resources.Limits["enflame.com/gcu-core"]
		assert.Equal(t, limMem.Value(), int64(12))
		assert.Equal(t, limCore.Value(), int64(50))
	})

	t.Run("unified memory and core in Limits only mirror to Requests", func(t *testing.T) {
		ctr := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"enflame.com/gcu-memory": resource.MustParse("16"),
					"enflame.com/gcu-core":   resource.MustParse("40"),
				},
			},
		}
		found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		reqMem := ctr.Resources.Requests["enflame.com/gcu-memory"]
		reqCore := ctr.Resources.Requests["enflame.com/gcu-core"]
		assert.Equal(t, reqMem.Value(), int64(16))
		assert.Equal(t, reqCore.Value(), int64(40))
	})
}

func TestSelectProfileByRequest_EdgeCases(t *testing.T) {
	dev := &EnflameDevices{}

	t.Run("no profiles returns false", func(t *testing.T) {
		_, ok := dev.selectProfileByRequest(nil, device.ContainerDeviceRequest{Memreq: 1})
		assert.Equal(t, ok, false)
	})

	devices := []*device.DeviceUsage{
		{
			ID: "dev-0",
			CustomInfo: map[string]any{
				"maxSlice": int64(4),
				"profiles": map[string]string{
					"1g.6gb":  "0",
					"2g.12gb": "1",
				},
			},
		},
	}

	t.Run("direct mode matches exact slice size", func(t *testing.T) {
		got, ok := dev.selectProfileByRequest(devices, device.ContainerDeviceRequest{
			Memreq:           2,
			MemPercentagereq: enflameRequestModeDirect,
		})
		assert.Equal(t, ok, true)
		assert.Equal(t, got.Name, "2g.12gb")
		assert.Equal(t, got.ID, "1")
	})

	t.Run("direct mode returns false for unknown slice size", func(t *testing.T) {
		_, ok := dev.selectProfileByRequest(devices, device.ContainerDeviceRequest{
			Memreq:           4,
			MemPercentagereq: enflameRequestModeDirect,
		})
		assert.Equal(t, ok, false)
	})

	t.Run("unified mode returns false when core exceeds largest profile", func(t *testing.T) {
		_, ok := dev.selectProfileByRequest(devices, device.ContainerDeviceRequest{
			Memreq:           6,
			MemPercentagereq: enflameRequestModeBySpec,
			Coresreq:         90,
		})
		assert.Equal(t, ok, false)
	})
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
	dev := InitEnflameDevice(EnflameConfig{
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	})
	tests := []zeroCountCase{
		{name: "zero DRS count in limits", limits: map[string]string{"enflame.com/drs-gcu": "0"}},
		{name: "zero DRS count in requests", requests: map[string]string{"enflame.com/drs-gcu": "0"}},
		{name: "zero DRS count with zero memory is still rejected", limits: map[string]string{"enflame.com/drs-gcu": "0", "enflame.com/gcu-memory": "0"}, wantErr: true},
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

func TestScoringResourcesResolvesMemoryAndCores(t *testing.T) {
	backend := InitEnflameDevice(EnflameConfig{})
	card := &device.DeviceUsage{
		CustomInfo: map[string]any{
			"profiles": map[string]string{
				"1g.10gb": "p1",
				"2g.20gb": "p2",
				"3g.30gb": "p3",
				"4g.40gb": "p4",
			},
			"maxSlice": int64(4),
		},
	}

	mem, cores := backend.ScoringResources(card, device.ContainerDeviceRequest{Memreq: 3, MemPercentagereq: enflameRequestModeDirect})
	assert.Equal(t, mem, int64(30720))
	assert.Equal(t, cores, int64(75))

	mem, cores = backend.ScoringResources(card, device.ContainerDeviceRequest{Memreq: 20, MemPercentagereq: enflameRequestModeBySpec})
	assert.Equal(t, mem, int64(20480))
	assert.Equal(t, cores, int64(50))

	mem, cores = backend.ScoringResources(nil, device.ContainerDeviceRequest{Memreq: 3})
	assert.Equal(t, mem, int64(0))
	assert.Equal(t, cores, int64(0))

	overflowCard := &device.DeviceUsage{
		CustomInfo: map[string]any{
			"profiles": map[string]string{"1g.9007199254740992gb": "overflow"},
			"maxSlice": int64(1),
		},
	}
	mem, cores = backend.ScoringResources(overflowCard, device.ContainerDeviceRequest{Memreq: 1, MemPercentagereq: enflameRequestModeDirect})
	assert.Equal(t, mem, int64(0))
	assert.Equal(t, cores, int64(0))
}
