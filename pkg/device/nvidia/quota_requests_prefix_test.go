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
package nvidia

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

func TestWholeGPURespectsRequestsPrefixedQuota(t *testing.T) {
	cfg := NvidiaConfig{ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem", ResourceCoreName: "nvidia.com/gpucores", ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage", MemoryFactor: 1}
	nv := &NvidiaGPUDevices{config: cfg}
	previous := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previous })
	device.DevicesMap = map[string]device.Devices{NvidiaGPUDevice: nv}
	qm := device.NewQuotaManager()
	for _, prefix := range []string{"requests.", "limits."} {
		ns := "probe-" + prefix[:len(prefix)-1]
		quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: ns}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceName(prefix + "nvidia.com/gpumem"): resource.MustParse("1024")}}}
		qm.AddQuota(quota)
		t.Cleanup(func() { qm.DelQuota(quota) })
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: ns, Annotations: map[string]string{}}}
		devs := []*device.DeviceUsage{{ID: "GPU-0", Index: 0, Count: 10, Totalmem: 8192, Totalcore: 100, Type: NvidiaGPUDevice, Health: true}}
		ctr := corev1.Container{Name: "main", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}
		pod.Spec.Containers = []corev1.Container{ctr}
		req, err := nv.GenerateResourceRequests(&ctr)
		if err != nil {
			t.Fatal(err)
		}
		fit, alloc, reason := nv.Fit(devs, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		t.Logf("quota=%snvidia.com/gpumem:1024, request=100%% of 8192MiB, fit=%v, allocation=%+v, reason=%s", prefix, fit, alloc, reason)
		if fit {
			t.Fatalf("%s quota must reject full GPU allocation", prefix)
		}
	}
}
