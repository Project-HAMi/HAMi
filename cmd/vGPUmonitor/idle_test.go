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
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/monitor/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

var idleTestNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// idleFixture runs the tracker against a fake API server. The lister reads
// Pods from an informer cache that refresh copies from the fake client, as
// the real informer would after a patch.
type idleFixture struct {
	t       *testing.T
	client  *fake.Clientset
	lister  *nvidia.ContainerLister
	factory informers.SharedInformerFactory
	tracker *idleTracker
}

func newIdleFixture(t *testing.T, pods ...*corev1.Pod) *idleFixture {
	t.Helper()
	objects := make([]runtime.Object, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	client := fake.NewSimpleClientset(objects...)
	// The fake client does not fill GenerateName like the API server does.
	generated := 0
	client.PrependReactor("create", "events", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create, ok := action.(k8stesting.CreateAction)
		if !ok {
			return false, nil, nil
		}
		event, ok := create.GetObject().(*corev1.Event)
		if ok && event.Name == "" {
			generated++
			event.Name = fmt.Sprintf("%s%d", event.GenerateName, generated)
		}
		return false, nil, nil
	})
	f := &idleFixture{
		t:       t,
		client:  client,
		lister:  &nvidia.ContainerLister{},
		factory: informers.NewSharedInformerFactory(client, 0),
		tracker: newIdleTracker(client, 30*time.Minute, "node-1"),
	}
	f.tracker.now = func() time.Time { return idleTestNow }
	f.lister.SetPodListerForTest(f.factory.Core().V1().Pods().Lister())
	f.refresh()
	return f
}

// refresh copies the Pods from the fake API server into the lister cache.
func (f *idleFixture) refresh() {
	f.t.Helper()
	pods, err := f.client.CoreV1().Pods(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		f.t.Fatalf("list pods: %v", err)
	}
	indexer := f.factory.Core().V1().Pods().Informer().GetIndexer()
	for i := range pods.Items {
		if err := indexer.Update(&pods.Items[i]); err != nil {
			f.t.Fatalf("update indexer: %v", err)
		}
	}
}

// containers sets the last kernel launch of each container, keyed by
// "<pod uid>/<container>", relative to idleTestNow. A zero age means the
// container reports no launch time.
func (f *idleFixture) containers(ages map[string]time.Duration) {
	m := map[string]*nvidia.ContainerUsage{}
	for key, age := range ages {
		var uid, name string
		for i := range key {
			if key[i] == '/' {
				uid, name = key[:i], key[i+1:]
				break
			}
		}
		last := int64(0)
		if age != 0 {
			last = idleTestNow.Add(-age).Unix()
		}
		m[uid+"_"+name] = &nvidia.ContainerUsage{PodUID: uid, ContainerName: name, Info: &stubInfo{lastKernel: last}}
	}
	f.lister.SetContainersForTest(m)
}

func (f *idleFixture) sync() {
	f.tracker.sync(context.Background(), f.lister)
	f.refresh()
}

func (f *idleFixture) annotation(name string) (string, bool) {
	f.t.Helper()
	pod, err := f.client.CoreV1().Pods("default").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		f.t.Fatalf("get pod %s: %v", name, err)
	}
	value, ok := pod.Annotations[util.GPUIdleSinceAnnotation]
	return value, ok
}

func (f *idleFixture) reasons() []string {
	f.t.Helper()
	events, err := f.client.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		f.t.Fatalf("list events: %v", err)
	}
	var reasons []string
	for _, e := range events.Items {
		reasons = append(reasons, e.Reason+"/"+e.InvolvedObject.Name)
	}
	return reasons
}

func idlePod(name, uid string, annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", UID: k8stypes.UID(uid), Annotations: annotations,
		},
		Spec:   corev1.PodSpec{NodeName: "node-1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestIdleSignalMarksIdlePodOnce(t *testing.T) {
	f := newIdleFixture(t, idlePod("train", "uid-1", nil))
	f.containers(map[string]time.Duration{"uid-1/main": 45 * time.Minute})

	f.sync()
	want := idleTestNow.Add(-45 * time.Minute).Format(time.RFC3339)
	if got, ok := f.annotation("train"); !ok || got != want {
		t.Fatalf("annotation = %q, %v; want %q", got, ok, want)
	}
	if got := f.reasons(); !equalStrings(got, []string{"GPUIdle/train"}) {
		t.Fatalf("events = %v; want one GPUIdle", got)
	}

	// Still idle: no second patch or Event.
	f.sync()
	if got := f.reasons(); len(got) != 1 {
		t.Fatalf("events after a second sync = %v; want no repeat", got)
	}
}

func TestIdleSignalClearsWhenKernelLaunches(t *testing.T) {
	f := newIdleFixture(t, idlePod("train", "uid-1", map[string]string{
		util.GPUIdleSinceAnnotation: "2026-12-08T10:00:00Z",
	}))
	f.containers(map[string]time.Duration{"uid-1/main": time.Minute})

	f.sync()
	if got, ok := f.annotation("train"); ok {
		t.Fatalf("annotation still set to %q after a kernel launch", got)
	}
	if got := f.reasons(); !equalStrings(got, []string{"GPUActive/train"}) {
		t.Fatalf("events = %v; want one GPUActive", got)
	}
}

func TestIdleSignalSurvivesMonitorRestart(t *testing.T) {
	// A Pod marked by a previous monitor and still idle gets no new Event.
	f := newIdleFixture(t, idlePod("train", "uid-1", map[string]string{
		util.GPUIdleSinceAnnotation: "2026-12-08T11:15:00Z",
	}))
	f.containers(map[string]time.Duration{"uid-1/main": 45 * time.Minute})

	f.sync()
	if got := f.reasons(); len(got) != 0 {
		t.Fatalf("events = %v; want none", got)
	}
}

func TestIdleSignalNeedsAllContainersIdle(t *testing.T) {
	f := newIdleFixture(t, idlePod("train", "uid-1", nil))
	f.containers(map[string]time.Duration{
		"uid-1/idle":   2 * time.Hour,
		"uid-1/active": 5 * time.Minute,
	})

	f.sync()
	if got, ok := f.annotation("train"); ok {
		t.Fatalf("annotation = %q; a container is still active", got)
	}
}

func TestIdleSignalSkipsUnknownAndFinishedPods(t *testing.T) {
	finished := idlePod("done", "uid-2", nil)
	finished.Status.Phase = corev1.PodSucceeded
	f := newIdleFixture(t, idlePod("whole", "uid-1", nil), finished, idlePod("untracked", "uid-3", nil))
	f.containers(map[string]time.Duration{
		// A whole-GPU container reports no launch time, so its Pod is unknown.
		"uid-1/hami":  2 * time.Hour,
		"uid-1/whole": 0,
		"uid-2/main":  2 * time.Hour,
	})

	f.sync()
	for _, name := range []string{"whole", "done", "untracked"} {
		if got, ok := f.annotation(name); ok {
			t.Errorf("pod %s annotated with %q", name, got)
		}
	}
	if got := f.reasons(); len(got) != 0 {
		t.Fatalf("events = %v; want none", got)
	}
}

func TestIdleSignalNoEventWhenPatchFails(t *testing.T) {
	f := newIdleFixture(t, idlePod("train", "uid-1", nil))
	f.containers(map[string]time.Duration{"uid-1/main": 45 * time.Minute})
	f.client.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("api unavailable")
	})

	f.sync()
	if got := f.reasons(); len(got) != 0 {
		t.Fatalf("events = %v; want none after a failed patch", got)
	}
}

func TestIdleSignalPatchCarriesPodUID(t *testing.T) {
	f := newIdleFixture(t, idlePod("train", "uid-1", nil))
	f.containers(map[string]time.Duration{"uid-1/main": 45 * time.Minute})
	var patch string
	f.client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if p, ok := action.(k8stesting.PatchAction); ok {
			patch = string(p.GetPatch())
		}
		return false, nil, nil
	})

	f.sync()
	want := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q},"uid":"uid-1"}}`,
		util.GPUIdleSinceAnnotation, idleTestNow.Add(-45*time.Minute).Format(time.RFC3339))
	if patch != want {
		t.Fatalf("patch = %s; want %s", patch, want)
	}
}

func TestIdleThresholdFlagDefaultsOff(t *testing.T) {
	flag := rootCmd.Flags().Lookup("idle-threshold")
	if flag == nil {
		t.Fatal("--idle-threshold is not registered")
	}
	if flag.DefValue != "0s" {
		t.Fatalf("--idle-threshold default = %s; want 0s (off)", flag.DefValue)
	}
}

func TestStartRejectsNegativeIdleThreshold(t *testing.T) {
	t.Setenv("HOOK_PATH", t.TempDir())
	old := idleThreshold
	idleThreshold = -time.Minute
	t.Cleanup(func() { idleThreshold = old })

	err := start()
	if err == nil || err.Error() != "--idle-threshold must not be negative, got -1m0s" {
		t.Fatalf("start() error = %v; want a negative threshold error", err)
	}
}
