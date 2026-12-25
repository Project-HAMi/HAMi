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

package scheduler

import (
	"context"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/Project-HAMi/HAMi/pkg/device/cambricon"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
)

// The Cambricon device plugin refuses a pod in which more than one container
// asks for a dynamic sMLU, so the webhook denies it before it is scheduled.
func TestWebhookDeniesTwoCambriconSmluContainers(t *testing.T) {
	config.SchedulerName = "hami-scheduler"
	if err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
			MemoryFactor:                 1,
		},
		CambriconConfig: cambricon.CambriconConfig{
			ResourceCountName:  "cambricon.com/mlu",
			ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
			ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}
	smlu := corev1.ResourceRequirements{Limits: corev1.ResourceList{
		"cambricon.com/mlu":              resource.MustParse("1"),
		"cambricon.com/mlu.smlu.vmemory": resource.MustParse("8"),
		"cambricon.com/mlu.smlu.vcore":   resource.MustParse("20"),
	}}
	admit := func(containers ...corev1.Container) admission.Response {
		t.Helper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "mlu-pod", Namespace: "default"},
			Spec:       corev1.PodSpec{Containers: containers},
		}
		scheme := runtime.NewScheme()
		if err := corev1.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		raw, err := runtime.Encode(serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion), pod)
		if err != nil {
			t.Fatal(err)
		}
		wh, err := NewWebHook()
		if err != nil {
			t.Fatal(err)
		}
		return wh.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			UID: "uid", Namespace: "default", Name: "mlu-pod", Operation: admissionv1.Create,
			Object: runtime.RawExtension{Raw: raw},
		}})
	}

	if resp := admit(corev1.Container{Name: "a", Resources: smlu}, corev1.Container{Name: "b"}); !resp.Allowed {
		t.Fatalf("a pod with one sMLU container was denied: %v", resp.Result)
	}
	resp := admit(corev1.Container{Name: "a", Resources: smlu}, corev1.Container{Name: "b", Resources: smlu})
	if resp.Allowed {
		t.Fatal("a pod with two sMLU containers was allowed")
	}
	if !strings.Contains(resp.Result.Message, "only one container") {
		t.Fatalf("denied with %q", resp.Result.Message)
	}
}
