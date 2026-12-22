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

package cambricon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

var nodesResource = schema.GroupVersionResource{Version: "v1", Resource: "nodes"}

// newLockTestClient installs a fake client holding one node and returns the
// client and the stale copy of that node a caller such as Bind would pass in.
// The fake client does not check the resourceVersion that a patch carries, so
// a reactor rejects a patch whose resourceVersion is out of date, as the API
// server does.
func newLockTestClient(t *testing.T, annotations map[string]string) (*fake.Clientset, *corev1.Node) {
	t.Helper()
	InitMLUDevice(CambriconConfig{
		ResourceCountName:  "cambricon.com/mlu",
		ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
		ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
	})
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mlu-node", ResourceVersion: "1", Annotations: annotations}}
	cs := fake.NewClientset(node.DeepCopy())
	cs.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patch, ok := action.(k8stesting.PatchAction)
		if !ok {
			return false, nil, nil
		}
		var body struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		}
		if patch.GetPatchType() != k8stypes.MergePatchType || json.Unmarshal(patch.GetPatch(), &body) != nil || body.Metadata.ResourceVersion == "" {
			return false, nil, nil
		}
		stored, err := trackedNode(cs, patch.GetName())
		if err != nil {
			return true, nil, err
		}
		if stored.ResourceVersion != body.Metadata.ResourceVersion {
			return true, nil, apierrors.NewConflict(nodesResource.GroupResource(), patch.GetName(), errors.New("resource version changed"))
		}
		return false, nil, nil
	})
	prev := client.KubeClient
	client.KubeClient = cs
	t.Cleanup(func() { client.KubeClient = prev })
	return cs, node
}

func trackedNode(cs *fake.Clientset, name string) (*corev1.Node, error) {
	obj, err := cs.Tracker().Get(nodesResource, "", name)
	if err != nil {
		return nil, err
	}
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil, fmt.Errorf("tracked object %s is a %T", name, obj)
	}
	return node.DeepCopy(), nil
}

func mluPodNamed(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: k8stypes.UID("uid-" + name)},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "mlu",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"cambricon.com/mlu": resource.MustParse("1"),
			}},
		}}},
	}
}

func liveLock(t *testing.T, cs *fake.Clientset) (string, bool) {
	t.Helper()
	node, err := cs.CoreV1().Nodes().Get(context.Background(), "mlu-node", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get node: %v", err)
	}
	v, ok := node.Annotations[DsmluLockTime]
	return v, ok
}

// Bind passes the node from the informer cache, which may not show a lock that
// another pod has just taken.
func TestLockNodeChecksLiveNode(t *testing.T) {
	held := time.Now().Format(time.RFC3339)
	cs, cached := newLockTestClient(t, map[string]string{DsmluLockTime: held})
	cached.Annotations = nil

	dev := &CambriconDevices{}
	if err := dev.LockNode(cached, mluPodNamed("b")); err == nil {
		t.Fatal("LockNode() succeeded on a node whose live copy is locked")
	}
	if got, _ := liveLock(t, cs); got != held {
		t.Errorf("lock = %q, want the existing lock %q", got, held)
	}
}

// Another scheduler can take the lock between our read of the node and our
// patch. The patch must not overwrite that lock.
func TestLockNodeDoesNotOverwriteConcurrentLock(t *testing.T) {
	cs, cached := newLockTestClient(t, nil)
	other := time.Now().Add(-time.Second).Format(time.RFC3339)
	raced := false
	cs.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		if raced {
			return false, nil, nil
		}
		raced = true
		seen, err := trackedNode(cs, "mlu-node")
		if err != nil {
			return true, nil, err
		}
		locked := seen.DeepCopy()
		locked.Annotations = map[string]string{DsmluLockTime: other}
		locked.ResourceVersion = "2"
		if err := cs.Tracker().Update(nodesResource, locked, ""); err != nil {
			return true, nil, err
		}
		return true, seen, nil
	})

	dev := &CambriconDevices{}
	if err := dev.LockNode(cached, mluPodNamed("b")); err == nil {
		t.Fatal("LockNode() succeeded although another scheduler took the lock")
	}
	if got, _ := liveLock(t, cs); got != other {
		t.Errorf("lock = %q, want the concurrent lock %q", got, other)
	}
}

// When a pod fails to get the lock, Bind rolls back by releasing the node
// locks of every backend. That must not remove the lock another pod holds.
func TestReleaseNodeLockKeepsAnotherPodsLock(t *testing.T) {
	cs, cached := newLockTestClient(t, nil)
	dev := &CambriconDevices{}
	if err := dev.LockNode(cached, mluPodNamed("a")); err != nil {
		t.Fatalf("LockNode(a) error = %v", err)
	}
	held, _ := liveLock(t, cs)

	b := mluPodNamed("b")
	if err := dev.LockNode(cached, b); err == nil {
		t.Fatal("LockNode(b) succeeded while a holds the lock")
	}
	if err := dev.ReleaseNodeLock(cached, b); err != nil {
		t.Fatalf("ReleaseNodeLock(b) error = %v", err)
	}
	if got, ok := liveLock(t, cs); !ok || got != held {
		t.Errorf("lock = %q (present %v), want a's lock %q", got, ok, held)
	}
}

func TestReleaseNodeLockReleasesOwnLock(t *testing.T) {
	cs, cached := newLockTestClient(t, nil)
	dev := &CambriconDevices{}
	a := mluPodNamed("a")
	if err := dev.LockNode(cached, a); err != nil {
		t.Fatalf("LockNode(a) error = %v", err)
	}
	if err := dev.ReleaseNodeLock(cached, a); err != nil {
		t.Fatalf("ReleaseNodeLock(a) error = %v", err)
	}
	if got, ok := liveLock(t, cs); ok {
		t.Errorf("lock %q still present after its holder released it", got)
	}
}

// A patch can be applied while its response is lost. The retry then reads the
// lock back and reports the node as locked, so the pod never binds. Bind's
// failure path must still be able to remove the lock this pod wrote, instead
// of leaving the node locked until the lock expires.
func TestReleaseNodeLockAfterLostPatchResponse(t *testing.T) {
	cs, cached := newLockTestClient(t, nil)
	responseLost := false
	cs.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patch, ok := action.(k8stesting.PatchAction)
		if !ok || responseLost {
			return false, nil, nil
		}
		responseLost = true
		var body struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(patch.GetPatch(), &body); err != nil {
			return true, nil, err
		}
		stored, err := trackedNode(cs, patch.GetName())
		if err != nil {
			return true, nil, err
		}
		stored.Annotations = body.Metadata.Annotations
		stored.ResourceVersion = "2"
		if err := cs.Tracker().Update(nodesResource, stored, ""); err != nil {
			return true, nil, err
		}
		// The lock was written, but the caller only sees the failure.
		return true, nil, fmt.Errorf("connection reset by peer")
	})

	dev := &CambriconDevices{}
	a := mluPodNamed("a")
	if err := dev.LockNode(cached, a); err == nil {
		t.Fatal("LockNode() succeeded although its patch returned an error")
	}
	written, ok := liveLock(t, cs)
	if !ok {
		t.Fatal("the lost patch stored no lock, nothing to release")
	}

	if err := dev.ReleaseNodeLock(cached, a); err != nil {
		t.Fatalf("ReleaseNodeLock(a) error = %v", err)
	}
	if got, ok := liveLock(t, cs); ok {
		t.Errorf("lock %q still present after the pod that wrote %q released it", got, written)
	}
}

func TestLockNodeDoesNotReleaseConcurrentSameSecondLock(t *testing.T) {
	cs, cached := newLockTestClient(t, nil)
	other := time.Now().Format(time.RFC3339)
	raced := false
	cs.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		if raced {
			return false, nil, nil
		}
		raced = true
		seen, err := trackedNode(cs, "mlu-node")
		if err != nil {
			return true, nil, err
		}
		locked := seen.DeepCopy()
		locked.Annotations = map[string]string{DsmluLockTime: other}
		locked.ResourceVersion = "2"
		if err := cs.Tracker().Update(nodesResource, locked, ""); err != nil {
			return true, nil, err
		}
		return true, seen, nil
	})

	dev := &CambriconDevices{}
	b := mluPodNamed("b")
	if err := dev.LockNode(cached, b); err == nil {
		t.Fatal("LockNode() succeeded although another scheduler took the lock")
	}
	if err := dev.ReleaseNodeLock(cached, b); err != nil {
		t.Fatalf("ReleaseNodeLock() unexpected error: %v", err)
	}
	if got, _ := liveLock(t, cs); got != other {
		t.Errorf("lock = %q, want the concurrent lock %q", got, other)
	}
}
