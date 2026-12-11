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

package main

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
)

func TestObserveIgnoresTerminalPodActivity(t *testing.T) {
	for _, tc := range []struct {
		name        string
		phase       corev1.PodPhase
		wantBlocked bool
	}{
		{"succeeded", corev1.PodSucceeded, false},
		{"failed", corev1.PodFailed, false},
		{"running", corev1.PodRunning, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			for _, p := range []*corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "high", Namespace: "default", UID: types.UID("high")}, Status: corev1.PodStatus{Phase: tc.phase}},
				{ObjectMeta: metav1.ObjectMeta{Name: "low", Namespace: "default", UID: types.UID("low")}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
			} {
				if err := indexer.Add(p); err != nil {
					t.Fatal(err)
				}
			}
			high := &stubInfo{priority: 0, uuids: []string{"GPU-0"}, recentKernel: 2}
			low := &stubInfo{priority: 1, uuids: []string{"GPU-0"}}
			lister := &nvidia.ContainerLister{}
			lister.SetPodListerForTest(corelisters.NewPodLister(indexer))
			lister.SetContainersForTest(map[string]*nvidia.ContainerUsage{
				"high": {PodUID: "high", Info: high},
				"low":  {PodUID: "low", Info: low},
			})
			Observe(lister)
			if got := low.recentKernel < 0; got != tc.wantBlocked {
				t.Errorf("low-priority workload blocked = %v, want %v (high-priority pod phase %s)", got, tc.wantBlocked, tc.phase)
			}
		})
	}
}

func TestObserveTerminalPodDeletedWithRetainedMapping(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodSucceeded, corev1.PodFailed} {
		t.Run(string(phase), func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			highPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "high", Namespace: "default", UID: types.UID("high")}, Status: corev1.PodStatus{Phase: phase}}
			if err := indexer.Add(highPod); err != nil {
				t.Fatal(err)
			}
			high := &stubInfo{priority: 0, uuids: []string{"GPU-0"}, recentKernel: 2, utilSwitch: 1}
			low := &stubInfo{priority: 1, uuids: []string{"GPU-0"}}
			lister := &nvidia.ContainerLister{}
			lister.SetPodListerForTest(corelisters.NewPodLister(indexer))
			lister.SetContainersForTest(map[string]*nvidia.ContainerUsage{
				"high": {PodUID: "high", Info: high},
				"low":  {PodUID: "low", Info: low},
			})
			Observe(lister)
			if high.recentKernel != 0 || high.utilSwitch != 0 {
				t.Errorf("terminal feedback = (%d, %d), want (0, 0)", high.recentKernel, high.utilSwitch)
			}
			if err := indexer.Delete(highPod); err != nil {
				t.Fatal(err)
			}
			Observe(lister)
			if low.recentKernel < 0 {
				t.Error("stale high-priority mapping blocked the low-priority workload")
			}
		})
	}
}

func TestObserveClearsTerminalBlockingFeedback(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := indexer.Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", UID: types.UID("pod")}, Status: corev1.PodStatus{Phase: corev1.PodFailed}}); err != nil {
		t.Fatal(err)
	}
	info := &stubInfo{priority: 1, recentKernel: -1, utilSwitch: 1}
	lister := &nvidia.ContainerLister{}
	lister.SetPodListerForTest(corelisters.NewPodLister(indexer))
	lister.SetContainersForTest(map[string]*nvidia.ContainerUsage{"pod": {PodUID: "pod", Info: info}})
	Observe(lister)
	if info.recentKernel != 0 || info.utilSwitch != 0 {
		t.Errorf("terminal feedback = (%d, %d), want (0, 0)", info.recentKernel, info.utilSwitch)
	}
}

func TestObserveKeepsPriorityWhenPodInformationIsMissing(t *testing.T) {
	high := &stubInfo{priority: 0, uuids: []string{"GPU-0"}, recentKernel: 2}
	low := &stubInfo{priority: 1, uuids: []string{"GPU-0"}}
	lister := &nvidia.ContainerLister{}
	lister.SetPodListerForTest(emptyPodLister{})
	lister.SetContainersForTest(map[string]*nvidia.ContainerUsage{
		"high": {PodUID: "unknown-high", Info: high},
		"low":  {PodUID: "unknown-low", Info: low},
	})
	Observe(lister)
	if low.recentKernel >= 0 {
		t.Error("missing Pod information must not disable priority enforcement")
	}
}
