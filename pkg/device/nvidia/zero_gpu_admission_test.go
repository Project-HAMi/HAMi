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
)

func TestDefaultExclusiveCoreOnlyForPositiveGPUCount(t *testing.T) {
	dev := &NvidiaGPUDevices{config: NvidiaConfig{ResourceCountName: "nvidia.com/gpu", ResourceCoreName: "nvidia.com/gpucores", ResourceMemoryName: "nvidia.com/gpumem", ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage"}}
	for _, tc := range []struct {
		name, count string
		want        bool
	}{
		{name: "zero count", count: "0", want: false},
		{name: "one GPU", count: "1", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctr := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceName("nvidia.com/gpu"): resource.MustParse(tc.count)}}}
			got := dev.defaultExclusiveCoreIfNeeded(ctr)
			if got != tc.want {
				t.Fatalf("default injected = %t, want %t", got, tc.want)
			}
			_, exists := ctr.Resources.Limits[corev1.ResourceName("nvidia.com/gpucores")]
			if exists != tc.want {
				t.Fatalf("GPU core limit present = %t, want %t", exists, tc.want)
			}
		})
	}
}

func TestMutateAdmissionDoesNotDefaultCoresForZeroGPUCount(t *testing.T) {
	dev := &NvidiaGPUDevices{config: NvidiaConfig{ResourceCountName: "nvidia.com/gpu", ResourceCoreName: "nvidia.com/gpucores", ResourceMemoryName: "nvidia.com/gpumem", ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage"}}
	ctr := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}}}
	pod := &corev1.Pod{}
	for range 2 {
		if _, err := dev.MutateAdmission(ctr, pod); err != nil {
			t.Fatal(err)
		}
		if _, exists := ctr.Resources.Limits["nvidia.com/gpucores"]; exists {
			t.Fatal("zero-GPU container gained a GPU core limit")
		}
	}
	req, err := dev.GenerateResourceRequests(ctr)
	if err != nil {
		t.Fatal(err)
	}
	if req.Nums != 0 {
		t.Fatalf("GPU count = %d, want 0", req.Nums)
	}
}

func TestRuntimeClassOnlyForPositiveGPUCount(t *testing.T) {
	dev := &NvidiaGPUDevices{config: NvidiaConfig{ResourceCountName: "nvidia.com/gpu", ResourceCoreName: "nvidia.com/gpucores", ResourceMemoryName: "nvidia.com/gpumem", ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage", DefaultGPUNum: 1, RuntimeClassName: "nvidia"}}
	for _, tc := range []struct {
		name   string
		limits corev1.ResourceList
		want   bool
	}{
		{name: "zero count", limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}, want: false},
		{name: "zero count with memory", limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0"), "nvidia.com/gpumem": resource.MustParse("1024")}, want: false},
		{name: "one GPU", limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}, want: true},
		{name: "memory only gets the default count", limits: corev1.ResourceList{"nvidia.com/gpumem": resource.MustParse("1024")}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctr := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: tc.limits}}
			pod := &corev1.Pod{}
			if _, err := dev.MutateAdmission(ctr, pod); err != nil {
				t.Fatalf("MutateAdmission: %v", err)
			}
			if got := pod.Spec.RuntimeClassName != nil; got != tc.want {
				t.Fatalf("runtime class set = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMutateAdmissionMasksZeroGPUContainer(t *testing.T) {
	dev := &NvidiaGPUDevices{config: NvidiaConfig{
		ResourceCountName:            "nvidia.com/gpu",
		ResourceMemoryName:           "nvidia.com/gpumem",
		ResourceCoreName:             "nvidia.com/gpucores",
		ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
		OverwriteEnv:                 true,
		RuntimeClassName:             "nvidia",
	}}
	gpu := &corev1.Container{
		Name: "app-gpu",
		Resources: corev1.ResourceRequirements{
			Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
		},
	}
	zero := &corev1.Container{
		Name: "sidecar-zero-gpu",
		Resources: corev1.ResourceRequirements{
			Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")},
			Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")},
		},
	}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{*gpu, *zero}}}

	gpuHas, err := dev.MutateAdmission(gpu, pod)
	if err != nil {
		t.Fatal(err)
	}
	if !gpuHas {
		t.Fatal("gpu:1 container was not treated as a GPU container")
	}
	if hasEnvVarWithValue(gpu.Env, "NVIDIA_VISIBLE_DEVICES", "none") {
		t.Fatal("gpu:1 container received NVIDIA_VISIBLE_DEVICES=none")
	}

	zeroHas, err := dev.MutateAdmission(zero, pod)
	if err != nil {
		t.Fatal(err)
	}
	if zeroHas {
		t.Fatal("gpu:0 container was treated as a GPU container")
	}
	if !hasEnvVarWithValue(zero.Env, "NVIDIA_VISIBLE_DEVICES", "none") {
		t.Fatal("gpu:0 container did not receive NVIDIA_VISIBLE_DEVICES=none")
	}
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != "nvidia" {
		t.Fatal("mixed pod did not keep the nvidia runtime class")
	}
}
