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
package device

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func preserveQuotaTestDevices(t *testing.T) {
	t.Helper()
	previous := DevicesMap
	t.Cleanup(func() { DevicesMap = previous })
}

func TestRequestsQuotaLifecycleAndExistingLimits(t *testing.T) {
	preserveQuotaTestDevices(t)
	initTest()
	q := newScopeTestManager()
	pod := scopePod("pod", "high")
	requests := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "requests", Namespace: scopeTestNS}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"requests." + scopeTestMem: resource.MustParse("100")}}}
	limits := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: scopeTestNS}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits." + scopeTestMem: resource.MustParse("80")}}}
	q.AddUsage(pod, gpuMem(30))
	q.AddQuota(requests)
	if q.FitQuotaForPod(pod, 71, 0, "NVIDIA") {
		t.Error("requests-prefixed limit must reject usage above 100")
	}
	if !q.FitQuotaForPod(pod, 70, 0, "NVIDIA") {
		t.Error("requests-prefixed limit should allow usage at 100")
	}
	q.AddQuota(limits)
	if q.FitQuotaForPod(pod, 51, 0, "NVIDIA") {
		t.Error("stricter limits-prefixed quota must apply")
	}
	updated := requests.DeepCopy()
	updated.Spec.Hard["requests."+scopeTestMem] = resource.MustParse("50")
	q.UpdateQuota(requests, updated)
	if q.FitQuotaForPod(pod, 21, 0, "NVIDIA") {
		t.Error("updated requests-prefixed quota must apply")
	}
	q.DelQuota(updated)
	if !q.FitQuotaForPod(pod, 50, 0, "NVIDIA") {
		t.Error("deleting requests quota must retain existing limits quota")
	}
	q.DelQuota(limits)
	if !q.FitQuotaForPod(pod, 1000, 0, "NVIDIA") {
		t.Error("deleting all quotas should remove the limit")
	}
	if got := (*q.Quotas[scopeTestNS])[scopeTestMem].Used; got != 30 {
		t.Errorf("quota lifecycle changed recorded usage: %d", got)
	}
}

func TestRequestsQuotaMatchesScopeAndCountsExistingPods(t *testing.T) {
	preserveQuotaTestDevices(t)
	initTest()
	q := newScopeTestManager()
	high := scopePod("high", "high")
	low := scopePod("low", "low")
	q.AddUsage(high, gpuMem(40))
	q.AddUsage(low, gpuMem(70))
	quota := scopedMemQuota("scoped", "100", nil, priorityIn("high"))
	delete(quota.Spec.Hard, "limits."+scopeTestMem)
	quota.Spec.Hard["requests."+scopeTestMem] = resource.MustParse("100")
	q.AddQuota(quota)
	if q.FitQuotaForPod(high, 61, 0, "NVIDIA") {
		t.Error("existing matching pod usage must count against scoped requests quota")
	}
	if !q.FitQuotaForPod(high, 60, 0, "NVIDIA") {
		t.Error("matching pod should fit at limit")
	}
	if !q.FitQuotaForPod(low, 500, 0, "NVIDIA") {
		t.Error("nonmatching pod must not be constrained")
	}
	updated := quota.DeepCopy()
	updated.Spec.Hard["requests."+scopeTestMem] = resource.MustParse("60")
	q.UpdateQuota(quota, updated)
	if q.FitQuotaForPod(high, 21, 0, "NVIDIA") {
		t.Error("scoped quota update must retain usage")
	}
	q.DelQuota(updated)
	if !q.FitQuotaForPod(high, 500, 0, "NVIDIA") {
		t.Error("deleted scoped quota must no longer apply")
	}
}

func TestRequestsAndLimitsQuotaKeysUseStricterLimit(t *testing.T) {
	preserveQuotaTestDevices(t)
	initTest()
	for _, tc := range []struct{ requests, limits string }{{"100", "50"}, {"50", "100"}, {"0", "100"}} {
		q := newScopeTestManager()
		pod := scopePod("pod", "high")
		quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "both", Namespace: scopeTestNS}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"requests." + scopeTestMem: resource.MustParse(tc.requests), "limits." + scopeTestMem: resource.MustParse(tc.limits)}}}
		q.AddQuota(quota)
		requestQuantity := resource.MustParse(tc.requests)
		limitQuantity := resource.MustParse(tc.limits)
		min := requestQuantity.Value()
		l := limitQuantity.Value()
		if l < min {
			min = l
		}
		if q.FitQuotaForPod(pod, min+1, 0, "NVIDIA") {
			t.Errorf("requests %s limits %s: expected limit %d", tc.requests, tc.limits, min)
		}
	}
}

func TestRequestsQuotaScalesMemoryAndHandlesCoreAndUnknownResources(t *testing.T) {
	preserveQuotaTestDevices(t)
	initScaledTest()
	q := newScopeTestManager()
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "scaled", Namespace: scopeTestNS},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			"requests.cambricon.com/mlu.smlu.vmemory": resource.MustParse("2"),
			"requests.nvidia.com/gpucore":             resource.MustParse("20"),
			"requests.example.com/unknown":            resource.MustParse("1"),
			"other.nvidia.com/gpumem":                 resource.MustParse("1"),
		}},
	}
	q.AddQuota(quota)
	pod := scopePod("pod", "")
	if q.FitQuotaForPod(pod, 513, 0, "MLU") || !q.FitQuotaForPod(pod, 512, 0, "MLU") {
		t.Error("requests-prefixed memory must retain the backend memory factor")
	}
	if q.FitQuotaForPod(pod, 0, 21, "NVIDIA") || !q.FitQuotaForPod(pod, 0, 20, "NVIDIA") {
		t.Error("requests-prefixed core quota must be enforced")
	}
	if !q.FitQuotaForPod(pod, 2, 0, "NVIDIA") {
		t.Error("unmanaged or unrelated keys must not create a memory quota")
	}
}

func TestUnenforcedLimits(t *testing.T) {
	preserveQuotaTestDevices(t)
	DevicesMap = map[string]Devices{
		"NVIDIA": &MockDevices{resourceNames: ResourceNames{
			ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem", ResourceCoreName: "nvidia.com/gpucores",
		}},
		// A backend without memory and core resources.
		"TPU": &MockDevices{resourceNames: ResourceNames{ResourceCountName: "google.com/tpu"}},
	}
	quota := &corev1.ResourceQuota{Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{}}}
	for _, key := range []corev1.ResourceName{
		"limits.nvidia.com/gpumemory",
		"limits.nvidia.com/gpu",
		"limits.google.com/tpu",
		"limits.nvidia.com/gpumem-percentage",
		// Enforced by HAMi.
		"limits.nvidia.com/gpumem", "limits.nvidia.com/gpucores",
		// Kubernetes can enforce these.
		"requests.nvidia.com/gpu", "requests.nvidia.com/gpumemory", "limits.cpu", "pods",
		// Not a domain of a backend.
		"limits.example.com/gpu", "limits.nvidia.com.example.com/gpu",
	} {
		quota.Spec.Hard[key] = resource.MustParse("1")
	}
	want := []UnenforcedLimit{
		{Resource: "google.com/tpu", Count: true},
		{Resource: "nvidia.com/gpu", Count: true},
		{Resource: "nvidia.com/gpumem-percentage"},
		{Resource: "nvidia.com/gpumemory"},
	}
	if got := UnenforcedLimits(quota); !slices.Equal(got, want) {
		t.Errorf("UnenforcedLimits() = %v, want %v", got, want)
	}
}
