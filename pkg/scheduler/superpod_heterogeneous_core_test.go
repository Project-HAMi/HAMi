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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestSuperpodHeterogeneousCoreFallback(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("small", map[string]string{util.SuperPodIDLabel: "sp-small"}, 3, 10)
	s.registerSuperpodNode("big", map[string]string{util.SuperPodIDLabel: "sp-big"}, 3, 10)
	existing := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "repro", UID: "existing"}}
	s.podManager.AddPod(existing, "small", device.PodDevices{"NVIDIA": {{{UUID: "small-gpu0", Type: "NVIDIA", Usedcores: 66}, {UUID: "small-gpu1", Type: "NVIDIA", Usedcores: 66}, {UUID: "small-gpu2", Type: "NVIDIA", Usedcores: 66}}}})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "repro", UID: "worker", Labels: map[string]string{util.TaskIDLabel: "job"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpucores": resource.MustParse("60"), "hami.io/gpumem": resource.MustParse("1")}}},
		{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("2"), "hami.io/gpucores": resource.MustParse("20"), "hami.io/gpumem": resource.MustParse("1")}}},
	}}}
	names := []string{"small", "big"}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	req, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	smallFit := s.scoreNode("small", (*nodes)["small"].DeepCopy(), req, pod, "binpack", nil, util.DeviceScoringWeights{})
	bigFit := s.scoreNode("big", (*nodes)["big"].DeepCopy(), req, pod, "binpack", nil, util.DeviceScoringWeights{})
	ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	failed := map[string]string{}
	if err = s.applySuperpodFilter(ctx, pod, nodes, failed); err != nil {
		t.Fatal(err)
	}
	t.Logf("demands=%+v capacities=%v failed=%v remaining-small=%v remaining-big=%v", podDeviceDemands(pod, req), ctx.superpodCapacities, failed, (*nodes)["small"] != nil, (*nodes)["big"] != nil)
	t.Logf("small fit score=%v reason=%s err=%v; big fit score=%v reason=%s err=%v", smallFit.score, smallFit.reason, smallFit.err, bigFit.score, bigFit.reason, bigFit.err)
	if (*nodes)["small"] != nil || (*nodes)["big"] == nil || smallFit.score != nil || bigFit.score == nil {
		t.Fatal("expected the feasible SuperPod to survive validation")
	}
}

func TestSuperpodMixedFallbackWhenOnlyExcludedNodeFits(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	s.registerSuperpodNode("small", map[string]string{util.SuperPodIDLabel: "a"}, 3, 10)
	s.registerSuperpodNode("excluded", map[string]string{util.SuperPodIDLabel: "a"}, 3, 10)
	s.registerSuperpodNode("big", map[string]string{util.SuperPodIDLabel: "b"}, 6, 10)
	existing := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "repro", UID: "existing"}}
	s.podManager.AddPod(existing, "small", device.PodDevices{"NVIDIA": {{{UUID: "small-gpu0", Type: "NVIDIA", Usedcores: 66}, {UUID: "small-gpu1", Type: "NVIDIA", Usedcores: 66}, {UUID: "small-gpu2", Type: "NVIDIA", Usedcores: 66}}}})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "repro", UID: "worker", Labels: map[string]string{util.TaskIDLabel: "job"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpucores": resource.MustParse("60"), "hami.io/gpumem": resource.MustParse("1")}}},
		{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("2"), "hami.io/gpucores": resource.MustParse("20"), "hami.io/gpumem": resource.MustParse("1")}}},
	}}}
	names := []string{"small", "big"}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "job", Superpods: map[string]struct{}{}, PreferredRacks: map[string]struct{}{}, RackFittingPods: map[string]map[string]int64{}}
	if err = s.applySuperpodFilter(ctx, pod, nodes, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if (*nodes)["small"] != nil || (*nodes)["big"] == nil {
		t.Fatalf("expected fallback to the offered node that fits, got %v", *nodes)
	}
}
