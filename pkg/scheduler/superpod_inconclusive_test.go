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
	"errors"
	"fmt"
	"maps"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestVerifiedSuperpodAnchorsKeepsWitnessesBeforeExhaustion(t *testing.T) {
	validated := make(map[string]struct{})
	var checked []string
	fits := map[string]topologyGangDomainFit{
		"a": {capacity: 1, admits: []bool{true, true}},
		"b": {capacity: 1, admits: []bool{true, true}},
	}
	budget := &topologyGangSearchBudget{joint: func(map[string][]int) bool { return true }}
	found, err := verifiedSuperpodAnchors([]string{"c", "b", "a"}, validated, func(anchor string) (bool, error) {
		checked = append(checked, anchor)
		if anchor == "b" {
			budget.attempts = maxTopologyGangSearchStates
			budget.joint = func(map[string][]int) bool { return false }
		}
		_, ok := topologyGangDomainCanAssignWithin([]string{"a", "b"}, fits, anchor, 2, budget, func(string, []int) bool { return true })
		if ok {
			return true, nil
		}
		return false, superpodPlacementBudgetError("sp", budget)
	})
	if !found || !errors.Is(err, errSuperpodPlacementInconclusive) {
		t.Fatalf("found=%t, err=%v; expected a witness and an inconclusive search", found, err)
	}
	if !reflect.DeepEqual(checked, []string{"a", "b"}) || !reflect.DeepEqual(validated, map[string]struct{}{"a": {}}) {
		t.Fatalf("checked=%v, validated=%v", checked, validated)
	}
}

func TestVerifiedSuperpodAnchorsDistinguishesNoFit(t *testing.T) {
	validated := make(map[string]struct{})
	found, err := verifiedSuperpodAnchors([]string{"a", "b"}, validated, func(string) (bool, error) {
		return false, nil
	})
	if found || err != nil || len(validated) != 0 {
		t.Fatalf("found=%t, err=%v, validated=%v", found, err, validated)
	}
}

func TestMixedSuperpodSkipsCandidateOverSearchSizeLimit(t *testing.T) {
	resetSuperpodTestDevices(t)
	for _, tc := range []struct {
		name       string
		capacities map[string]int64
		cards      int
		wantError  bool
	}{
		{"next accepted candidate", map[string]int64{"a": 1, "b": 2}, 2, false},
		{"estimate-rejected fallback", map[string]int64{"a": 0, "b": 0}, 2, false},
		{"no witness remains inconclusive", map[string]int64{"a": 1, "b": 2}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSuperpodTestScheduler()
			s.registerSuperpodNode("a", map[string]string{util.SuperPodIDLabel: "a"}, 3, 1)
			s.registerSuperpodNode("b", map[string]string{util.SuperPodIDLabel: "b"}, tc.cards, 1)
			prior := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prior", Namespace: "old", UID: "prior", Labels: map[string]string{util.TaskIDLabel: "old"}, Annotations: map[string]string{util.SuperpodAdmittedTotalAnnotation: "1026"}}, Spec: corev1.PodSpec{NodeName: "a"}}
			s.podManager.AddPod(prior, "a", device.PodDevices{"NVIDIA": {{{UUID: "a-gpu0", Type: "NVIDIA", Usedmem: 10}}}})
			s.podLister = newTestPodLister(t, prior)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: "new", UID: "incoming", Labels: map[string]string{util.TaskIDLabel: "new"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
				{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
			}}}
			requests, err := device.Resourcereqs(pod)
			if err != nil {
				t.Fatal(err)
			}
			names := []string{"a", "b"}
			nodes, _, _, err := s.getNodesUsage(&names, pod)
			if err != nil {
				t.Fatal(err)
			}
			ctx := &superpodContext{TaskID: "new", demandPods: 1, Superpods: map[string]struct{}{}, superpodCapacities: tc.capacities}
			validated, err := s.mixedSuperpodNodes(ctx, pod, requests, *nodes)
			if tc.wantError {
				if !errors.Is(err, errSuperpodPlacementInconclusive) || len(validated) != 0 {
					t.Fatalf("expected an inconclusive error, got nodes=%v, err=%v", validated, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("inconclusive candidate prevented checking the next SuperPod: %v", err)
			}
			if _, ok := validated["b"]; !ok {
				t.Fatalf("expected the feasible node b, got %v", validated)
			}
			if _, ok := validated["a"]; ok {
				t.Fatal("an unverified node was accepted")
			}
		})
	}
}

func TestMixedSuperpodTriesNextAfterSearchExhaustion(t *testing.T) {
	resetSuperpodTestDevices(t)
	s := newSuperpodTestScheduler()
	var names []string
	for i := range 16 {
		name := fmt.Sprintf("a-%02d", i)
		s.registerSuperpodNode(name, map[string]string{util.SuperPodIDLabel: "a"}, 2, 1)
		names = append(names, name)
	}
	s.registerSuperpodNode("b", map[string]string{util.SuperPodIDLabel: "b"}, 2, 34)
	names = append(names, "b")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "incoming", Namespace: "new", UID: "incoming", Labels: map[string]string{util.TaskIDLabel: "new"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "small", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("100")}}},
		{Name: "large", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"hami.io/gpu": resource.MustParse("1"), "hami.io/gpumem": resource.MustParse("200")}}},
	}}}
	requests, err := device.Resourcereqs(pod)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _, _, err := s.getNodesUsage(&names, pod)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &superpodContext{TaskID: "new", demandPods: 17, Superpods: map[string]struct{}{}, superpodCapacities: map[string]int64{"a": 17, "b": 18}}
	onlyA := maps.Clone(*nodes)
	delete(onlyA, "b")
	if _, err := s.mixedSuperpodNodes(ctx, pod, requests, onlyA); !errors.Is(err, errSuperpodPlacementInconclusive) {
		t.Fatalf("expected search exhaustion in a, got %v", err)
	}
	validated, err := s.mixedSuperpodNodes(ctx, pod, requests, *nodes)
	if err != nil {
		t.Fatalf("search exhaustion prevented checking b: %v", err)
	}
	if _, ok := validated["b"]; !ok {
		t.Fatalf("expected a verified placement on b, got %v", validated)
	}
	if len(validated) != 1 {
		t.Fatalf("unverified nodes were accepted: %v", validated)
	}
}
