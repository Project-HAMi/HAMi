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
	"flag"
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// initPlacedRequestDevices registers an Ascend and a MetaX sGPU backend next
// to NVIDIA, the backends whose Fit reads annotations of placed pods.
func initPlacedRequestDevices(t *testing.T) {
	t.Helper()
	config.SchedulerName = "hami-scheduler"
	fs := flag.NewFlagSet("placed-request-test", flag.ContinueOnError)
	ascend.ParseConfig(fs)
	if err := fs.Parse([]string{"--enable-ascend=true"}); err != nil {
		t.Fatalf("failed to enable the ascend backend: %v", err)
	}
	t.Cleanup(func() {
		restore := flag.NewFlagSet("placed-request-restore", flag.ContinueOnError)
		ascend.ParseConfig(restore)
		_ = restore.Parse([]string{"--enable-ascend=false"})
	})
	cfg := defaultTestDeviceConfig()
	cfg.VNPUs = ascend.VNPUs{Configs: []ascend.VNPUConfig{{
		CommonWord:         "Ascend910B",
		ResourceName:       "huawei.com/Ascend910B",
		ResourceMemoryName: "huawei.com/Ascend910B-memory",
		ResourceCoreName:   "huawei.com/Ascend910B-core",
		MemoryCapacity:     65536,
		MemoryAllocatable:  65536,
	}}}
	cfg.MetaxConfig = metax.MetaxConfig{
		ResourceCountName:   "metax-tech.com/gpu",
		ResourceVCountName:  "metax-tech.com/sgpu",
		ResourceVMemoryName: "metax-tech.com/vmemory",
		ResourceVCoreName:   "metax-tech.com/vcore",
	}
	if err := initTestDevices(t, cfg); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}
	for _, name := range []string{"Ascend910B", metax.MetaxSGPUDevice} {
		if _, ok := device.GetDevices()[name].(device.PlacedRequestReader); !ok {
			t.Fatalf("%s is not registered as a PlacedRequestReader, the test would pass vacuously", name)
		}
	}
}

func podRequesting(resourceName, schedulerName string, annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "team-b", Annotations: annotations},
		Spec: corev1.PodSpec{
			SchedulerName: schedulerName,
			Containers: []corev1.Container{{
				Name: "main",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceName(resourceName): resource.MustParse("1")},
				},
			}},
		},
	}
}

// The scheduler decides which pods may share an Ascend DIE or a MetaX sGPU
// from these annotations of the pods already on it, read live from the pod.
// Before this check a user could change them on a running pod, for example
// move a hami-core pod's huawei.com/vnpu-mode away from hami-core, and the
// next ENPU pod was placed on the same DIE.
func TestPlacedRequestAnnotationUpdateDenied(t *testing.T) {
	initPlacedRequestDevices(t)
	allowNodeWriters(t, "system:serviceaccount:hami-system:hami-scheduler")

	placed := map[string]string{util.AssignedNodeAnnotations: "node-1"}
	for _, tc := range []struct {
		name, resource, key string
		before              map[string]string
		after               string
		remove              bool
	}{
		{name: "ascend mode changed", resource: "huawei.com/Ascend910B", key: ascend.VNPUModeAnnotation,
			before: map[string]string{ascend.VNPUModeAnnotation: ascend.VNPUModeHamiCore}, after: "other"},
		{name: "ascend mode removed", resource: "huawei.com/Ascend910B", key: ascend.VNPUModeAnnotation,
			before: map[string]string{ascend.VNPUModeAnnotation: ascend.VNPUModeHamiCore}, remove: true},
		{name: "ascend mode added", resource: "huawei.com/Ascend910B", key: ascend.VNPUModeAnnotation,
			after: ascend.VNPUModeENPU},
		{name: "enpu policy changed", resource: "huawei.com/Ascend910B", key: "huawei.com/enpu-policy",
			before: map[string]string{ascend.VNPUModeAnnotation: ascend.VNPUModeENPU, "huawei.com/enpu-policy": "elastic"}, after: "fixed-share"},
		{name: "upstream enpu policy added", resource: "huawei.com/Ascend910B", key: "huawei.com/scheduler.softShareDev.policy",
			before: map[string]string{ascend.VNPUModeAnnotation: ascend.VNPUModeENPU}, after: "3"},
		{name: "metax app class removed", resource: "metax-tech.com/sgpu", key: metax.MetaxSGPUAppClass,
			before: map[string]string{metax.MetaxSGPUAppClass: metax.Online}, remove: true},
		{name: "metax qos policy changed", resource: "metax-tech.com/sgpu", key: metax.MetaxSGPUQosPolicy,
			before: map[string]string{metax.MetaxSGPUQosPolicy: metax.FixedShare}, after: metax.BestEffort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldAnnotations := maps.Clone(placed)
			maps.Copy(oldAnnotations, tc.before)
			newAnnotations := maps.Clone(oldAnnotations)
			if tc.remove {
				delete(newAnnotations, tc.key)
			} else {
				newAnnotations[tc.key] = tc.after
			}
			oldPod := podRequesting(tc.resource, "hami-scheduler", oldAnnotations)
			newPod := podRequesting(tc.resource, "hami-scheduler", newAnnotations)
			for _, user := range []string{"kubernetes-admin", "system:serviceaccount:hami-system:hami-scheduler"} {
				resp := updatePod(t, oldPod, newPod, user)
				if resp.Allowed {
					t.Fatalf("%s changed %s on a placed pod", user, tc.key)
				}
				if !strings.Contains(resp.Result.Message, tc.key) {
					t.Errorf("denial message %q does not name %s", resp.Result.Message, tc.key)
				}
			}
		})
	}
}

// Only a placed pod of this scheduler that asks for the backend is held to
// its request. A pending pod can still fix a typo, and a pod of another
// scheduler or another vendor carries these annotations for someone else.
func TestPlacedRequestAnnotationUpdateAllowed(t *testing.T) {
	initPlacedRequestDevices(t)
	allowNodeWriters(t)

	mode := ascend.VNPUModeAnnotation
	for _, tc := range []struct {
		name, resource, scheduler string
		annotations               map[string]string
		key, value                string
	}{
		{name: "not placed yet", resource: "huawei.com/Ascend910B", scheduler: "hami-scheduler",
			annotations: map[string]string{mode: ascend.VNPUModeHamiCore}, key: mode, value: ascend.VNPUModeENPU},
		{name: "other scheduler", resource: "huawei.com/Ascend910B", scheduler: "different-scheduler",
			annotations: map[string]string{util.AssignedNodeAnnotations: "node-1", mode: ascend.VNPUModeHamiCore}, key: mode, value: ascend.VNPUModeENPU},
		{name: "pod without an Ascend request", resource: "hami.io/gpu", scheduler: "hami-scheduler",
			annotations: map[string]string{util.AssignedNodeAnnotations: "node-1", mode: ascend.VNPUModeHamiCore}, key: mode, value: ascend.VNPUModeENPU},
		{name: "unrelated annotation", resource: "huawei.com/Ascend910B", scheduler: "hami-scheduler",
			annotations: map[string]string{util.AssignedNodeAnnotations: "node-1", mode: ascend.VNPUModeHamiCore}, key: "team", value: "b"},
		{name: "unchanged request", resource: "metax-tech.com/sgpu", scheduler: "hami-scheduler",
			annotations: map[string]string{util.AssignedNodeAnnotations: "node-1", metax.MetaxSGPUAppClass: metax.Online}, key: metax.MetaxSGPUAppClass, value: metax.Online},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newAnnotations := maps.Clone(tc.annotations)
			newAnnotations[tc.key] = tc.value
			resp := updatePod(t, podRequesting(tc.resource, tc.scheduler, tc.annotations),
				podRequesting(tc.resource, tc.scheduler, newAnnotations), "kubernetes-admin")
			if !resp.Allowed {
				t.Fatalf("update was denied: %s", resp.Result.Message)
			}
		})
	}
}

// enpuPolicyOverride falls back to the policy label when the pod carries no
// policy annotation, so the label is held to the request like the annotations.
func TestPlacedRequestLabelUpdateDenied(t *testing.T) {
	initPlacedRequestDevices(t)
	allowNodeWriters(t)

	label := "huawei.com/scheduler.softShareDev.policy"
	oldPod := podRequesting("huawei.com/Ascend910B", "hami-scheduler", map[string]string{
		util.AssignedNodeAnnotations: "node-1",
		ascend.VNPUModeAnnotation:    ascend.VNPUModeENPU,
	})
	oldPod.Labels = map[string]string{label: "elastic"}
	for name, labels := range map[string]map[string]string{
		"changed": {label: "fixed-share"},
		"removed": {},
	} {
		t.Run(name, func(t *testing.T) {
			newPod := oldPod.DeepCopy()
			newPod.Labels = labels
			resp := updatePod(t, oldPod, newPod, "kubernetes-admin")
			if resp.Allowed {
				t.Fatalf("the policy label was %s on a placed pod", name)
			}
			if !strings.Contains(resp.Result.Message, "label "+label) {
				t.Errorf("denial message %q does not name label %s", resp.Result.Message, label)
			}
		})
	}

	t.Run("a pending pod may change it", func(t *testing.T) {
		pending := oldPod.DeepCopy()
		delete(pending.Annotations, util.AssignedNodeAnnotations)
		newPod := pending.DeepCopy()
		newPod.Labels = map[string]string{label: "fixed-share"}
		if resp := updatePod(t, pending, newPod, "kubernetes-admin"); !resp.Allowed {
			t.Fatalf("update was denied: %s", resp.Result.Message)
		}
	})
}

// A count of zero names a resource without using it, so a pod placed for its
// NVIDIA GPU is not held to the Ascend or MetaX request it left at zero.
func TestPlacedRequestZeroCountAllowed(t *testing.T) {
	initPlacedRequestDevices(t)
	allowNodeWriters(t)

	oldPod := podRequesting("hami.io/gpu", "hami-scheduler", map[string]string{
		util.AssignedNodeAnnotations: "node-1",
		ascend.VNPUModeAnnotation:    ascend.VNPUModeHamiCore,
		metax.MetaxSGPUAppClass:      metax.Online,
	})
	limits := oldPod.Spec.Containers[0].Resources.Limits
	limits["huawei.com/Ascend910B"] = resource.MustParse("0")
	limits["metax-tech.com/sgpu"] = resource.MustParse("0")
	newPod := oldPod.DeepCopy()
	newPod.Annotations[ascend.VNPUModeAnnotation] = ascend.VNPUModeENPU
	delete(newPod.Annotations, metax.MetaxSGPUAppClass)
	if resp := updatePod(t, oldPod, newPod, "kubernetes-admin"); !resp.Allowed {
		t.Fatalf("update was denied: %s", resp.Result.Message)
	}
}
