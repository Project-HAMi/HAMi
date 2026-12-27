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

package metax

import (
	"fmt"
	"maps"
	"math"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
)

// addMemoryQuota adds a ResourceQuota with the memory limit given in the
// resource's own unit, and removes it when the test ends.
func addMemoryQuota(t *testing.T, namespace, resourceName string, limit int64) {
	t.Helper()
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "memory-quota", Namespace: namespace},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourceName("limits." + resourceName): *resource.NewQuantity(limit, resource.DecimalSI),
		}},
	}
	device.NewQuotaManager().AddQuota(quota)
	t.Cleanup(func() { device.GetLocalCache().DelQuota(quota) })
}

func initSGPUQuotaTest(t *testing.T) *MetaxSDevices {
	t.Helper()
	oldDevices := device.DevicesMap
	oldCount, oldCore, oldMemory := MetaxResourceNameVCount, MetaxResourceNameVCore, MetaxResourceNameVMemory
	oldTopology := MetaxTopologyAware
	oldRequest, oldSupport := device.InRequestDevices, device.SupportDevices
	device.InRequestDevices, device.SupportDevices = maps.Clone(oldRequest), maps.Clone(oldSupport)
	t.Cleanup(func() {
		device.DevicesMap = oldDevices
		MetaxResourceNameVCount, MetaxResourceNameVCore, MetaxResourceNameVMemory = oldCount, oldCore, oldMemory
		MetaxTopologyAware = oldTopology
		device.InRequestDevices, device.SupportDevices = oldRequest, oldSupport
	})
	dev := InitMetaxSDevice(MetaxConfig{
		ResourceVCountName:  "metax-tech.com/sgpu",
		ResourceVCoreName:   "metax-tech.com/vcore",
		ResourceVMemoryName: "metax-tech.com/vmemory",
	})
	device.DevicesMap = map[string]device.Devices{MetaxSGPUDevice: dev}
	return dev
}

func sgpuQuotaCard(id string, index uint) *device.DeviceUsage {
	return &device.DeviceUsage{ID: id, Index: index, Type: MetaxSGPUDevice, Health: true,
		Count: 100, Totalmem: sgpuQuotaCardUnits * MemoryFactor, Totalcore: 100}
}

const sgpuQuotaCardUnits = 64 // a 64 GiB card in 1 GiB units

// TestMetaxSDevices_Fit_WholeCardRequestRespectsMemoryQuota covers a request
// that sets no memory: Fit resolves it to the whole card, which must still fit
// the quota.
func TestMetaxSDevices_Fit_WholeCardRequestRespectsMemoryQuota(t *testing.T) {
	dev := initSGPUQuotaTest(t)
	for _, limit := range []int64{0, sgpuQuotaCardUnits} {
		t.Run(fmt.Sprintf("quota_%d", limit), func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: t.Name()}}
			addMemoryQuota(t, pod.Namespace, MetaxResourceNameVMemory, limit)
			request, err := dev.GenerateResourceRequests(&corev1.Container{Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1")},
			}})
			assert.NilError(t, err)

			fit, got, reason := dev.Fit([]*device.DeviceUsage{sgpuQuotaCard("sgpu-0", 0)}, request, pod, &device.NodeInfo{}, &device.PodDevices{})
			if limit == 0 {
				assert.Assert(t, !fit)
				assert.Equal(t, reason, "1/1 "+common.ResourceQuotaNotFit)
				return
			}
			assert.Assert(t, fit, "reason: %s", reason)
			assert.Equal(t, got[MetaxSGPUDevice][0].Usedmem, int64(sgpuQuotaCardUnits*MemoryFactor))
		})
	}
}

// TestMetaxSDevices_Fit_SelectedDevicesRespectMemoryQuota covers two cards
// that each fit the quota on their own but not together.
func TestMetaxSDevices_Fit_SelectedDevicesRespectMemoryQuota(t *testing.T) {
	dev := initSGPUQuotaTest(t)
	for _, tt := range []struct {
		limit   int64
		wantFit bool
	}{
		{2*sgpuQuotaCardUnits - 1, false},
		{2 * sgpuQuotaCardUnits, true},
	} {
		t.Run(fmt.Sprintf("quota_%d", tt.limit), func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: t.Name()}}
			addMemoryQuota(t, pod.Namespace, MetaxResourceNameVMemory, tt.limit)
			cards := []*device.DeviceUsage{sgpuQuotaCard("sgpu-0", 0), sgpuQuotaCard("sgpu-1", 1)}
			request := device.ContainerDeviceRequest{Nums: 2, Type: MetaxSGPUDevice, MemPercentagereq: 100}

			fit, got, reason := dev.Fit(cards, request, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, fit, tt.wantFit, "reason: %s", reason)
			if !tt.wantFit {
				assert.Assert(t, common.ParseReason(reason)[common.ResourceQuotaNotFit] > 0, "reason: %s", reason)
				assert.Equal(t, len(got[MetaxSGPUDevice]), 0)
				return
			}
			assert.Equal(t, len(got[MetaxSGPUDevice]), 2)
		})
	}
}

func TestSGPUWholeCardWithBinaryMemoryQuota(t *testing.T) {
	dev := initSGPUQuotaTest(t)
	for _, limit := range []string{"32G", "32Gi", "65535Mi", "64Gi"} {
		t.Run(limit, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "sgpu-binary-quota"}}
			quota := &corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "memory", Namespace: pod.Namespace},
				Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
					corev1.ResourceName("requests." + MetaxResourceNameVMemory): resource.MustParse(limit),
				}},
			}
			qm := device.NewQuotaManager()
			qm.AddQuota(quota)
			t.Cleanup(func() {
				qm.DelQuota(quota)
				delete(qm.Quotas, pod.Namespace)
			})
			req, err := dev.GenerateResourceRequests(&corev1.Container{Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1")},
			}})
			assert.NilError(t, err)
			fit, _, reason := dev.Fit([]*device.DeviceUsage{sgpuQuotaCard("sgpu-0", 0)}, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			assert.Equal(t, fit, limit == "64Gi", "64 GiB card under %s quota: %s", limit, reason)
			if !fit {
				assert.Equal(t, reason, "1/1 "+common.ResourceQuotaNotFit)
			}
		})
	}
}

// Pod and quota quantities use the same interpretation after canonicalization.
func TestSGPUMemoryCompatibility(t *testing.T) {
	dev := initSGPUQuotaTest(t)
	for _, tc := range []struct {
		raw              string
		podMiB, quotaMiB int64
	}{
		{"0", 0, 0},
		{"512Ki", 0, 0},
		{"16", 16384, 16384},
		{"16e0", 16384, 16384},
		{"1000", 1024000, 1024000},
		{"1k", 1024000, 1024000},
		{"500M", 476, 476},
		{"1M", 0, 0},
		{"1e3", 1024000, 1024000},
		{"1e6", 0, 0},
		{"1G", 953, 953},
		{"32e9", 30517, 30517},
		{"32G", 30517, 30517},
		{"32Gi", 32768, 32768},
		{"1e9", 953, 953},
		{"1.5Gi", 1536, 1536},
		{"65535Mi", 65535, 65535},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			q := resource.MustParse(tc.raw)
			q = resource.MustParse(q.String())
			req, err := dev.GenerateResourceRequests(&corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"metax-tech.com/sgpu":    resource.MustParse("1"),
				"metax-tech.com/vmemory": q,
			}}})
			assert.NilError(t, err)
			assert.Equal(t, req.Memreq, tc.podMiB)
			if tc.podMiB == 0 {
				assert.Equal(t, req.MemPercentagereq, int64(100))
			}
			quota := &corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "memory", Namespace: "sgpu-compat"},
				Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"requests.metax-tech.com/vmemory": q}},
			}
			qm := device.NewQuotaManager()
			qm.AddQuota(quota)
			t.Cleanup(func() {
				qm.DelQuota(quota)
				delete(qm.Quotas, quota.Namespace)
			})
			got := (*qm.GetResourceQuota()[quota.Namespace])[MetaxResourceNameVMemory]
			assert.Equal(t, got.Limit, tc.quotaMiB)
		})
	}
}

// A fractional or overflowing vmemory is invalid, not zero memory: zero is
// what a pod without a memory request gets, and the scheduler turns it into
// 100% of the card. A non-canonical integer quantity such as 1.5Gi is still
// valid after normalization.
func TestMemoryQuantityRejectsFractional(t *testing.T) {
	for _, raw := range []string{"1.5", "1500m", "0.5", "1e-3", "10000000000Gi"} {
		q := resource.MustParse(raw)
		_, ok := memoryQuantityMiB(q)
		assert.Assert(t, !ok, "quantity %s must be rejected", raw)
	}
	got, ok := memoryQuantityMiB(resource.MustParse("1.5Gi"))
	assert.Assert(t, ok)
	assert.Equal(t, got, int64(1536))
}

// A BinarySI quantity whose canonical form has no unit suffix cannot be
// normalized safely: reparsing its string would read a byte value as GiB.
func TestMemoryQuantityRejectsLossyBinarySI(t *testing.T) {
	for _, raw := range []string{"0.5Ki", "1.5Ki", "1024.5Ki"} {
		got, ok := memoryQuantityMiB(resource.MustParse(raw))
		assert.Assert(t, !ok, "quantity %s must be rejected instead of misreading its unit", raw)
		assert.Equal(t, got, int64(0))
	}
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"1.5Gi", 1536},
		{"0.0Gi", 0},
		{"0.5Mi", 0},
		{"512Ki", 0},
		{"1M", 0},
		{"0.5Gi", 512},
	} {
		got, ok := memoryQuantityMiB(resource.MustParse(tc.raw))
		assert.Assert(t, ok, "quantity %s must stay valid", tc.raw)
		assert.Equal(t, got, tc.want, "quantity %s", tc.raw)
	}
}

func TestMemoryQuantityOverflow(t *testing.T) {
	q := *resource.NewQuantity(math.MaxInt64, resource.DecimalSI)
	_, ok := memoryQuantityMiB(q)
	assert.Assert(t, !ok)
	dev := initSGPUQuotaTest(t)
	_, err := dev.GenerateResourceRequests(&corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
		"metax-tech.com/sgpu":    resource.MustParse("1"),
		"metax-tech.com/vmemory": q,
	}}})
	assert.Assert(t, err != nil)
}
