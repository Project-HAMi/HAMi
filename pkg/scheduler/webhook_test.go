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

package scheduler

import (
	"context"
	"errors"
	"flag"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/cambricon"
	"github.com/Project-HAMi/HAMi/pkg/device/enflame"
	"github.com/Project-HAMi/HAMi/pkg/device/hygon"
	"github.com/Project-HAMi/HAMi/pkg/device/kunlun"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/device/mthreads"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestHandle(t *testing.T) {
	// create a Pod object
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					SecurityContext: &corev1.SecurityContext{
						Privileged: nil,
					},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"nvidia.com/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	// encode the Pod object
	scheme := runtime.NewScheme()
	corev1.AddToScheme(scheme)
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	podBytes, err := runtime.Encode(codec, pod)
	if err != nil {
		t.Fatalf("Error encoding pod: %v", err)
	}

	// create an AdmissionRequest object
	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "test-uid",
			Namespace: "default",
			Name:      "test-pod",
			Object: runtime.RawExtension{
				Raw: podBytes,
			},
		},
	}

	// create a WebHook object
	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("Error creating WebHook: %v", err)
	}

	// call the Handle method
	resp := wh.Handle(context.Background(), req)
	if !resp.Allowed {
		t.Errorf("Expected allowed response, but got: %v", resp)
	}

}

func TestPodHasNodeName(t *testing.T) {
	config.SchedulerName = "hami-scheduler"
	config.ForceOverwriteDefaultScheduler = true
	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}

	if err := initTestDevices(t, sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}
	// create a Pod object
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					SecurityContext: &corev1.SecurityContext{
						Privileged: nil,
					},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hami.io/gpu": resource.MustParse("1"),
						},
					},
				},
			},
			NodeName: "test-node",
		},
	}

	// encode the Pod object
	scheme := runtime.NewScheme()
	corev1.AddToScheme(scheme)
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	podBytes, err := runtime.Encode(codec, pod)
	if err != nil {
		t.Fatalf("Error encoding pod: %v", err)
	}

	// create an AdmissionRequest object
	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "test-uid",
			Namespace: "default",
			Name:      "test-pod",
			Object: runtime.RawExtension{
				Raw: podBytes,
			},
		},
	}

	// create a WebHook object
	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("Error creating WebHook: %v", err)
	}

	// call the Handle method
	resp := wh.Handle(context.Background(), req)
	if resp.Allowed {
		t.Errorf("Expected denied response, but got: %v", resp)
	}

}

func TestPodHasDifferentScheduler(t *testing.T) {
	config.SchedulerName = "hami-scheduler"

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}

	if err := initTestDevices(t, sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			SchedulerName: "different-scheduler",
			Containers: []corev1.Container{
				{
					Name: "container1",
					SecurityContext: &corev1.SecurityContext{
						Privileged: nil,
					},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hami.io/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	corev1.AddToScheme(scheme)
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	podBytes, err := runtime.Encode(codec, pod)
	if err != nil {
		t.Fatalf("Error encoding pod: %v", err)
	}

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "test-uid",
			Namespace: "default",
			Name:      "test-pod",
			Object: runtime.RawExtension{
				Raw: podBytes,
			},
		},
	}
	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("Error creating WebHook: %v", err)
	}

	resp := wh.Handle(context.Background(), req)

	if !resp.Allowed {
		t.Errorf("Expected allowed response for pod with different scheduler, but got: %v", resp)
	}
}

func TestWebhookReportsBlockingQuota(t *testing.T) {
	resetQuotaManager(t)
	oldScheduler := config.SchedulerName
	t.Cleanup(func() { config.SchedulerName = oldScheduler })
	initHAMiScheduler(t)
	qm := device.GetLocalCache()
	add := func(name string, key corev1.ResourceName, limit, priority string) {
		rq := &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{key: resource.MustParse(limit)}},
		}
		if priority != "" {
			rq.Spec.ScopeSelector = &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
				ScopeName: corev1.ResourceQuotaScopePriorityClass, Operator: corev1.ScopeSelectorOpIn, Values: []string{priority},
			}}}
		}
		qm.AddQuota(rq)
	}
	add("all-jobs", "requests.hami.io/gpumem", "131072", "")
	add("training", "requests.hami.io/gpumem", "65536", "training")
	for priority, used := range map[string]int64{"training": 61440, "inference": 12288} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: priority}, Spec: corev1.PodSpec{PriorityClassName: priority}}
		qm.AddUsage(pod, device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-" + priority, Usedmem: used, Usedcores: 30}}}})
	}
	pod := admissionGPUPod(nil)
	pod.Namespace, pod.Spec.PriorityClassName = "team", "training"
	pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("8192")
	denied := func(want string) {
		t.Helper()
		resp := admitPod(t, pod)
		if resp.Allowed || resp.Result.Code != http.StatusForbidden || !strings.Contains(resp.Result.Message, want) {
			t.Errorf("expected quota denial containing %q, got %+v", want, resp.Result)
		}
	}
	denied("quota=training, resource=hami.io/gpumem, used=61440, limit=65536")
	pod.Spec.PriorityClassName = "inference"
	if resp := admitPod(t, pod); !resp.Allowed {
		t.Fatalf("inference should fit: %v", resp.Result)
	}
	add("team-budget", "requests.hami.io/gpumem", "80000", "")
	denied("quota=team-budget, resource=hami.io/gpumem, used=73728, limit=80000")

	pod.Annotations = map[string]string{nvidia.AllocateMode: nvidia.HamiCoreMode}
	pod.Spec.Containers[0].Resources.Limits["hami.io/gpumem"] = resource.MustParse("1024")
	pod.Spec.Containers[0].Resources.Limits["hami.io/gpucores"] = resource.MustParse("20")
	add("inference-cores", "requests.hami.io/gpucores", "40", "inference")
	denied("quota=inference-cores, resource=hami.io/gpucores, used=30, limit=40")
	pod.Spec.PriorityClassName = "training"
	add("team-cores", "requests.hami.io/gpucores", "70", "")
	denied("quota=team-cores, resource=hami.io/gpucores, used=60, limit=70")
}

func TestFitResourceQuota(t *testing.T) {
	resetQuotaManager(t)
	config.SchedulerName = "hami-scheduler"

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
			MemoryFactor:                 1,
		},
	}

	if err := initTestDevices(t, sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}

	ns := "default"
	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucores"
	qm := device.NewQuotaManager()

	qm.Quotas[ns] = &device.DeviceQuota{
		memName:  &device.Quota{Used: 1000, Limit: 2000, LimitSet: true},
		coreName: &device.Quota{Used: 200, Limit: 400, LimitSet: true},
	}

	testCases := []struct {
		name string
		pod  *corev1.Pod
		fit  bool
	}{
		{
			name: "quota passed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "hami-scheduler",
					Containers: []corev1.Container{
						{
							Name: "container1",
							SecurityContext: &corev1.SecurityContext{
								Privileged: nil,
							},
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("1"),
									"nvidia.com/gpumem": resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			fit: true,
		},
		{
			name: "quota exceeded",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "hami-scheduler",
					Containers: []corev1.Container{
						{
							Name: "container1",
							SecurityContext: &corev1.SecurityContext{
								Privileged: nil,
							},
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("1"),
									"nvidia.com/gpumem": resource.MustParse("1024"),
								},
							},
						},
					},
				},
			},
			fit: false,
		},
		{
			name: "request multiple gpus",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "hami-scheduler",
					Containers: []corev1.Container{
						{
							Name: "container1",
							SecurityContext: &corev1.SecurityContext{
								Privileged: nil,
							},
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("2"),
									"nvidia.com/gpumem": resource.MustParse("1024"),
								},
							},
						},
					},
				},
			},
			fit: false,
		},
		{
			name: "request multiple gpus within quota",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "hami-scheduler",
					Containers: []corev1.Container{
						{
							Name: "container1",
							SecurityContext: &corev1.SecurityContext{
								Privileged: nil,
							},
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("2"),
									"nvidia.com/gpumem": resource.MustParse("400"),
								},
							},
						},
					},
				},
			},
			fit: true,
		},
		{
			name: "InitContainers run sequentially: max init fits quota, but simple sum would exceed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod-init-fit",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "hami-scheduler",
					// Two init containers each asking for 800. Max = 800.
					InitContainers: []corev1.Container{
						{
							Name: "init1",
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("1"),
									"nvidia.com/gpumem": resource.MustParse("800"),
								},
							},
						},
						{
							Name: "init2",
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("1"),
									"nvidia.com/gpumem": resource.MustParse("800"),
								},
							},
						},
					},
					// App container asking for 500. Total effective requirement = max(800, 500) = 800.
					// 800 is less than the available 1000 limit, so it should fit.
					// If the quota manager wrongly sums everything (800+800+500=2100), this test will catch it by failing.
					Containers: []corev1.Container{
						{
							Name: "app1",
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("1"),
									"nvidia.com/gpumem": resource.MustParse("500"),
								},
							},
						},
					},
				},
			},
			fit: true,
		},
		{
			name: "InitContainer request exceeds quota directly",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod-init-fail",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "hami-scheduler",
					InitContainers: []corev1.Container{
						{
							Name: "init-massive",
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("1"),
									"nvidia.com/gpumem": resource.MustParse("1500"), // 1500 > 1000 available limit
								},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name: "app1",
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"nvidia.com/gpu":    resource.MustParse("1"),
									"nvidia.com/gpumem": resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			fit: false,
		},
		{
			name: "request ascend",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "hami-scheduler",
					Containers: []corev1.Container{
						{
							Name: "container1",
							SecurityContext: &corev1.SecurityContext{
								Privileged: nil,
							},
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{
									"huawei.com/Ascend910B":        resource.MustParse("1"),
									"huawei.com/Ascend910B-memory": resource.MustParse("1024"),
								},
							},
						},
					},
				},
			},
			fit: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := fitResourceQuota(tc.pod)
			if (err == nil) != tc.fit {
				t.Errorf("Expected fit=%v, but got error: %v", tc.fit, err)
			}
		})
	}
}

// mluPod builds a pod requesting one MLU with the given vmemory and vcore.
func mluPod(ns string, vmemory, vcore string) *corev1.Pod {
	limits := corev1.ResourceList{
		"cambricon.com/mlu":              resource.MustParse("1"),
		"cambricon.com/mlu.smlu.vmemory": resource.MustParse(vmemory),
	}
	if vcore != "" {
		limits["cambricon.com/mlu.smlu.vcore"] = resource.MustParse(vcore)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "mlu-pod", Namespace: ns},
		Spec: corev1.PodSpec{
			SchedulerName: "hami-scheduler",
			Containers: []corev1.Container{{
				Name:      "container1",
				Resources: corev1.ResourceRequirements{Limits: limits},
			}},
		},
	}
}

func addQuota(t *testing.T, qm *device.QuotaManager, ns, resourceName, limit string) {
	t.Helper()

	rq := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourceName("limits." + resourceName): resource.MustParse(limit),
		}},
	}
	qm.AddQuota(rq)
	t.Cleanup(func() {
		qm.DelQuota(rq)
		delete(qm.Quotas, ns)
	})
}

// A quota scoped to one PriorityClass used to be skipped, so admission let
// pods of that class past its limit.
func TestFitResourceQuotaScopedQuota(t *testing.T) {
	resetQuotaManager(t)
	config.SchedulerName = "hami-scheduler"
	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
			MemoryFactor:                 1,
		},
	}
	if err := initTestDevices(t, sConfig); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	ns := "scoped-quota"
	qm := device.NewQuotaManager()
	rq := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "high", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{"limits.nvidia.com/gpumem": resource.MustParse("2000")},
			ScopeSelector: &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
				ScopeName: corev1.ResourceQuotaScopePriorityClass, Operator: corev1.ScopeSelectorOpIn, Values: []string{"high"},
			}}},
		},
	}
	qm.AddQuota(rq)
	t.Cleanup(func() { qm.DelQuota(rq) })

	pod := func(priorityClass string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: ns},
			Spec: corev1.PodSpec{
				PriorityClassName: priorityClass,
				Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
						"nvidia.com/gpu":    resource.MustParse("1"),
						"nvidia.com/gpumem": resource.MustParse("8000"),
					}},
				}},
			},
		}
	}
	if err := fitResourceQuota(pod("high")); err == nil {
		t.Error("a high pod asking for 8000 MiB passed a 2000 MiB quota scoped to high")
	}
	if err := fitResourceQuota(pod("low")); err != nil {
		t.Errorf("a low pod was denied by a quota scoped to high: %v", err)
	}
}

// Quota used to be checked for NVIDIA only, so a namespace limit on any other
// vendor's memory or cores was silently ignored.
func TestFitResourceQuotaNonNvidia(t *testing.T) {
	resetQuotaManager(t)
	config.SchedulerName = "hami-scheduler"

	sConfig := &config.Config{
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
		HygonConfig: hygon.HygonConfig{
			ResourceCountName:  "hygon.com/hcunum",
			ResourceMemoryName: "hygon.com/hcumem",
			ResourceCoreName:   "hygon.com/hcucores",
			// Hygon scales the requested memory by this before recording it.
			MemoryFactor: 2,
		},
	}
	if err := initTestDevices(t, sConfig); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	qm := device.NewQuotaManager()

	// One MLU vmemory unit is 256 MiB, so a limit of 100 units leaves room for
	// 25600 MiB. Comparing the request against the raw 100 would deny every pod.
	addQuota(t, qm, "mlu-mem", "cambricon.com/mlu.smlu.vmemory", "100")
	qm.Quotas["mlu-core"] = &device.DeviceQuota{
		"cambricon.com/mlu.smlu.vcore": &device.Quota{Used: 20, Limit: 50, LimitSet: true},
	}
	addQuota(t, qm, "hcu-mem", "hygon.com/hcumem", "1000")
	t.Cleanup(func() { delete(qm.Quotas, "mlu-core") })

	hcuPod := func(ns, hcumem string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "hcu-pod", Namespace: ns},
			Spec: corev1.PodSpec{
				SchedulerName: "hami-scheduler",
				Containers: []corev1.Container{{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hygon.com/hcunum": resource.MustParse("1"),
							"hygon.com/hcumem": resource.MustParse(hcumem),
						},
					},
				}},
			},
		}
	}

	testCases := []struct {
		name string
		pod  *corev1.Pod
		fit  bool
	}{
		{
			name: "mlu memory within quota",
			pod:  mluPod("mlu-mem", "50", ""),
			fit:  true,
		},
		{
			name: "mlu memory over quota",
			pod:  mluPod("mlu-mem", "200", ""),
			fit:  false,
		},
		{
			name: "mlu cores over quota",
			pod:  mluPod("mlu-core", "1", "60"),
			fit:  false,
		},
		{
			name: "mlu in a namespace with no quota",
			pod:  mluPod("unquotaed", "10000", ""),
			fit:  true,
		},
		{
			name: "hcu memory within quota once the factor is applied",
			pod:  hcuPod("hcu-mem", "800"),
			fit:  true,
		},
		{
			name: "hcu memory over quota",
			pod:  hcuPod("hcu-mem", "1200"),
			fit:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := fitResourceQuota(tc.pod); (err == nil) != tc.fit {
				t.Errorf("fitResourceQuota() error = %v, want fit %v", err, tc.fit)
			}
		})
	}
}

// AMD requests cores as a percentage of a GPU while the quota counts compute
// units, so admission must not compare the two.
func TestFitResourceQuotaAMDCoresAreNotComparedAsPercent(t *testing.T) {
	resetQuotaManager(t)
	if err := initTestDevices(t, &config.Config{
		AMDGPUConfig: amd.AMDConfig{
			ResourceCountName:  "amd.com/gpu",
			ResourceMemoryName: "amd.com/gpumem",
			ResourceCoreName:   "amd.com/gpucores",
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	qm := device.NewQuotaManager()
	addQuota(t, qm, "amd-cores", "amd.com/gpucores", "64")
	addQuota(t, qm, "amd-mem", "amd.com/gpumem", "8000")
	addQuota(t, qm, "amd-cores-zero", "amd.com/gpucores", "0")
	qm.Quotas["amd-cores-one-left"] = &device.DeviceQuota{
		"amd.com/gpucores": &device.Quota{Used: 63, Limit: 64, LimitSet: true},
	}
	qm.Quotas["amd-cores-used-up"] = &device.DeviceQuota{
		"amd.com/gpucores": &device.Quota{Used: 64, Limit: 64, LimitSet: true},
	}
	qm.Quotas["amd-mem-over"] = &device.DeviceQuota{
		"amd.com/gpumem": &device.Quota{Used: 9000, Limit: 8000, LimitSet: true},
	}

	amdPod := func(ns string, limits corev1.ResourceList) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "amd-pod", Namespace: ns},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:      "container1",
					Resources: corev1.ResourceRequirements{Limits: limits},
				}},
			},
		}
	}

	testCases := []struct {
		name string
		pod  *corev1.Pod
		fit  bool
	}{
		{
			name: "default of 100 percent is not 100 compute units",
			pod:  amdPod("amd-cores", corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}),
			fit:  true,
		},
		{
			name: "explicit percentage above the compute unit limit",
			pod: amdPod("amd-cores", corev1.ResourceList{
				"amd.com/gpu":      resource.MustParse("1"),
				"amd.com/gpucores": resource.MustParse("80"),
			}),
			fit: true,
		},
		{
			name: "one compute unit left may be enough",
			pod:  amdPod("amd-cores-one-left", corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}),
			fit:  true,
		},
		{
			name: "core quota used up",
			pod:  amdPod("amd-cores-used-up", corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}),
			fit:  false,
		},
		{
			name: "core quota of 0 blocks all usage",
			pod:  amdPod("amd-cores-zero", corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}),
			fit:  false,
		},
		{
			name: "memory within quota",
			pod: amdPod("amd-mem", corev1.ResourceList{
				"amd.com/gpu":    resource.MustParse("1"),
				"amd.com/gpumem": resource.MustParse("4000"),
			}),
			fit: true,
		},
		{
			name: "memory over quota is still denied",
			pod: amdPod("amd-mem", corev1.ResourceList{
				"amd.com/gpu":    resource.MustParse("1"),
				"amd.com/gpumem": resource.MustParse("9000"),
			}),
			fit: false,
		},
		{
			name: "no memory request in a namespace already over its memory quota",
			pod:  amdPod("amd-mem-over", corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}),
			fit:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := fitResourceQuota(tc.pod); (err == nil) != tc.fit {
				t.Errorf("fitResourceQuota() error = %v, want fit %v", err, tc.fit)
			}
		})
	}
}

// Metax sGPU online pods are charged 0 cores in Fit and AddResourceUsage, so
// admission must not deny them against the vcore quota while still enforcing
// memory quota and offline/normal core quotas.
func TestFitResourceQuotaMetaxOnlineDoesNotChargeCores(t *testing.T) {
	resetQuotaManager(t)
	if err := initTestDevices(t, &config.Config{
		MetaxConfig: metax.MetaxConfig{
			ResourceCountName:   "metax-tech.com/gpu",
			ResourceVCountName:  "metax-tech.com/sgpu",
			ResourceVCoreName:   "metax-tech.com/vcore",
			ResourceVMemoryName: "metax-tech.com/vmemory",
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	qm := device.NewQuotaManager()
	addQuota(t, qm, "metax-cores-tight", "metax-tech.com/vcore", "50")
	addQuota(t, qm, "metax-cores-zero", "metax-tech.com/vcore", "0")
	addQuota(t, qm, "metax-mem", "metax-tech.com/vmemory", "8")
	qm.Quotas["metax-mem-over"] = &device.DeviceQuota{
		"metax-tech.com/vmemory": &device.Quota{Used: 9 * metax.MemoryFactor, Limit: 8 * metax.MemoryFactor, LimitSet: true},
	}

	metaxPod := func(ns, appClass string, limits corev1.ResourceList) *corev1.Pod {
		var annos map[string]string
		if appClass != "" {
			annos = map[string]string{metax.MetaxSGPUAppClass: appClass}
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "metax-pod", Namespace: ns, Annotations: annos},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:      "container1",
					Resources: corev1.ResourceRequirements{Limits: limits},
				}},
			},
		}
	}

	testCases := []struct {
		name string
		pod  *corev1.Pod
		fit  bool
	}{
		{
			name: "online pod with default vcore fits tight core quota",
			pod:  metaxPod("metax-cores-tight", metax.Online, corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1")}),
			fit:  true,
		},
		{
			name: "online pod with explicit vcore fits tight core quota",
			pod: metaxPod("metax-cores-tight", metax.Online, corev1.ResourceList{
				"metax-tech.com/sgpu":  resource.MustParse("1"),
				"metax-tech.com/vcore": resource.MustParse("80"),
			}),
			fit: true,
		},
		{
			name: "online pod fits zero core quota",
			pod:  metaxPod("metax-cores-zero", metax.Online, corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1")}),
			fit:  true,
		},
		{
			name: "offline pod is still checked against core quota",
			pod:  metaxPod("metax-cores-tight", metax.Offline, corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1")}),
			fit:  false,
		},
		{
			name: "normal pod is still checked against core quota",
			pod:  metaxPod("metax-cores-tight", "", corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1")}),
			fit:  false,
		},
		{
			name: "online pod within memory quota",
			pod: metaxPod("metax-mem", metax.Online, corev1.ResourceList{
				"metax-tech.com/sgpu":    resource.MustParse("1"),
				"metax-tech.com/vmemory": resource.MustParse("4"),
			}),
			fit: true,
		},
		{
			name: "online pod over memory quota is still denied",
			pod: metaxPod("metax-mem", metax.Online, corev1.ResourceList{
				"metax-tech.com/sgpu":    resource.MustParse("1"),
				"metax-tech.com/vmemory": resource.MustParse("16"),
			}),
			fit: false,
		},
		{
			name: "online pod with no memory request in namespace already over memory quota is denied",
			pod:  metaxPod("metax-mem-over", metax.Online, corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse("1")}),
			fit:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := fitResourceQuota(tc.pod); (err == nil) != tc.fit {
				t.Errorf("fitResourceQuota() error = %v, want fit %v", err, tc.fit)
			}
		})
	}
}

func TestFitResourceQuotaAWSNeuronCoreRequest(t *testing.T) {
	resetQuotaManager(t)
	if err := initTestDevices(t, &config.Config{AWSNeuronConfig: awsneuron.AWSNeuronConfig{
		ResourceCountName: "aws.amazon.com/neuron",
		ResourceCoreName:  "aws.amazon.com/neuroncore",
	}}); err != nil {
		t.Fatal(err)
	}
	quota := device.NewQuotaManager()
	quota.Quotas["neuron-core-limit"] = &device.DeviceQuota{
		"aws.amazon.com/neuroncore": &device.Quota{Limit: 5, LimitSet: true},
	}
	t.Cleanup(func() { delete(quota.Quotas, "neuron-core-limit") })
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "neuron-core-limit"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"aws.amazon.com/neuroncore": resource.MustParse("6"),
			}},
		}}},
	}
	if err := fitResourceQuota(pod); err == nil {
		t.Fatal("six requested NeuronCores must exceed a five-core quota")
	}
	pod.Spec.Containers[0].Resources.Limits["aws.amazon.com/neuroncore"] = resource.MustParse("4")
	if err := fitResourceQuota(pod); err != nil {
		t.Fatal("four requested NeuronCores should fit a five-core quota")
	}
	quota.AddUsage(pod, device.PodDevices{awsneuron.AWSNeuronDevice: {{
		{Usedcores: 1}, {Usedcores: 2}, {Usedcores: 4}, {Usedcores: 8},
	}}})
	if used := (*quota.Quotas["neuron-core-limit"])["aws.amazon.com/neuroncore"].Used; used != 4 {
		t.Fatalf("quota used = %d, want 4 allocated NeuronCores", used)
	}
}

// A pod asking for two MLUs consumes twice the per-device memory.
func TestFitResourceQuotaCountsEveryDevice(t *testing.T) {
	resetQuotaManager(t)
	config.SchedulerName = "hami-scheduler"

	sConfig := &config.Config{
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
	}
	if err := initTestDevices(t, sConfig); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	qm := device.NewQuotaManager()
	// 60 units is 15360 MiB of headroom.
	addQuota(t, qm, "mlu-multi", "cambricon.com/mlu.smlu.vmemory", "60")

	pod := mluPod("mlu-multi", "40", "")
	pod.Spec.Containers[0].Resources.Limits["cambricon.com/mlu"] = resource.MustParse("2")

	// 2 x 40 units is 80, past the 60 unit limit, even though one device fits.
	if err := fitResourceQuota(pod); err == nil {
		t.Errorf("fitResourceQuota() = nil error, want a denial: two devices should each count against the quota: %v", err)
	}
}

// A count of zero is how a workload says "no device", not a malformed request,
// so admission has to let it through. The webhook runs fitResourceQuota on
// every pod it sees, so treating zero as invalid here would deny ordinary CPU
// pods whose chart renders the GPU count as 0.
func TestFitResourceQuotaAllowsZeroCount(t *testing.T) {
	config.SchedulerName = "hami-scheduler"

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
			MemoryFactor:                 1,
		},
	}
	if err := initTestDevices(t, sConfig); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "zero-gpu", Namespace: "zero-gpu-ns"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"nvidia.com/gpu": *resource.NewQuantity(0, resource.BinarySI),
					},
				},
			}},
		},
	}

	if err := fitResourceQuota(pod); err != nil {
		t.Errorf("fitResourceQuota() = %v, want nil: a zero count means no device is requested, not an invalid request", err)
	}
}

// Ascend applies a configurable factor to the memory it records, so the limit
// has to be raised by the same factor or pods that are within quota get denied.
func TestFitResourceQuotaAscendMemoryFactor(t *testing.T) {
	resetQuotaManager(t)
	config.SchedulerName = "hami-scheduler"

	fs := flag.NewFlagSet("ascend-quota-test", flag.ContinueOnError)
	ascend.ParseConfig(fs)
	if err := fs.Parse([]string{"--enable-ascend=true"}); err != nil {
		t.Fatalf("failed to enable the ascend backend: %v", err)
	}
	t.Cleanup(func() {
		restore := flag.NewFlagSet("ascend-quota-restore", flag.ContinueOnError)
		ascend.ParseConfig(restore)
		_ = restore.Parse([]string{"--enable-ascend=false"})
	})

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultGPUNum:                1,
			MemoryFactor:                 1,
		},
		VNPUs: ascend.VNPUs{
			Configs: []ascend.VNPUConfig{{
				CommonWord:         "Ascend910B",
				ResourceName:       "huawei.com/Ascend910B",
				ResourceMemoryName: "huawei.com/Ascend910B-memory",
				ResourceCoreName:   "huawei.com/Ascend910B-core",
				MemoryCapacity:     65536,
				MemoryAllocatable:  65536,
				MemoryFactor:       4,
			}},
		},
	}
	if err := initTestDevices(t, sConfig); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}
	if _, ok := device.GetDevices()["Ascend910B"]; !ok {
		t.Fatal("the ascend backend was not registered, the test would pass vacuously")
	}

	qm := device.NewQuotaManager()
	addQuota(t, qm, "ascend", "huawei.com/Ascend910B-memory", "8192")

	// Requesting -core keeps the raw scaled value instead of rounding to a
	// template, which makes the arithmetic here easy to follow.
	ascendPod := func(mem string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "ascend-pod", Namespace: "ascend"},
			Spec: corev1.PodSpec{
				SchedulerName: "hami-scheduler",
				Containers: []corev1.Container{{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"huawei.com/Ascend910B":        resource.MustParse("1"),
							"huawei.com/Ascend910B-memory": resource.MustParse(mem),
							"huawei.com/Ascend910B-core":   resource.MustParse("1"),
						},
					},
				}},
			},
		}
	}

	// 4096 x factor 4 is 16384, against a limit of 8192 x 4 = 32768.
	if err := fitResourceQuota(ascendPod("4096")); err != nil {
		t.Errorf("fitResourceQuota() = %v, want nil: the limit must be scaled by the same factor as the request", err)
	}
	// 8192 x 4 is 32768 used against 32768 available, and 8193 pushes it over.
	if err := fitResourceQuota(ascendPod("8193")); err == nil {
		t.Error("fitResourceQuota() = nil error, want a denial: the request exceeds the scaled limit")
	}
}

func TestNonGPUPodAllowedAdmission(t *testing.T) {
	prevSchedulerName := config.SchedulerName
	prevForceOverwrite := config.ForceOverwriteDefaultScheduler
	t.Cleanup(func() {
		config.SchedulerName = prevSchedulerName
		config.ForceOverwriteDefaultScheduler = prevForceOverwrite
	})

	config.SchedulerName = "hami-scheduler"
	config.ForceOverwriteDefaultScheduler = false

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}

	if err := initTestDevices(t, sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}

	// Pod with NO GPU resources at all - should be allowed through
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "non-gpu-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "cpu-only",
					Image: "busybox",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	corev1.AddToScheme(scheme)
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	podBytes, err := runtime.Encode(codec, pod)
	if err != nil {
		t.Fatalf("Error encoding pod: %v", err)
	}

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "non-gpu-uid",
			Namespace: "default",
			Name:      "non-gpu-pod",
			Object: runtime.RawExtension{
				Raw: podBytes,
			},
		},
	}

	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("Error creating WebHook: %v", err)
	}

	resp := wh.Handle(context.Background(), req)
	if !resp.Allowed {
		t.Errorf("Expected non-GPU pod to be allowed, but got denied: %v", resp.Result)
	}
}

func TestEmptyContainersDenied(t *testing.T) {
	// Pod with no containers should be denied
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "empty-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{},
		},
	}

	scheme := runtime.NewScheme()
	corev1.AddToScheme(scheme)
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	podBytes, err := runtime.Encode(codec, pod)
	if err != nil {
		t.Fatalf("Error encoding pod: %v", err)
	}

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "empty-uid",
			Namespace: "default",
			Name:      "empty-pod",
			Object: runtime.RawExtension{
				Raw: podBytes,
			},
		},
	}

	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("Error creating WebHook: %v", err)
	}

	resp := wh.Handle(context.Background(), req)
	if resp.Allowed {
		t.Errorf("Expected pod with no containers to be denied, but got allowed")
	}
}

func TestSchedulerNameEmptyNoOverwrite(t *testing.T) {
	prevSchedulerName := config.SchedulerName
	prevForceOverwrite := config.ForceOverwriteDefaultScheduler
	t.Cleanup(func() {
		config.SchedulerName = prevSchedulerName
		config.ForceOverwriteDefaultScheduler = prevForceOverwrite
	})

	config.SchedulerName = "hami-scheduler"
	config.ForceOverwriteDefaultScheduler = false

	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
		},
	}

	if err := initTestDevices(t, sConfig); err != nil {
		klog.Fatalf("Failed to initialize devices with config: %v", err)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "container1",
					SecurityContext: &corev1.SecurityContext{
						Privileged: nil,
					},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"hami.io/gpu": resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	scheme := runtime.NewScheme()
	corev1.AddToScheme(scheme)
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	podBytes, err := runtime.Encode(codec, pod)
	if err != nil {
		t.Fatalf("Error encoding pod: %v", err)
	}

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "test-uid",
			Namespace: "default",
			Name:      "test-pod",
			Object: runtime.RawExtension{
				Raw: podBytes,
			},
		},
	}

	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("Error creating WebHook: %v", err)
	}

	resp := wh.Handle(context.Background(), req)
	if !resp.Allowed {
		t.Fatalf("Expected allowed response, but got: %v", resp)
	}
	if len(resp.Patches) == 0 {
		t.Fatalf("Expected patches for schedulerName injection, got none")
	}
	found := false
	for _, patch := range resp.Patches {
		if patch.Path != "/spec/schedulerName" {
			continue
		}
		if patch.Operation != "add" && patch.Operation != "replace" {
			continue
		}
		if value, ok := patch.Value.(string); ok && value == config.SchedulerName {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Expected schedulerName patch to %q, got patches: %+v", config.SchedulerName, resp.Patches)
	}
}

func TestFitResourceQuota_InitContainerPeakSequence(t *testing.T) {
	resetQuotaManager(t)
	config.SchedulerName = "hami-scheduler"
	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
			MemoryFactor:                 1,
		},
	}
	if err := initTestDevices(t, sConfig); err != nil {
		t.Fatalf("Failed to initialize devices with config: %v", err)
	}

	ns := "default"
	qm := device.NewQuotaManager()

	// initial quota: 30000 limit, 0 used
	qm.Quotas[ns] = &device.DeviceQuota{
		"nvidia.com/gpumem":   &device.Quota{Used: 0, Limit: 30000, LimitSet: true},
		"nvidia.com/gpucores": &device.Quota{Used: 0, Limit: 0},
	}
	t.Cleanup(func() { delete(qm.Quotas, ns) })

	makePod := func(name string, initMem, appMem int64) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
			},
			Spec: corev1.PodSpec{
				SchedulerName: "hami-scheduler",
				InitContainers: []corev1.Container{
					{
						Name:  "init",
						Image: "busybox",
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"nvidia.com/gpu":    resource.MustParse("1"),
								"nvidia.com/gpumem": *resource.NewQuantity(initMem, resource.DecimalSI),
							},
						},
					},
				},
				Containers: []corev1.Container{
					{
						Name:  "app",
						Image: "busybox",
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{
								"nvidia.com/gpu":    resource.MustParse("1"),
								"nvidia.com/gpumem": *resource.NewQuantity(appMem, resource.DecimalSI),
							},
						},
					},
				},
			},
		}
	}

	// Step 1: Pod1 (init 20000, app 10000) should be allowed
	pod1 := makePod("pod1", 20000, 10000)
	if err := fitResourceQuota(pod1); err != nil {
		t.Fatalf("Step 1 failed: pod1 should be allowed (peak 20000 ≤ 30000): %v", err)
	}

	// Simulate pod1 scheduled → record its peak usage (20000)
	if dq, ok := qm.Quotas[ns]; ok {
		if q, ok := (*dq)["nvidia.com/gpumem"]; ok {
			q.Used = 20000
		} else {
			(*dq)["nvidia.com/gpumem"] = &device.Quota{Used: 20000, Limit: 30000, LimitSet: true}
		}
	}

	// Step 2: Pod2 (same) must be DENIED
	pod2 := makePod("pod2", 20000, 10000)
	if err := fitResourceQuota(pod2); err == nil {
		t.Fatal("Step 2 failed: pod2 should be denied (total used 20000 + request 20000 > 30000)")
	}

	// Step 3: Pod1 init finished → usage drops to app only (10000)
	if dq, ok := qm.Quotas[ns]; ok {
		if q, ok := (*dq)["nvidia.com/gpumem"]; ok {
			q.Used = 10000
		}
	}

	// Now pod2 should be allowed
	if err := fitResourceQuota(pod2); err != nil {
		t.Fatalf("Step 3 failed: pod2 should be allowed after pod1 init finished (total 10000+20000=30000): %v", err)
	}
}

func TestFitResourceQuota_SidecarOrdering(t *testing.T) {
	resetQuotaManager(t)
	config.SchedulerName = "hami-scheduler"
	sConfig := &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
			ResourceCoreName:             "nvidia.com/gpucores",
			DefaultMemory:                0,
			DefaultCores:                 0,
			DefaultGPUNum:                1,
			MemoryFactor:                 1,
		},
	}
	if err := initTestDevices(t, sConfig); err != nil {
		t.Fatalf("Failed to initialize devices with config: %v", err)
	}

	qm := device.NewQuotaManager()
	qm.Quotas["sc-order"] = &device.DeviceQuota{
		"nvidia.com/gpumem":   &device.Quota{Used: 0, Limit: 10000, LimitSet: true},
		"nvidia.com/gpucores": &device.Quota{Used: 0, Limit: 100, LimitSet: true},
	}
	// Headroom 7500 mem: sits between the ordered interleaved peak (7000)
	// and the order-blind value (8000), and below the sidecar+app steady
	// state (8000) of the design case.
	qm.Quotas["sc-order-tight"] = &device.DeviceQuota{
		"nvidia.com/gpumem": &device.Quota{Used: 0, Limit: 7500, LimitSet: true},
	}
	t.Cleanup(func() {
		delete(qm.Quotas, "sc-order")
		delete(qm.Quotas, "sc-order-tight")
	})

	always := corev1.ContainerRestartPolicyAlways
	gpuInit := func(name string, mem, cores int64, sidecar bool) corev1.Container {
		c := corev1.Container{
			Name:  name,
			Image: "busybox",
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"nvidia.com/gpu":    resource.MustParse("1"),
					"nvidia.com/gpumem": *resource.NewQuantity(mem, resource.DecimalSI),
				},
			},
		}
		if cores > 0 {
			c.Resources.Limits["nvidia.com/gpucores"] = *resource.NewQuantity(cores, resource.DecimalSI)
		}
		if sidecar {
			c.RestartPolicy = &always
		}
		return c
	}
	makePod := func(name, ns string, inits []corev1.Container, appMem int64) *corev1.Pod {
		app := corev1.Container{Name: "app", Image: "busybox"}
		if appMem > 0 {
			app.Resources = corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					"nvidia.com/gpu":    resource.MustParse("1"),
					"nvidia.com/gpumem": *resource.NewQuantity(appMem, resource.DecimalSI),
				},
			}
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1.PodSpec{
				SchedulerName:  "hami-scheduler",
				InitContainers: inits,
				Containers:     []corev1.Container{app},
			},
		}
	}

	testCases := []struct {
		name string
		pod  *corev1.Pod
		fit  bool
	}{
		{
			// test1 has exited before test2 starts: peak is
			// max(5000, 8000) = 8000 mem and max(50, 80) = 80 cores.
			name: "regular then sidecar never overlap (review case)",
			pod: makePod("review-case", "sc-order", []corev1.Container{
				gpuInit("test1", 5000, 50, false),
				gpuInit("test2", 8000, 80, true),
			}, 0),
			fit: true,
		},
		{
			// Same containers, opposite order: the sidecar is still
			// running while the regular init runs, so 13000/130 is
			// correctly charged and exceeds the quota.
			name: "sidecar then regular overlap and are denied",
			pod: makePod("review-case-reversed", "sc-order", []corev1.Container{
				gpuInit("test2", 8000, 80, true),
				gpuInit("test1", 5000, 50, false),
			}, 0),
			fit: false,
		},
		{
			name: "interleaved inits use the running sidecar sum",
			pod: makePod("interleaved", "sc-order-tight", []corev1.Container{
				gpuInit("init-a", 5000, 0, false),
				gpuInit("sc", 3000, 0, true),
				gpuInit("init-b", 4000, 0, false),
			}, 1000),
			fit: true,
		},
		{
			// Steady state must SUM sidecar and app (design case):
			// 4000 + 4000 = 8000 > 7500. A max() here would wrongly admit.
			name: "sidecar plus app steady state is summed",
			pod: makePod("steady-sum", "sc-order-tight", []corev1.Container{
				gpuInit("sc", 4000, 0, true),
			}, 4000),
			fit: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := fitResourceQuota(tc.pod); (err == nil) != tc.fit {
				t.Errorf("fitResourceQuota() error = %v, want fit %v", err, tc.fit)
			}
		})
	}
}

func TestHandleNumaAlignmentAnnotation(t *testing.T) {
	tests := []struct {
		name       string
		value      string
		wantDenied bool
	}{
		{name: "best-effort is admitted", value: "best-effort", wantDenied: false},
		{name: "invalid value is denied", value: "bogus", wantDenied: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "numa-pod",
					Namespace:   "default",
					Annotations: map[string]string{util.NumaAlignmentAnnotationKey: test.value},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
						},
					}},
				},
			}

			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
			podBytes, err := runtime.Encode(codec, pod)
			if err != nil {
				t.Fatalf("Error encoding pod: %v", err)
			}

			req := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID: "test-uid", Namespace: "default", Name: "numa-pod",
					Object: runtime.RawExtension{Raw: podBytes},
				},
			}

			wh, err := NewWebHook()
			if err != nil {
				t.Fatalf("Error creating webhook: %v", err)
			}
			resp := wh.Handle(context.Background(), req)

			if test.wantDenied {
				if resp.Allowed {
					t.Fatalf("expected denial, got allowed: %+v", resp.Result)
				}
				if !strings.Contains(resp.Result.Message, "invalid") {
					t.Fatalf("expected invalid-annotation message, got %q", resp.Result.Message)
				}
			} else if !resp.Allowed {
				t.Fatalf("expected admission, got denied: %+v", resp.Result)
			}
		})
	}
}

func TestHandleSchedulerPolicyAnnotation(t *testing.T) {
	nvidiaDevice, ok := device.GetDevices()[nvidia.NvidiaGPUDevice]
	if !ok {
		t.Fatal("NVIDIA device is not registered")
	}
	resourceName := corev1.ResourceName(nvidiaDevice.GetResourceNames().ResourceCountName)

	tests := []struct {
		name        string
		annotations map[string]string
		hasResource bool
		wantDenied  bool
		wantMessage string
	}{
		{
			name:        "binpack is admitted",
			annotations: map[string]string{util.GPUSchedulerPolicyAnnotationKey: "binpack"},
			hasResource: true,
		},
		{
			name:        "padded chain is admitted",
			annotations: map[string]string{util.GPUSchedulerPolicyAnnotationKey: "binpack, numa"},
			hasResource: true,
		},
		{
			name:        "node spread is admitted",
			annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: "spread"},
			hasResource: true,
		},
		{
			name:        "gpu typo is denied",
			annotations: map[string]string{util.GPUSchedulerPolicyAnnotationKey: "binpakc"},
			hasResource: true,
			wantDenied:  true,
			wantMessage: util.GPUSchedulerPolicyAnnotationKey,
		},
		{
			name:        "conflicting node sort keys are denied",
			annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: "binpack,spread"},
			hasResource: true,
			wantDenied:  true,
			wantMessage: util.NodeSchedulerPolicyAnnotationKey,
		},
		{
			name:        "superpod and binpack chain is admitted",
			annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: "superpod,binpack"},
			hasResource: true,
		},
		{
			name:        "unknown node policy is denied",
			annotations: map[string]string{util.NodeSchedulerPolicyAnnotationKey: "binpack,unknown"},
			hasResource: true,
			wantDenied:  true,
			wantMessage: util.NodeSchedulerPolicyAnnotationKey,
		},
		{
			name:        "gpu typo without HAMi resource is admitted",
			annotations: map[string]string{util.GPUSchedulerPolicyAnnotationKey: "binpakc"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			container := corev1.Container{Name: "container1"}
			if test.hasResource {
				container.Resources = corev1.ResourceRequirements{
					Limits: corev1.ResourceList{resourceName: resource.MustParse("1")},
				}
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "policy-pod",
					Namespace:   "default",
					Annotations: test.annotations,
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{container}},
			}

			resp := admitPod(t, pod)

			if test.wantDenied {
				if resp.Allowed {
					t.Fatalf("expected denial, got allowed: %+v", resp.Result)
				}
				if !strings.Contains(resp.Result.Message, test.wantMessage) {
					t.Fatalf("expected message to mention %s, got %q", test.wantMessage, resp.Result.Message)
				}
				return
			}
			if !resp.Allowed {
				t.Fatalf("expected admission, got denied: %+v", resp.Result)
			}
		})
	}
}

func TestInjectSuperpodAffinity(t *testing.T) {
	newPod := func(policy string, labels map[string]string, affinity *corev1.Affinity) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec:       corev1.PodSpec{Affinity: affinity},
		}
		if policy != "" {
			pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: policy}
		}
		return pod
	}

	t.Run("inactive policy leaves affinity unchanged", func(t *testing.T) {
		pod := newPod("binpack", map[string]string{util.TaskIDLabel: "task-1"}, nil)
		injectSuperpodAffinity(pod)
		if pod.Spec.Affinity != nil {
			t.Fatalf("unexpected affinity: %#v", pod.Spec.Affinity)
		}
	})

	t.Run("missing task id leaves affinity unchanged", func(t *testing.T) {
		pod := newPod("superpod", nil, nil)
		injectSuperpodAffinity(pod)
		if pod.Spec.Affinity != nil {
			t.Fatalf("unexpected affinity: %#v", pod.Spec.Affinity)
		}
	})

	t.Run("creates required affinity for task", func(t *testing.T) {
		pod := newPod("binpack,superpod", map[string]string{util.TaskIDLabel: "task-1"}, nil)
		injectSuperpodAffinity(pod)
		if pod.Spec.Affinity == nil || pod.Spec.Affinity.PodAffinity == nil {
			t.Fatal("expected pod affinity to be initialized")
		}
		terms := pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if len(terms) != 1 {
			t.Fatalf("got %d required terms, want 1", len(terms))
		}
		if terms[0].TopologyKey != util.SuperPodIDLabel {
			t.Fatalf("topology key = %q, want %q", terms[0].TopologyKey, util.SuperPodIDLabel)
		}
		if got := terms[0].LabelSelector.MatchLabels[util.TaskIDLabel]; got != "task-1" {
			t.Fatalf("task selector = %q, want task-1", got)
		}
	})

	t.Run("preserves unrelated terms and does not duplicate superpod term", func(t *testing.T) {
		userTerm := corev1.PodAffinityTerm{TopologyKey: "zone"}
		pod := newPod("superpod", map[string]string{util.TaskIDLabel: "task-1"}, &corev1.Affinity{
			PodAffinity: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{userTerm},
			},
		})
		injectSuperpodAffinity(pod)
		injectSuperpodAffinity(pod)

		terms := pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if len(terms) != 2 {
			t.Fatalf("got %d required terms, want existing term plus one superpod term", len(terms))
		}
		if terms[0].TopologyKey != userTerm.TopologyKey || terms[1].TopologyKey != util.SuperPodIDLabel {
			t.Fatalf("unexpected required terms: %#v", terms)
		}
	})

	t.Run("existing superpod term for another task does not suppress injection", func(t *testing.T) {
		existing := corev1.PodAffinityTerm{
			TopologyKey: util.SuperPodIDLabel,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{util.TaskIDLabel: "task-2"},
			},
		}
		pod := newPod("superpod", map[string]string{util.TaskIDLabel: "task-1"}, &corev1.Affinity{
			PodAffinity: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{existing},
			},
		})
		injectSuperpodAffinity(pod)
		terms := pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if len(terms) != 2 || terms[0].LabelSelector.MatchLabels[util.TaskIDLabel] != "task-2" ||
			terms[1].LabelSelector.MatchLabels[util.TaskIDLabel] != "task-1" {
			t.Fatalf("expected existing term and an injected task-1 term, got %#v", terms)
		}
	})

	t.Run("matching superpod term is not duplicated", func(t *testing.T) {
		existing := corev1.PodAffinityTerm{
			TopologyKey: util.SuperPodIDLabel,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{util.TaskIDLabel: "task-1"},
			},
		}
		pod := newPod("superpod", map[string]string{util.TaskIDLabel: "task-1"}, &corev1.Affinity{
			PodAffinity: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{existing},
			},
		})
		injectSuperpodAffinity(pod)
		terms := pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if len(terms) != 1 || terms[0].LabelSelector.MatchLabels[util.TaskIDLabel] != "task-1" {
			t.Fatalf("matching term was changed or duplicated: %#v", terms)
		}
	})
}

func TestHandleDoesNotInjectSuperpodAffinityWithoutHAMiResources(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "non-hami-superpod-pod",
			Namespace: "default",
			Labels:    map[string]string{util.TaskIDLabel: "task-1"},
			Annotations: map[string]string{
				util.NodeSchedulerPolicyAnnotationKey: "superpod",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "container1"}},
		},
	}

	resp := admitPod(t, pod)
	if !resp.Allowed {
		t.Fatalf("expected non-HAMi pod to be admitted, got denied: %+v", resp.Result)
	}
	if len(resp.Patches) != 0 {
		t.Fatalf("expected no mutations for pod without HAMi resources, got patches: %+v", resp.Patches)
	}
}

func TestHandleDeviceScoringWeightsAnnotation(t *testing.T) {
	nvidiaDevice, ok := device.GetDevices()[nvidia.NvidiaGPUDevice]
	if !ok {
		t.Fatal("NVIDIA device is not registered")
	}
	resourceName := corev1.ResourceName(nvidiaDevice.GetResourceNames().ResourceCountName)

	tests := []struct {
		name              string
		annotationPresent bool
		value             string
		hasResource       bool
		wantDenied        bool
	}{
		{name: "missing annotation is admitted", hasResource: true, wantDenied: false},
		{name: "valid weights with HAMi resource are admitted", annotationPresent: true, value: "slot=1,core=1,memory=3", hasResource: true, wantDenied: false},
		{name: "missing dimension with HAMi resource is denied", annotationPresent: true, value: "slot=1,core=1", hasResource: true, wantDenied: true},
		{name: "non-integer weight with HAMi resource is denied", annotationPresent: true, value: "slot=1,core=high,memory=3", hasResource: true, wantDenied: true},
		{name: "invalid weights without HAMi resource are admitted", annotationPresent: true, value: "slot=1,core=1", wantDenied: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var annotations map[string]string
			if test.annotationPresent {
				annotations = map[string]string{util.DeviceScoringWeightsAnnotationKey: test.value}
			}
			container := corev1.Container{Name: "container1"}
			if test.hasResource {
				container.Resources = corev1.ResourceRequirements{
					Limits: corev1.ResourceList{resourceName: resource.MustParse("1")},
				}
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "weights-pod",
					Namespace:   "default",
					Annotations: annotations,
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{container}},
			}

			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
			podBytes, err := runtime.Encode(codec, pod)
			if err != nil {
				t.Fatalf("Error encoding pod: %v", err)
			}

			req := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID: "test-uid", Namespace: "default", Name: "weights-pod",
					Object: runtime.RawExtension{Raw: podBytes},
				},
			}

			wh, err := NewWebHook()
			if err != nil {
				t.Fatalf("Error creating webhook: %v", err)
			}
			resp := wh.Handle(context.Background(), req)

			if test.wantDenied {
				if resp.Allowed {
					t.Fatalf("expected denial, got allowed: %+v", resp.Result)
				}
				if !strings.Contains(resp.Result.Message, "invalid") {
					t.Fatalf("expected invalid-annotation message, got %q", resp.Result.Message)
				}
			} else if !resp.Allowed {
				t.Fatalf("expected admission, got denied: %+v", resp.Result)
			}
		})
	}
}

// admitPod runs the webhook over pod and returns the response.
func admitPod(t *testing.T, pod *corev1.Pod) admission.Response {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to build the scheme: %v", err)
	}
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	podBytes, err := runtime.Encode(codec, pod)
	if err != nil {
		t.Fatalf("failed to encode the pod: %v", err)
	}

	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("failed to create the webhook: %v", err)
	}
	return wh.Handle(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "test-uid",
			Namespace: pod.Namespace,
			Name:      pod.Name,
			Object:    runtime.RawExtension{Raw: podBytes},
		},
	})
}

func gpuPodWithAnnotations(annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "forged",
			Namespace:   "team-b",
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			SchedulerName: "different-scheduler",
			Containers: []corev1.Container{{
				Name: "main",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1")},
				},
			}},
		},
	}
}

// The device plugin hands out devices from these annotations, so a pod must
// not arrive already carrying them. Routing the pod at another scheduler used
// to skip every check below, which is what made this reachable.
//
// Reproduce on a cluster (issue #3041): create a pod with
// schedulerName: default-scheduler, nvidia.com/gpu: 1, and one of the
// annotations this test iterates over set by hand, for example
// hami.io/vgpu-devices-to-allocate: "GPU-<uuid>,NVIDIA,20000,100:;". Before
// this fix it was admitted and the device plugin served the named GPU with
// no HAMi accounting or quota. admitPod below is that same request replayed
// against the webhook directly, so it needs no cluster.
func TestForgedAllocationAnnotationsDenied(t *testing.T) {
	config.SchedulerName = "hami-scheduler"
	if err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
			ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	for _, key := range []string{
		util.AssignedNodeAnnotations,
		util.BindTimeAnnotations,
		util.DeviceBindPhase,
		util.AssignedTimeAnnotations,
		util.AllocationIDAnnotation,
		nvidia.MigAllocationsAnnotation,
		device.InRequestDevices[nvidia.NvidiaGPUDevice],
		device.SupportDevices[nvidia.NvidiaGPUDevice],
		remotegpu.LupineServerAnno,
		remotegpu.ServerDevicesAnno,
		remotegpu.VisibleDevicesAnnoPrefix + "main",
	} {
		t.Run(key, func(t *testing.T) {
			resp := admitPod(t, gpuPodWithAnnotations(map[string]string{key: "forged"}))
			if resp.Allowed {
				t.Fatalf("pod presetting %s was admitted", key)
			}
			if !strings.Contains(resp.Result.Message, key) {
				t.Errorf("denial message %q does not name %s", resp.Result.Message, key)
			}
		})
	}
}

// updatePod replays an update of oldPod into newPod by username and returns the
// response.
func updatePod(t *testing.T, oldPod, newPod *corev1.Pod, username string) admission.Response {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to build the scheme: %v", err)
	}
	codec := serializer.NewCodecFactory(scheme).LegacyCodec(corev1.SchemeGroupVersion)
	oldBytes, err := runtime.Encode(codec, oldPod)
	if err != nil {
		t.Fatalf("failed to encode the old pod: %v", err)
	}
	newBytes, err := runtime.Encode(codec, newPod)
	if err != nil {
		t.Fatalf("failed to encode the new pod: %v", err)
	}

	wh, err := NewWebHook()
	if err != nil {
		t.Fatalf("failed to create the webhook: %v", err)
	}
	return wh.Handle(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID:       "test-uid",
			Namespace: newPod.Namespace,
			Name:      newPod.Name,
			Operation: admissionv1.Update,
			UserInfo:  authenticationv1.UserInfo{Username: username},
			Object:    runtime.RawExtension{Raw: newBytes},
			OldObject: runtime.RawExtension{Raw: oldBytes},
		},
	})
}

func initHAMiScheduler(t *testing.T) {
	t.Helper()

	config.SchedulerName = "hami-scheduler"
	initNvidiaDevices(t)
}

// allowNodeWriters answers the webhook's access review the way RBAC answers it
// for HAMi's own writers: allowed for the given usernames, refused for the rest.
func allowNodeWriters(t *testing.T, usernames ...string) {
	t.Helper()

	allowed := make(map[string]bool, len(usernames))
	for _, username := range usernames {
		allowed[username] = true
	}
	kubeClient := fake.NewClientset()
	kubeClient.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review, ok := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		if !ok {
			return false, nil, nil
		}
		review.Status.Allowed = allowed[review.Spec.User]
		return true, review, nil
	})
	previous := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = previous })
}

func scheduledGPUPod(schedulerName string, annotations map[string]string) *corev1.Pod {
	pod := gpuPodWithAnnotations(annotations)
	pod.Spec.SchedulerName = schedulerName
	return pod
}

// Denying these annotations at create leaves the pod reachable through a plain
// patch, which is the same forgery a step later: the pod is admitted clean,
// then given the annotations the device plugin allocates from.
//
// Reproduce on a cluster (issue #3041): create the pod from
// TestForgedAllocationAnnotationsDenied without the annotations, so it is
// admitted, then kubectl annotate it with, for example,
// hami.io/vgpu-devices-to-allocate: "GPU-<uuid>,NVIDIA,20000,100:;". Before
// this fix nothing looked at the pod again and the device plugin served the
// named GPU.
func TestPatchedAllocationAnnotationsDenied(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t)

	for _, key := range []string{
		util.AssignedNodeAnnotations,
		util.BindTimeAnnotations,
		util.DeviceBindPhase,
		util.AssignedTimeAnnotations,
		util.AllocationIDAnnotation,
		nvidia.MigAllocationsAnnotation,
		device.InRequestDevices[nvidia.NvidiaGPUDevice],
		device.SupportDevices[nvidia.NvidiaGPUDevice],
		remotegpu.LupineServerAnno,
		remotegpu.ServerDevicesAnno,
		remotegpu.VisibleDevicesAnnoPrefix + "main",
	} {
		t.Run(key, func(t *testing.T) {
			oldPod := scheduledGPUPod("hami-scheduler", nil)
			newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "forged"})
			resp := updatePod(t, oldPod, newPod, "kubernetes-admin")
			if resp.Allowed {
				t.Fatalf("patching %s in was allowed", key)
			}
			if !strings.Contains(resp.Result.Message, key) {
				t.Errorf("denial message %q does not name %s", resp.Result.Message, key)
			}
		})
	}
}

// A workload service account holding update on pods is the caller the create
// path already turns away, and holds none of the node access HAMi's writers do.
func TestWorkloadServiceAccountUpdateDenied(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t, "system:serviceaccount:hami-system:hami-scheduler")
	key := device.InRequestDevices[nvidia.NvidiaGPUDevice]

	oldPod := scheduledGPUPod("hami-scheduler", nil)
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "forged"})
	resp := updatePod(t, oldPod, newPod, "system:serviceaccount:team-b:builder")
	if resp.Allowed {
		t.Fatal("a workload service account wrote an allocation")
	}
}

// Rewriting or dropping a value the scheduler already wrote is the same
// forgery: it points the device plugin at another GPU, or hides the pod's
// usage from it.
func TestSchedulerOwnedAnnotationRewriteDenied(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t)
	key := device.InRequestDevices[nvidia.NvidiaGPUDevice]

	t.Run("rewrite", func(t *testing.T) {
		oldPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "GPU-real,NVIDIA,2000,10:;"})
		newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "GPU-other,NVIDIA,20000,100:;"})
		if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); resp.Allowed {
			t.Fatal("rewriting the allocation was allowed")
		}
	})

	t.Run("rewrite remote gpu visible devices", func(t *testing.T) {
		visKey := remotegpu.VisibleDevicesAnnoPrefix + "worker"
		oldPod := scheduledGPUPod("hami-scheduler", map[string]string{visKey: "0"})
		newPod := scheduledGPUPod("hami-scheduler", map[string]string{visKey: "0,1"})
		if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); resp.Allowed {
			t.Fatal("rewriting remote-gpu visible devices was allowed")
		}
	})

	t.Run("drop remote gpu visible devices", func(t *testing.T) {
		visKey := remotegpu.VisibleDevicesAnnoPrefix + "worker"
		oldPod := scheduledGPUPod("hami-scheduler", map[string]string{visKey: "0"})
		newPod := scheduledGPUPod("hami-scheduler", nil)
		if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); resp.Allowed {
			t.Fatal("dropping remote-gpu visible devices was allowed")
		}
	})

	t.Run("unchanged remote gpu visible devices allows unrelated update", func(t *testing.T) {
		visKey := remotegpu.VisibleDevicesAnnoPrefix + "worker"
		oldPod := scheduledGPUPod("hami-scheduler", map[string]string{visKey: "0"})
		newPod := scheduledGPUPod("hami-scheduler", map[string]string{visKey: "0", "example.com/note": "ok"})
		if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("unrelated update was denied: %v", resp.Result)
		}
	})

	t.Run("scheduler writing remote gpu visible devices is allowed", func(t *testing.T) {
		allowNodeWriters(t, "system:serviceaccount:hami-system:hami-scheduler")
		visKey := remotegpu.VisibleDevicesAnnoPrefix + "worker"
		oldPod := scheduledGPUPod("hami-scheduler", nil)
		newPod := scheduledGPUPod("hami-scheduler", map[string]string{visKey: "0"})
		if resp := updatePod(t, oldPod, newPod, "system:serviceaccount:hami-system:hami-scheduler"); !resp.Allowed {
			t.Fatalf("scheduler writing remote-gpu visible devices was denied: %v", resp.Result)
		}
	})

	t.Run("drop", func(t *testing.T) {
		oldPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "GPU-real,NVIDIA,2000,10:;"})
		newPod := scheduledGPUPod("hami-scheduler", nil)
		if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); resp.Allowed {
			t.Fatal("dropping the allocation was allowed")
		}
	})
}

// HAMi rewrites these itself after admission, so its own components must keep
// working: the scheduler patches them as it binds, and a device plugin rewrites
// them as each container gets its devices.
func TestSchedulerComponentUpdateAllowed(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t, "system:serviceaccount:hami-system:hami-scheduler")
	key := device.InRequestDevices[nvidia.NvidiaGPUDevice]

	oldPod := scheduledGPUPod("hami-scheduler", nil)
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "GPU-real,NVIDIA,2000,10:;"})
	resp := updatePod(t, oldPod, newPod, "system:serviceaccount:hami-system:hami-scheduler")
	if !resp.Allowed {
		t.Fatalf("the scheduler's own patch was denied: %v", resp.Result)
	}
}

var vendorSchedulerAnnotations = []string{
	enflame.PodHasAssignedGCU,
	enflame.PodAssignedGCUTime,
	enflame.PodAssignedGCUIdx,
	enflame.PodAssignedGCUID,
	enflame.PodAssignedGCUMin,
	enflame.PodRequestGCUSize,
	enflame.AssignedContainers,
	cambricon.DsmluProfile,
	cambricon.DsmluResourceAssigned,
	cambricon.DsmluProfileAndInstance,
	metax.MetaxAllocatedSDevices,
	metax.MetaxPredicateTime,
	mthreads.MthreadsAssignedGPUIndex,
	mthreads.MthreadsPredicateTime,
	mthreads.MthreadsAssignedNode,
	awsneuron.AWSNeuronResourceType,
	awsneuron.AWSNeuronAssignedIndex,
	awsneuron.AWSNeuronPredicateTime,
	awsneuron.AWSNeuronAssignedNode,
	kunlun.KunlunDeviceSelection,
}

// The Enflame and Cambricon device plugins serve the card in these annotations
// and create the slices they name. On a pod HAMi places, a pod owner who sets
// or rewrites one before the plugin allocates gets a card or a slice the
// scheduler never gave them.
func TestVendorAnnotationsDeniedOnHAMiPods(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t)

	for _, key := range vendorSchedulerAnnotations {
		t.Run("create "+key, func(t *testing.T) {
			resp := admitPod(t, scheduledGPUPod("hami-scheduler", map[string]string{key: "forged"}))
			if resp.Allowed {
				t.Fatalf("pod presetting %s was admitted", key)
			}
			if !strings.Contains(resp.Result.Message, key) {
				t.Errorf("denial message %q does not name %s", resp.Result.Message, key)
			}
		})
		t.Run("update "+key, func(t *testing.T) {
			oldPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "0"})
			newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "1"})
			resp := updatePod(t, oldPod, newPod, "kubernetes-admin")
			if resp.Allowed {
				t.Fatalf("rewriting %s was allowed", key)
			}
			if !strings.Contains(resp.Result.Message, key) {
				t.Errorf("denial message %q does not name %s", resp.Result.Message, key)
			}
		})
		// An empty value is still a value the plugin reads.
		t.Run("add empty "+key, func(t *testing.T) {
			oldPod := scheduledGPUPod("hami-scheduler", nil)
			newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: ""})
			if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); resp.Allowed {
				t.Fatalf("adding an empty %s was allowed", key)
			}
		})
		t.Run("remove empty "+key, func(t *testing.T) {
			oldPod := scheduledGPUPod("hami-scheduler", map[string]string{key: ""})
			newPod := scheduledGPUPod("hami-scheduler", nil)
			if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); resp.Allowed {
				t.Fatalf("removing an empty %s was allowed", key)
			}
		})
		// The skip label would hide every later update from the webhook.
		t.Run("skip label "+key, func(t *testing.T) {
			oldPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "0"})
			newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "0"})
			newPod.Labels = map[string]string{remotegpu.WebhookSkipLabel: remotegpu.WebhookSkipValue}
			resp := updatePod(t, oldPod, newPod, "kubernetes-admin")
			if resp.Allowed {
				t.Fatalf("adding the skip label to a pod carrying %s was allowed", key)
			}
			if !strings.Contains(resp.Result.Message, key) {
				t.Errorf("denial message %q does not name %s", resp.Result.Message, key)
			}
		})
	}
}

// Enflame's own scheduler, and Koordinator for Cambricon, write the same keys
// on the pods they place, and the webhook sees those pods too. They are not
// HAMi's to guard.
func TestVendorAnnotationsLeftToOtherSchedulers(t *testing.T) {
	initHAMiScheduler(t)
	writer := "system:serviceaccount:kube-system:gcushare-scheduler-plugin"
	allowNodeWriters(t, writer)

	for _, key := range vendorSchedulerAnnotations {
		t.Run("create "+key, func(t *testing.T) {
			if resp := admitPod(t, scheduledGPUPod("gcushare-scheduler", map[string]string{key: "0"})); !resp.Allowed {
				t.Fatalf("pod for another scheduler carrying %s was denied: %v", key, resp.Result)
			}
		})
		t.Run("update "+key, func(t *testing.T) {
			oldPod := scheduledGPUPod("gcushare-scheduler", nil)
			newPod := scheduledGPUPod("gcushare-scheduler", map[string]string{key: "0"})
			if resp := updatePod(t, oldPod, newPod, writer); !resp.Allowed {
				t.Fatalf("another scheduler writing %s was denied: %v", key, resp.Result)
			}
		})
	}
}

// A default-scheduler pod goes to HAMi only when it requests a device. One that
// requests none may carry the same keys for its own use.
func TestVendorAnnotationsOnDefaultSchedulerPods(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t)
	force := config.ForceOverwriteDefaultScheduler
	config.ForceOverwriteDefaultScheduler = true
	t.Cleanup(func() { config.ForceOverwriteDefaultScheduler = force })
	plainPod := func(value string) *corev1.Pod {
		pod := scheduledGPUPod(corev1.DefaultSchedulerName, map[string]string{enflame.AssignedContainers: value})
		pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		return pod
	}

	if resp := admitPod(t, scheduledGPUPod(corev1.DefaultSchedulerName, map[string]string{enflame.AssignedContainers: "a"})); resp.Allowed {
		t.Error("a pod requesting a device was admitted with a preset vendor annotation")
	}
	if resp := admitPod(t, plainPod("a")); !resp.Allowed {
		t.Errorf("a pod requesting no device was denied: %v", resp.Result)
	}
	if resp := updatePod(t, plainPod("a"), plainPod("b"), "kubernetes-admin"); !resp.Allowed {
		t.Errorf("an update of a pod requesting no device was denied: %v", resp.Result)
	}
}

// Enflame's device plugin marks each container as it allocates it. It holds
// patch on nodes for the capacity it reports, so it still passes.
func TestEnflameDevicePluginUpdateAllowed(t *testing.T) {
	initHAMiScheduler(t)
	plugin := "system:serviceaccount:kube-system:gcushare-device-plugin"
	allowNodeWriters(t, plugin)

	oldPod := scheduledGPUPod("hami-scheduler", map[string]string{
		enflame.PodHasAssignedGCU:  "false",
		enflame.AssignedContainers: `{"main":{"allocated":false}}`,
	})
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{
		enflame.PodHasAssignedGCU:  "true",
		enflame.AssignedContainers: `{"main":{"allocated":true}}`,
	})
	if resp := updatePod(t, oldPod, newPod, plugin); !resp.Allowed {
		t.Fatalf("the device plugin's own patch was denied: %v", resp.Result)
	}
}

// Cambricon's device plugin marks the pod assigned once it creates the sMLU.
// Its ClusterRole grants patch on nodes, for the node lock it releases.
func TestCambriconDevicePluginUpdateAllowed(t *testing.T) {
	initHAMiScheduler(t)
	plugin := "system:serviceaccount:kube-system:cambricon-device-plugin"
	allowNodeWriters(t, plugin)

	oldPod := scheduledGPUPod("hami-scheduler", map[string]string{
		cambricon.DsmluProfile:          "0_20_8",
		cambricon.DsmluResourceAssigned: "false",
	})
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{
		cambricon.DsmluProfile:            "0_20_8",
		cambricon.DsmluResourceAssigned:   "true",
		cambricon.DsmluProfileAndInstance: "0_256_0_1",
	})
	if resp := updatePod(t, oldPod, newPod, plugin); !resp.Allowed {
		t.Fatalf("the device plugin's own patch was denied: %v", resp.Result)
	}
}

// AWS's ClusterRole lets the Neuron device plugin patch pods and nodes/status,
// but not nodes, so it must not need that to mark the pod allocated.
func TestNeuronDevicePluginUpdateAllowed(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t)

	oldPod := scheduledGPUPod("hami-scheduler", map[string]string{awsneuron.AWSNeuronAllocated: "false"})
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{awsneuron.AWSNeuronAllocated: "true"})
	resp := updatePod(t, oldPod, newPod, "system:serviceaccount:kube-system:neuron-device-plugin")
	if !resp.Allowed {
		t.Fatalf("the device plugin's own patch was denied: %v", resp.Result)
	}
	policy, err := os.ReadFile("../../charts/hami/templates/scheduler/annotation-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(policy), awsneuron.AWSNeuronAllocated) {
		t.Errorf("annotation-policy.yaml guards %s", awsneuron.AWSNeuronAllocated)
	}
}

// A vendor's device plugin can run in its own namespace, and is recognised by
// the node access it holds rather than by its account. It still only writes to
// a pod this scheduler placed, so the same account writing to a pod routed
// elsewhere is forging one.
func TestNodeWriterUpdateOnForeignPodDenied(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t, "system:serviceaccount:kube-system:ascend-device-plugin")
	key := device.InRequestDevices[nvidia.NvidiaGPUDevice]

	oldPod := scheduledGPUPod("different-scheduler", nil)
	newPod := scheduledGPUPod("different-scheduler", map[string]string{key: "forged"})
	resp := updatePod(t, oldPod, newPod, "system:serviceaccount:kube-system:ascend-device-plugin")
	if resp.Allowed {
		t.Fatal("a pod on another scheduler was given an allocation")
	}
}

// A review that cannot be run is not a reason to trust the caller: the guard
// would otherwise turn itself off exactly when the API server is not answering.
func TestUpdateDeniedWhenReviewUnavailable(t *testing.T) {
	initHAMiScheduler(t)
	previous := client.KubeClient
	client.KubeClient = nil
	t.Cleanup(func() { client.KubeClient = previous })
	key := device.InRequestDevices[nvidia.NvidiaGPUDevice]

	oldPod := scheduledGPUPod("hami-scheduler", nil)
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "GPU-real,NVIDIA,2000,10:;"})
	resp := updatePod(t, oldPod, newPod, "system:serviceaccount:hami-system:hami-scheduler")
	if resp.Allowed {
		t.Fatal("the update was allowed with no review to run")
	}
}

// A review the API server refuses to answer is treated the same way.
func TestUpdateDeniedWhenReviewFails(t *testing.T) {
	initHAMiScheduler(t)
	kubeClient := fake.NewClientset()
	kubeClient.PrependReactor("create", "subjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the api server is not answering")
	})
	previous := client.KubeClient
	client.KubeClient = kubeClient
	t.Cleanup(func() { client.KubeClient = previous })
	key := device.InRequestDevices[nvidia.NvidiaGPUDevice]

	oldPod := scheduledGPUPod("hami-scheduler", nil)
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{key: "GPU-real,NVIDIA,2000,10:;"})
	resp := updatePod(t, oldPod, newPod, "system:serviceaccount:hami-system:hami-scheduler")
	if resp.Allowed {
		t.Fatal("the update was allowed with the review failing")
	}
}

// Everything else about a pod stays the owner's to change.
func TestUnrelatedUpdateAllowed(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t)

	oldPod := scheduledGPUPod("hami-scheduler", map[string]string{"team.example.com/owner": "team-b"})
	newPod := scheduledGPUPod("hami-scheduler", map[string]string{
		"team.example.com/owner":             "team-c",
		util.GPUSchedulerPolicyAnnotationKey: "spread",
	})
	resp := updatePod(t, oldPod, newPod, "kubernetes-admin")
	if !resp.Allowed {
		t.Fatalf("an unrelated annotation change was denied: %v", resp.Result)
	}
	if len(resp.Patches) > 0 {
		t.Errorf("the update was patched: %v", resp.Patches)
	}
}

// mpsV3Fits checks new pods against the MPS v3 request of the pods on a GPU,
// and the device plugin allocates from it, so it cannot change once a pod is placed.
func TestMPSV3RequestUpdateDenied(t *testing.T) {
	initHAMiScheduler(t)
	request := map[string]string{
		nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3NamespaceCap,
		nvidia.MPSV3SMCountAnnotation:     "16",
		nvidia.MPSV3SMShareableAnnotation: "true",
		nvidia.MPSV3SMMaxChunksAnnotation: "4",
	}
	placed := func(annotations map[string]string) *corev1.Pod {
		pod := scheduledGPUPod("hami-scheduler", maps.Clone(annotations))
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[util.AssignedNodeAnnotations] = "node-1"
		return pod
	}
	withoutRequest := func(pod *corev1.Pod) *corev1.Pod {
		pod = pod.DeepCopy()
		for _, key := range nvidia.MPSV3RequestAnnotations {
			delete(pod.Annotations, key)
		}
		return pod
	}
	for key := range request {
		changed := maps.Clone(request)
		changed[key] = "other"
		removed := maps.Clone(request)
		delete(removed, key)
		for name, update := range map[string]struct{ before, after map[string]string }{
			"added":       {nil, map[string]string{key: request[key]}},
			"added empty": {nil, map[string]string{key: ""}},
			"changed":     {request, changed},
			"removed":     {request, removed},
		} {
			t.Run(key+"/"+name, func(t *testing.T) {
				resp := updatePod(t, placed(update.before), placed(update.after), "kubernetes-admin")
				if resp.Allowed {
					t.Fatal("the MPS v3 request changed after the pod was placed")
				}
				if !strings.Contains(resp.Result.Message, key) {
					t.Errorf("denial %q does not name %s", resp.Result.Message, key)
				}
			})
		}
	}

	t.Run("the SM count of a pending pod may be fixed", func(t *testing.T) {
		oldPod := scheduledGPUPod("hami-scheduler", map[string]string{nvidia.MPSV3SMCountAnnotation: "abc"})
		newPod := scheduledGPUPod("hami-scheduler", map[string]string{nvidia.MPSV3SMCountAnnotation: "16"})
		if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("fixing the SM count of a pending pod denied: %v", resp.Result)
		}
	})

	t.Run("other annotations may change", func(t *testing.T) {
		after := maps.Clone(request)
		after["team.example.com/owner"] = "team-c"
		if resp := updatePod(t, placed(request), placed(after), "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("an unrelated annotation change was denied: %v", resp.Result)
		}
	})

	t.Run("a pod without a GPU may change them", func(t *testing.T) {
		oldPod := placed(request)
		oldPod.Spec.Containers[0].Resources.Limits = nil
		if resp := updatePod(t, oldPod, withoutRequest(oldPod), "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("update of a pod without a GPU denied: %v", resp.Result)
		}
	})

	t.Run("a pod of another scheduler may change them", func(t *testing.T) {
		oldPod := placed(request)
		oldPod.Spec.SchedulerName = "different-scheduler"
		if resp := updatePod(t, oldPod, withoutRequest(oldPod), "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("update of a pod of another scheduler denied: %v", resp.Result)
		}
	})

	t.Run("a GPU in an init container", func(t *testing.T) {
		oldPod := placed(request)
		oldPod.Spec.InitContainers = []corev1.Container{*oldPod.Spec.Containers[0].DeepCopy()}
		oldPod.Spec.InitContainers[0].Name = "init"
		oldPod.Spec.Containers[0].Resources.Limits = nil
		if resp := updatePod(t, oldPod, withoutRequest(oldPod), "kubernetes-admin"); resp.Allowed {
			t.Fatal("the MPS v3 request of a pod with a GPU in an init container changed")
		}
	})

	t.Run("a pod with a zero GPU count may change them", func(t *testing.T) {
		oldPod := placed(request)
		oldPod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"hami.io/gpu": resource.MustParse("0")}
		if resp := updatePod(t, oldPod, withoutRequest(oldPod), "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("update of a pod with a zero GPU count denied: %v", resp.Result)
		}
	})

	t.Run("without the NVIDIA backend they may change", func(t *testing.T) {
		previous := device.DevicesMap
		device.DevicesMap = map[string]device.Devices{}
		t.Cleanup(func() { device.DevicesMap = previous })
		oldPod := placed(request)
		if resp := updatePod(t, oldPod, withoutRequest(oldPod), "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("update without the NVIDIA backend denied: %v", resp.Result)
		}
	})
}

func TestRemoteGPUInvalidServerSelectorDeniedAtAdmission(t *testing.T) {
	resourceName := initRemoteGPUWebhookDevice(t)
	for _, selector := range []string{"gpu-pool in (inference)", "   "} {
		t.Run(selector, func(t *testing.T) {
			pod := remoteGPUWebhookPod(resourceName, map[string]string{
				remotegpu.LupineServerSelectorAnno: selector,
			})

			resp := admitPod(t, pod)
			if resp.Allowed {
				t.Fatal("invalid RemoteGPU selector was admitted")
			}
			if resp.Result.Code != http.StatusForbidden {
				t.Fatalf("invalid selector returned status %d, want %d", resp.Result.Code, http.StatusForbidden)
			}
			if !strings.Contains(resp.Result.Message, remotegpu.LupineServerSelectorAnno) {
				t.Fatalf("denial %q does not identify the invalid selector", resp.Result.Message)
			}
		})
	}
}

// A device request that a backend rejects is a mistake in the pod spec, so it
// must be denied with 403 like the webhook's other checks. A 500 tells the
// client that the API server failed.
func TestInvalidDeviceRequestDeniedAtAdmission(t *testing.T) {
	previousDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previousDevices })
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: nvidia.InitNvidiaDevice(nvidia.NvidiaConfig{
			ResourceCountName:  "hami.io/gpu",
			ResourceMemoryName: "hami.io/gpumem",
			ResourceCoreName:   "hami.io/gpucores",
			DefaultGPUNum:      1,
		}),
	}

	invalid := corev1.Container{
		Name: "invalid",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"hami.io/gpu":      resource.MustParse("1"),
			"hami.io/gpucores": resource.MustParse("150"),
		}},
	}
	tests := map[string]corev1.PodSpec{
		"container": {Containers: []corev1.Container{invalid}},
		"init container": {
			InitContainers: []corev1.Container{invalid},
			Containers:     []corev1.Container{{Name: "main"}},
		},
	}
	for name, spec := range tests {
		t.Run(name, func(t *testing.T) {
			resp := admitPod(t, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-cores", Namespace: "default"},
				Spec:       spec,
			})
			if resp.Allowed {
				t.Fatal("pod requesting 150 GPU cores was admitted")
			}
			if resp.Result.Code != http.StatusForbidden {
				t.Errorf("invalid device request returned status %d, want %d", resp.Result.Code, http.StatusForbidden)
			}
			if !strings.Contains(resp.Result.Message, "hami.io/gpucores") {
				t.Errorf("denial %q does not name the invalid resource", resp.Result.Message)
			}
		})
	}
}

func TestRemoteGPUServerSelectorUpdateValidation(t *testing.T) {
	resourceName := initRemoteGPUWebhookDevice(t)

	t.Run("unrelated pod may change the annotation", func(t *testing.T) {
		oldPod := remoteGPUWebhookPod(resourceName, map[string]string{remotegpu.LupineServerSelectorAnno: "gpu-pool=inference"})
		oldPod.Spec.Containers[0].Resources.Limits = nil
		newPod := oldPod.DeepCopy()
		newPod.Annotations[remotegpu.LupineServerSelectorAnno] = "gpu-pool=training"
		resp := updatePod(t, oldPod, newPod, "system:serviceaccount:team-a:builder")
		if !resp.Allowed {
			t.Fatalf("unrelated pod update denied: %v", resp.Result)
		}
	})

	t.Run("selector is immutable", func(t *testing.T) {
		oldPod := remoteGPUWebhookPod(resourceName, map[string]string{
			remotegpu.LupineServerSelectorAnno: "gpu-pool=inference",
		})
		newPod := oldPod.DeepCopy()
		newPod.Annotations[remotegpu.LupineServerSelectorAnno] = "gpu-pool=training"

		resp := updatePod(t, oldPod, newPod, "system:serviceaccount:team-a:builder")
		if resp.Allowed {
			t.Fatal("RemoteGPU selector changed after pod creation")
		}
		if !strings.Contains(resp.Result.Message, "cannot be changed after a pod is created") {
			t.Fatalf("unexpected denial %q", resp.Result.Message)
		}
	})

	t.Run("invalid existing selector is denied when RemoteGPU is added", func(t *testing.T) {
		oldPod := remoteGPUWebhookPod(resourceName, map[string]string{
			remotegpu.LupineServerSelectorAnno: "gpu-pool in (inference)",
		})
		oldPod.Spec.Containers[0].Resources.Limits = nil
		newPod := oldPod.DeepCopy()
		newPod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			corev1.ResourceName(resourceName): resource.MustParse("1"),
		}

		resp := updatePod(t, oldPod, newPod, "system:serviceaccount:team-a:builder")
		if resp.Allowed {
			t.Fatal("invalid RemoteGPU selector update was admitted")
		}
		if !strings.Contains(resp.Result.Message, remotegpu.LupineServerSelectorAnno) {
			t.Fatalf("denial %q does not identify the invalid selector", resp.Result.Message)
		}
	})

}

func initRemoteGPUWebhookDevice(t *testing.T) string {
	t.Helper()
	oldDevices := device.DevicesMap
	oldCount := remotegpu.RemoteGPUResourceCount
	oldMemory := remotegpu.RemoteGPUResourceMemory
	oldLibImage := remotegpu.RemoteGPULibImage
	oldSessionImage := remotegpu.RemoteGPUSessionImage
	oldSessionImagePullSecrets := remotegpu.RemoteGPUSessionImagePullSecrets
	dev := remotegpu.InitRemoteGPUDevice(remotegpu.RemoteGPUConfig{
		ResourceCountName:  "hami.io/remote-gpu",
		ResourceMemoryName: "hami.io/remote-gpu-memory",
	})
	device.DevicesMap = map[string]device.Devices{remotegpu.RemoteGPUDevice: dev}
	t.Cleanup(func() {
		device.DevicesMap = oldDevices
		remotegpu.RemoteGPUResourceCount = oldCount
		remotegpu.RemoteGPUResourceMemory = oldMemory
		remotegpu.RemoteGPULibImage = oldLibImage
		remotegpu.RemoteGPUSessionImage = oldSessionImage
		remotegpu.RemoteGPUSessionImagePullSecrets = oldSessionImagePullSecrets
	})
	return remotegpu.RemoteGPUResourceCount
}

func remoteGPUWebhookPod(resourceName string, annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "remote-gpu", Namespace: "team-a", Annotations: annotations},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName(resourceName): resource.MustParse("1"),
			}},
		}}},
	}
}

func TestPrivilegedContainerName(t *testing.T) {
	privileged := true
	plain := corev1.Container{Name: "plain"}

	testCases := []struct {
		name     string
		pod      *corev1.Pod
		wantName string
		wantOK   bool
	}{
		{
			name: "privileged init container is found",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{Name: "init-a"},
					{Name: "init-priv", SecurityContext: &corev1.SecurityContext{Privileged: &privileged}},
				},
				Containers: []corev1.Container{plain},
			}},
			wantName: "init-priv",
			wantOK:   true,
		},
		{
			name: "privileged regular container is found",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "app-a"},
					{Name: "app-priv", SecurityContext: &corev1.SecurityContext{Privileged: &privileged}},
				},
			}},
			wantName: "app-priv",
			wantOK:   true,
		},
		{
			name: "first privileged container wins",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{Name: "init-priv", SecurityContext: &corev1.SecurityContext{Privileged: &privileged}},
				},
				Containers: []corev1.Container{
					{Name: "app-priv", SecurityContext: &corev1.SecurityContext{Privileged: &privileged}},
				},
			}},
			wantName: "init-priv",
			wantOK:   true,
		},
		{
			name: "no privileged containers",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "init-a"}},
				Containers:     []corev1.Container{plain},
			}},
			wantName: "",
			wantOK:   false,
		},
		{
			name: "explicitly unprivileged security context is ignored",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "app", SecurityContext: &corev1.SecurityContext{Privileged: new(bool)}},
				},
			}},
			wantName: "",
			wantOK:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotOK := privilegedContainerName(tc.pod)
			if gotOK != tc.wantOK {
				t.Fatalf("privilegedContainerName() ok = %v, want %v", gotOK, tc.wantOK)
			}
			if gotName != tc.wantName {
				t.Errorf("privilegedContainerName() name = %q, want %q", gotName, tc.wantName)
			}
		})
	}
}

// Unrelated annotations, including other hami.io keys the scheduler does not
// own, must still be admitted.
func TestUnrelatedAnnotationsStillAdmitted(t *testing.T) {
	config.SchedulerName = "hami-scheduler"
	if err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
			ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	resp := admitPod(t, gpuPodWithAnnotations(map[string]string{
		"team.example.com/owner":             "team-b",
		util.GPUSchedulerPolicyAnnotationKey: "spread",
	}))
	if !resp.Allowed {
		t.Fatalf("a pod with unrelated annotations was denied: %v", resp.Result)
	}
}

func TestMthreadsAdmissionReturnsZeroWholeCardRemoval(t *testing.T) {
	oldDevices := device.DevicesMap
	oldCount, oldMemory, oldCores := mthreads.MthreadsResourceCount, mthreads.MthreadsResourceMemory, mthreads.MthreadsResourceCores
	t.Cleanup(func() {
		device.DevicesMap = oldDevices
		mthreads.MthreadsResourceCount, mthreads.MthreadsResourceMemory, mthreads.MthreadsResourceCores = oldCount, oldMemory, oldCores
	})
	mthreads.MthreadsResourceCount, mthreads.MthreadsResourceMemory, mthreads.MthreadsResourceCores = "mthreads.com/vgpu", "mthreads.com/sgpu-memory", "mthreads.com/sgpu-core"
	device.DevicesMap = map[string]device.Devices{mthreads.MthreadsGPUDevice: &mthreads.MthreadsDevices{}}
	limits := corev1.ResourceList{
		"mthreads.com/gpu":         resource.MustParse("0"),
		"mthreads.com/vgpu":        resource.MustParse("1"),
		"mthreads.com/sgpu-memory": resource.MustParse("32"),
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "mthreads-zero", Namespace: "mthreads-webhook-test"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Limits: limits, Requests: limits.DeepCopy()}}}},
	}
	resp := admitPod(t, pod)
	if !resp.Allowed {
		t.Fatalf("valid slice request was denied: %v", resp.Result)
	}
	patched := admitted(t, pod, resp)
	resources := patched.Spec.Containers[0].Resources
	if _, ok := resources.Limits["mthreads.com/gpu"]; ok {
		t.Error("webhook patch retained zero whole-card limit")
	}
	if _, ok := resources.Requests["mthreads.com/gpu"]; ok {
		t.Error("webhook patch retained zero whole-card request")
	}
	if q := resources.Limits["mthreads.com/vgpu"]; q.Value() != 1 {
		t.Errorf("webhook patch changed slice count: %v", q.String())
	}
}

func TestMthreadsAdmissionReturnsZeroSliceRemoval(t *testing.T) {
	oldDevices := device.DevicesMap
	oldCount, oldMemory, oldCores := mthreads.MthreadsResourceCount, mthreads.MthreadsResourceMemory, mthreads.MthreadsResourceCores
	t.Cleanup(func() {
		device.DevicesMap = oldDevices
		mthreads.MthreadsResourceCount, mthreads.MthreadsResourceMemory, mthreads.MthreadsResourceCores = oldCount, oldMemory, oldCores
	})
	mthreads.MthreadsResourceCount, mthreads.MthreadsResourceMemory, mthreads.MthreadsResourceCores = "mthreads.com/vgpu", "mthreads.com/sgpu-memory", "mthreads.com/sgpu-core"
	device.DevicesMap = map[string]device.Devices{mthreads.MthreadsGPUDevice: &mthreads.MthreadsDevices{}}
	limits := corev1.ResourceList{
		"mthreads.com/gpu":         resource.MustParse("1"),
		"mthreads.com/vgpu":        resource.MustParse("0"),
		"mthreads.com/sgpu-memory": resource.MustParse("0"),
		"mthreads.com/sgpu-core":   resource.MustParse("0"),
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "mthreads-whole", Namespace: "mthreads-webhook-test"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Limits: limits, Requests: limits.DeepCopy()}}}},
	}
	resp := admitPod(t, pod)
	if !resp.Allowed {
		t.Fatalf("whole-card request was denied: %v", resp.Result)
	}
	resources := admitted(t, pod, resp).Spec.Containers[0].Resources
	for _, list := range []corev1.ResourceList{resources.Limits, resources.Requests} {
		for _, name := range []corev1.ResourceName{"mthreads.com/vgpu", "mthreads.com/sgpu-memory", "mthreads.com/sgpu-core"} {
			if _, ok := list[name]; ok {
				t.Errorf("webhook patch retained zero slice resource %s", name)
			}
		}
		if q := list["mthreads.com/gpu"]; q.Value() != 1 {
			t.Errorf("webhook patch changed whole-card count: %v", q.String())
		}
	}
}

// A device resource listed with a zero count allocates nothing, so it must not
// trip the checks that protect an allocation: a privileged container or a pod
// already bound to a node is admitted as it would be without the key.
func TestZeroDeviceCountSkipsAllocationChecks(t *testing.T) {
	oldName, oldForce := config.SchedulerName, config.ForceOverwriteDefaultScheduler
	t.Cleanup(func() { config.SchedulerName, config.ForceOverwriteDefaultScheduler = oldName, oldForce })
	config.SchedulerName = "hami-scheduler"
	config.ForceOverwriteDefaultScheduler = true
	if err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
			ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}
	privileged := true
	newPod := func(count string) *corev1.Pod {
		limits := corev1.ResourceList{"hami.io/gpu": resource.MustParse(count)}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "zero-gpu", Namespace: "zero-gpu-test"},
			Spec: corev1.PodSpec{
				SchedulerName: corev1.DefaultSchedulerName,
				Containers:    []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Limits: limits}}},
			},
		}
	}

	pod := newPod("0")
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: &privileged}
	if resp := admitPod(t, pod); !resp.Allowed {
		t.Errorf("privileged pod asking for zero GPUs was denied: %v", resp.Result)
	}

	pod = newPod("0")
	pod.Spec.NodeName = "node-a"
	if resp := admitPod(t, pod); !resp.Allowed {
		t.Errorf("pod with nodeName asking for zero GPUs was denied: %v", resp.Result)
	}

	pod = newPod("1")
	pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: &privileged}
	if resp := admitPod(t, pod); resp.Allowed {
		t.Error("privileged pod asking for a GPU was admitted")
	}

	pod = newPod("1")
	pod.Spec.NodeName = "node-a"
	if resp := admitPod(t, pod); resp.Allowed {
		t.Error("pod with nodeName asking for a GPU was admitted")
	}

	// A privileged container can reach its neighbour's GPU, so the pod is denied
	// whether that container is a regular or an init container.
	zeroPrivileged := corev1.Container{
		Name:            "sidecar",
		SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("0")},
		},
	}
	pod = newPod("1")
	pod.Spec.Containers = append(pod.Spec.Containers, zeroPrivileged)
	if resp := admitPod(t, pod); resp.Allowed {
		t.Error("pod with a GPU container and a privileged zero-GPU container was admitted")
	}
	pod = newPod("1")
	pod.Spec.InitContainers = []corev1.Container{zeroPrivileged}
	if resp := admitPod(t, pod); resp.Allowed {
		t.Error("pod with a GPU container and a privileged zero-GPU init container was admitted")
	}
}

// A zero device count asks for no device, so the webhook must admit the pod
// for every backend, not only the ones whose admission already allowed it.
func TestWebhookAdmitsZeroDeviceCounts(t *testing.T) {
	if err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName: "nvidia.com/gpu", ResourceMemoryName: "nvidia.com/gpumem",
			ResourceCoreName: "nvidia.com/gpucores",
		},
		MthreadsConfig: mthreads.MthreadsConfig{
			ResourceCountName: "mthreads.com/vgpu", ResourceMemoryName: "mthreads.com/sgpu-memory",
			ResourceCoreName: "mthreads.com/sgpu-core",
		},
		AWSNeuronConfig: awsneuron.AWSNeuronConfig{
			ResourceCountName: "aws.amazon.com/neuron", ResourceCoreName: "aws.amazon.com/neuroncore",
		},
		EnflameConfig: enflame.EnflameConfig{
			ResourceNameDRSGCU: "enflame.com/drs-gcu", ResourceNameMemory: "enflame.com/gcu-memory",
			ResourceNameCore: "enflame.com/gcu-core",
		},
	}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}
	for _, name := range []string{"nvidia.com/gpu", "mthreads.com/vgpu", "aws.amazon.com/neuron", "enflame.com/drs-gcu"} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "zero-count", Namespace: "zero-count-test"},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "main",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{corev1.ResourceName(name): resource.MustParse("0")},
					},
				}}},
			}
			if resp := admitPod(t, pod); !resp.Allowed {
				t.Fatalf("pod asking for zero %s was denied: %v", name, resp.Result)
			}
		})
	}
}

// The runtime class is set for the whole pod, so a container that asks for zero
// GPUs beside a GPU container needs NVIDIA_VISIBLE_DEVICES=none to see none.
func TestWebhookHidesGPUsFromZeroCountContainer(t *testing.T) {
	const gpu = corev1.ResourceName("nvidia.com/gpu")
	if err := initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: string(gpu), RuntimeClassName: "nvidia", OverwriteEnv: true, DefaultGPUNum: 1,
	}}); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}
	container := func(name, count string) corev1.Container {
		list := corev1.ResourceList{gpu: resource.MustParse(count)}
		return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Limits: list, Requests: list.DeepCopy()}}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "mixed", Namespace: "zero-count-test"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{container("gpu", "1"), container("zero", "0")}},
	}
	resp := admitPod(t, pod)
	if !resp.Allowed {
		t.Fatalf("mixed pod was denied: %v", resp.Result)
	}
	spec := admitted(t, pod, resp).Spec
	if spec.RuntimeClassName == nil || *spec.RuntimeClassName != "nvidia" {
		t.Errorf("runtime class = %v, want nvidia", spec.RuntimeClassName)
	}
	hidden := corev1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "none"}
	if slices.Contains(spec.Containers[0].Env, hidden) {
		t.Error("the GPU container has its GPU hidden")
	}
	if !slices.Contains(spec.Containers[1].Env, hidden) {
		t.Errorf("the zero-GPU container can see GPUs, env: %v", spec.Containers[1].Env)
	}
	if q, ok := spec.Containers[1].Resources.Limits[gpu]; !ok || !q.IsZero() {
		t.Errorf("zero GPU limit became %v", q.String())
	}
}

// The hami.io/webhook=ignore label decides whether admission sees a pod. A pod
// created with it can carry annotations the scheduler never wrote, so the
// label may not be dropped; a pod given it later can rewrite its allocation in
// updates admission no longer sees, so it may not be added either.
func TestChangingWebhookSkipLabelDenied(t *testing.T) {
	initHAMiScheduler(t)
	allowNodeWriters(t, "system:serviceaccount:hami-system:hami-scheduler")
	forged := map[string]string{remotegpu.ServerDevicesAnno: "GPU-1,GPU-2,GPU-3"}

	labeled := func(annotations map[string]string, label, remoteGPU, plain bool) *corev1.Pod {
		pod := scheduledGPUPod("hami-scheduler", annotations)
		if plain {
			pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		}
		pod.Labels = map[string]string{}
		if label {
			pod.Labels["hami.io/webhook"] = "ignore"
		}
		if remoteGPU {
			pod.Labels["hami.io/remote-gpu"] = "true"
		}
		return pod
	}

	const tenant = "system:serviceaccount:team-b:builder"
	for _, tc := range []struct {
		name               string
		annotations        map[string]string
		oldLabel, newLabel bool
		remoteGPU          bool
		plain              bool
		username           string
		allowed            bool
	}{
		{name: "dropped with scheduler-owned annotations", annotations: forged, oldLabel: true, username: tenant},
		{name: "added with scheduler-owned annotations", annotations: forged, newLabel: true, username: tenant},
		{name: "dropped by a HAMi component", annotations: forged, oldLabel: true, username: "system:serviceaccount:hami-system:hami-scheduler", allowed: true},
		{name: "added by a HAMi component", annotations: forged, newLabel: true, username: "system:serviceaccount:hami-system:hami-scheduler", allowed: true},
		{name: "dropped without device request or annotations", oldLabel: true, plain: true, username: tenant, allowed: true},
		{name: "added without device request or annotations", newLabel: true, plain: true, username: tenant, allowed: true},
		{name: "added to a pending GPU pod without annotations", newLabel: true, username: tenant},
		{name: "dropped from a pending GPU pod without annotations", oldLabel: true, username: tenant},
		{name: "added to a pending GPU pod by a HAMi component", newLabel: true, username: "system:serviceaccount:hami-system:hami-scheduler", allowed: true},
		{name: "added to a RemoteGPU pod without annotations", newLabel: true, remoteGPU: true, username: tenant},
		{name: "dropped from a RemoteGPU pod without annotations", oldLabel: true, remoteGPU: true, username: tenant},
		{name: "added to a RemoteGPU pod by a HAMi component", newLabel: true, remoteGPU: true, username: "system:serviceaccount:hami-system:hami-scheduler", allowed: true},
		{name: "kept", annotations: forged, oldLabel: true, newLabel: true, username: tenant, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldPod := labeled(tc.annotations, tc.oldLabel, tc.remoteGPU, tc.plain)
			newPod := labeled(tc.annotations, tc.newLabel, tc.remoteGPU, tc.plain)
			if resp := updatePod(t, oldPod, newPod, tc.username); resp.Allowed != tc.allowed {
				t.Fatalf("allowed = %v, want %v: %s", resp.Allowed, tc.allowed, resp.Result.Message)
			}
		})
	}
}

// Adding hami.io/webhook=ignore to a pending pod HAMi places would hide every
// later update from this webhook once the scheduler writes the allocation,
// bypassing both allocation guards and placed-request immutability.
func TestWebhookSkipLabelDeniedBeforePlacement(t *testing.T) {
	initPlacedRequestDevices(t)
	const hami = "system:serviceaccount:hami-system:hami-scheduler"
	const tenant = "system:serviceaccount:team-b:builder"
	allowNodeWriters(t, hami)

	initContainerPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "init-gpu", Namespace: "team-b"},
		Spec: corev1.PodSpec{
			SchedulerName: "hami-scheduler",
			InitContainers: []corev1.Container{{
				Name: "prep",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1")},
				},
			}},
			Containers: []corev1.Container{{Name: "main"}},
		},
	}
	zeroCountPod := podRequesting("hami.io/gpu", "hami-scheduler", nil)
	zeroCountPod.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = resource.MustParse("0")

	for _, tc := range []struct {
		name        string
		pod         *corev1.Pod
		drop        bool
		username    string
		allowed     bool
		wantMessage string
	}{
		{
			name:        "pending NVIDIA pod",
			pod:         podRequesting("hami.io/gpu", "hami-scheduler", nil),
			username:    tenant,
			wantMessage: "a request for hami.io/gpu",
		},
		{
			name:        "pending NVIDIA pod drop skip label",
			pod:         podRequesting("hami.io/gpu", "hami-scheduler", nil),
			drop:        true,
			username:    tenant,
			wantMessage: "a request for hami.io/gpu",
		},
		{
			name:        "pending Ascend pod with mode annotation",
			pod:         podRequesting("huawei.com/Ascend910B", "hami-scheduler", map[string]string{ascend.VNPUModeAnnotation: ascend.VNPUModeHamiCore}),
			username:    tenant,
			wantMessage: "a request for huawei.com/Ascend910B",
		},
		{
			name:        "pending MetaX sGPU pod with app-class annotation",
			pod:         podRequesting("metax-tech.com/sgpu", "hami-scheduler", map[string]string{metax.MetaxSGPUAppClass: metax.Online}),
			username:    tenant,
			wantMessage: "a request for metax-tech.com/sgpu",
		},
		{
			name:        "pending pod with GPU in init container",
			pod:         initContainerPod,
			username:    tenant,
			wantMessage: "a request for hami.io/gpu",
		},
		{
			name:     "GPU pod for another scheduler",
			pod:      podRequesting("hami.io/gpu", "different-scheduler", nil),
			username: tenant,
			allowed:  true,
		},
		{
			name:     "zero-count GPU pod",
			pod:      zeroCountPod,
			username: tenant,
			allowed:  true,
		},
		{
			name:     "pending Ascend pod by HAMi component",
			pod:      podRequesting("huawei.com/Ascend910B", "hami-scheduler", map[string]string{ascend.VNPUModeAnnotation: ascend.VNPUModeHamiCore}),
			username: hami,
			allowed:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldPod := tc.pod.DeepCopy()
			newPod := tc.pod.DeepCopy()
			if tc.drop {
				oldPod.Labels = map[string]string{remotegpu.WebhookSkipLabel: remotegpu.WebhookSkipValue}
			} else {
				newPod.Labels = map[string]string{remotegpu.WebhookSkipLabel: remotegpu.WebhookSkipValue}
			}
			resp := updatePod(t, oldPod, newPod, tc.username)
			if resp.Allowed != tc.allowed {
				t.Fatalf("allowed = %v, want %v: %s", resp.Allowed, tc.allowed, resp.Result.Message)
			}
			if tc.wantMessage != "" && !strings.Contains(resp.Result.Message, tc.wantMessage) {
				t.Errorf("denial message %q does not contain %q", resp.Result.Message, tc.wantMessage)
			}
		})
	}
}

// A RemoteGPU pod is known by its request, not only its hami.io/remote-gpu
// label. Otherwise a tenant drops that label in one update and changes the
// skip label in the next. Dropping the label is denied on its own too:
// reconcile finds the pod's Lupine server through it and would delete the
// server of a running pod.
func TestRemoteGPULabelsOfARemoteGPUPod(t *testing.T) {
	initHAMiScheduler(t)
	resourceName := initRemoteGPUWebhookDevice(t)
	const hami = "system:serviceaccount:hami-system:hami-scheduler"
	const tenant = "system:serviceaccount:team-b:builder"
	allowNodeWriters(t, hami)

	pod := func(requests bool, labels ...string) *corev1.Pod {
		p := remoteGPUWebhookPod(resourceName, nil)
		if !requests {
			p.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		}
		p.Labels = map[string]string{}
		for _, l := range labels {
			switch l {
			case "remote":
				p.Labels[remotegpu.RemoteGPUPodLabel] = "true"
			case "skip":
				p.Labels[remotegpu.WebhookSkipLabel] = remotegpu.WebhookSkipValue
			}
		}
		return p
	}

	for _, tc := range []struct {
		name     string
		old, new *corev1.Pod
		username string
		allowed  bool
	}{
		{name: "skip label added after the remote-gpu label was dropped", old: pod(true), new: pod(true, "skip"), username: tenant},
		{name: "skip label dropped after the remote-gpu label was dropped", old: pod(true, "skip"), new: pod(true), username: tenant},
		{name: "remote-gpu label dropped", old: pod(true, "remote"), new: pod(true), username: tenant},
		{name: "remote-gpu label set to another value", old: pod(true, "remote"), new: func() *corev1.Pod {
			p := pod(true)
			p.Labels[remotegpu.RemoteGPUPodLabel] = "false"
			return p
		}(), username: tenant},
		{name: "remote-gpu label dropped by a HAMi component", old: pod(true, "remote"), new: pod(true), username: hami, allowed: true},
		{name: "remote-gpu label kept", old: pod(true, "remote"), new: func() *corev1.Pod {
			p := pod(true, "remote")
			p.Labels["team"] = "b"
			return p
		}(), username: tenant, allowed: true},
		{name: "remote-gpu label dropped from a pod without a RemoteGPU request", old: pod(false, "remote"), new: pod(false), username: tenant, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if resp := updatePod(t, tc.old, tc.new, tc.username); resp.Allowed != tc.allowed {
				t.Fatalf("allowed = %v, want %v: %s", resp.Allowed, tc.allowed, resp.Result.Message)
			}
		})
	}
}

// The Ascend device plugin builds the vNPU from the template, memory and cores
// in huawei.com/<chip>. On a pod HAMi places, a pod owner who sets or rewrites
// it before the plugin allocates gets a bigger slice than the scheduler gave.
func TestAscendRuntimeInfoAnnotationDeniedOnHAMiPods(t *testing.T) {
	config.SchedulerName = "hami-scheduler"
	fs := flag.NewFlagSet("ascend-webhook-test", flag.ContinueOnError)
	ascend.ParseConfig(fs)
	if err := fs.Parse([]string{"--enable-ascend=true"}); err != nil {
		t.Fatalf("failed to enable the ascend backend: %v", err)
	}
	t.Cleanup(func() {
		restore := flag.NewFlagSet("ascend-webhook-restore", flag.ContinueOnError)
		ascend.ParseConfig(restore)
		_ = restore.Parse([]string{"--enable-ascend=false"})
	})
	if err := initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:  "hami.io/gpu",
			ResourceMemoryName: "hami.io/gpumem",
			ResourceCoreName:   "hami.io/gpucores",
			DefaultGPUNum:      1,
		},
		VNPUs: ascend.VNPUs{Configs: []ascend.VNPUConfig{{
			CommonWord:         "Ascend910B",
			ResourceName:       "huawei.com/Ascend910B",
			ResourceMemoryName: "huawei.com/Ascend910B-memory",
			MemoryAllocatable:  65536,
			MemoryCapacity:     65536,
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := device.GetDevices()["Ascend910B"]; !ok {
		t.Fatal("the ascend backend was not registered, the test would pass vacuously")
	}
	allowNodeWriters(t, "system:serviceaccount:kube-system:ascend-device-plugin")

	const key = "huawei.com/Ascend910B"
	small := `[{"UUID":"npu-0","temp":"vir02","memory":16384,"core":0}]`
	large := `[{"UUID":"npu-0","temp":"vir16","memory":65536,"core":0}]`

	resp := admitPod(t, scheduledGPUPod("hami-scheduler", map[string]string{key: large}))
	if resp.Allowed {
		t.Errorf("pod presetting %s was admitted", key)
	}
	resp = updatePod(t, scheduledGPUPod("hami-scheduler", map[string]string{key: small}),
		scheduledGPUPod("hami-scheduler", map[string]string{key: large}), "kubernetes-admin")
	if resp.Allowed {
		t.Errorf("rewriting %s was allowed", key)
	} else if !strings.Contains(resp.Result.Message, key) {
		t.Errorf("denial message %q does not name %s", resp.Result.Message, key)
	}
	// The device plugin may still write it, and so may anyone on pods that
	// another scheduler places.
	resp = updatePod(t, scheduledGPUPod("hami-scheduler", map[string]string{key: small}),
		scheduledGPUPod("hami-scheduler", map[string]string{key: large}), "system:serviceaccount:kube-system:ascend-device-plugin")
	if !resp.Allowed {
		t.Errorf("the device plugin's own patch was denied: %v", resp.Result)
	}
	resp = updatePod(t, scheduledGPUPod("volcano", map[string]string{key: small}),
		scheduledGPUPod("volcano", map[string]string{key: large}), "kubernetes-admin")
	if !resp.Allowed {
		t.Errorf("a pod of another scheduler was denied: %v", resp.Result)
	}

	policy, err := os.ReadFile("../../charts/hami/templates/scheduler/annotation-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(policy), "'huawei.com/{{ .commonWord }}'") {
		t.Error("annotation-policy.yaml does not guard huawei.com/<commonWord>")
	}
}

// The chart's ValidatingAdmissionPolicy guards the same annotations on pods that
// skip the webhook, so a key added here has to be added there, in the list that
// matches its scope.
func TestAnnotationPolicyCoversGuardedKeys(t *testing.T) {
	raw, err := os.ReadFile("../../charts/hami/templates/scheduler/annotation-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	find := func(pattern string) string {
		match := regexp.MustCompile(pattern).FindSubmatch(raw)
		if match == nil {
			t.Fatalf("the policy does not match %s", pattern)
		}
		return string(match[1])
	}
	perDevice := regexp.MustCompile(find(`k\.matches\('([^']+)'\)`))
	ownKeys := find(`(?s)name: ownKeys\n.*?\[(.*?)\]`)
	vendorKeys := find(`(?s)name: vendorKeys\n.*?\? \[\] :\s*\[(.*?)\]`)
	if err := initTestDevices(t, defaultTestDeviceConfig()); err != nil {
		t.Fatal(err)
	}
	for _, key := range schedulerOwnedAnnotationKeys() {
		if !perDevice.MatchString(key) && !strings.Contains(ownKeys, "'"+key+"'") {
			t.Errorf("annotation-policy.yaml does not guard %s on every pod", key)
		}
	}
	if !strings.Contains(string(raw), "k.startsWith('"+remotegpu.VisibleDevicesAnnoPrefix+"')") {
		t.Errorf("annotation-policy.yaml does not guard prefix %s on every pod", remotegpu.VisibleDevicesAnnoPrefix)
	}
	for _, key := range vendorSchedulerAnnotationKeys() {
		// Only the device plugin writes this one, so no scheduler loses it.
		everyPod := key == cambricon.DsmluProfileAndInstance
		if strings.Contains(ownKeys, "'"+key+"'") != everyPod || strings.Contains(vendorKeys, "'"+key+"'") == everyPod {
			t.Errorf("annotation-policy.yaml guards %s in the wrong scope", key)
		}
	}
}
