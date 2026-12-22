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

package nodelock

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// A different process can replace the stale lock after LockNode reads it and
// before recovery reads the node again; the per-process mutex cannot serialize it.
func TestRecoveryPreservesLockReplacedAfterInspection(t *testing.T) {
	for _, tt := range []struct {
		name          string
		age           time.Duration
		replaceOnRead int
	}{
		{"regression: expired before release", -10 * time.Minute, 2},
		{"existing behavior: expired during release", -10 * time.Minute, 3},
		{"regression: dangling before release", 0, 2},
		{"existing behavior: dangling during release", 0, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			previous := client.KubeClient
			t.Cleanup(func() { client.KubeClient = previous })
			nodeLocks = newNodeLockManager()
			const name = "node-recovery"
			stale := time.Now().Add(tt.age).Format(time.RFC3339Nano) + NodeLockSep + "ns" + NodeLockSep + "gone"
			other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "ns"}}
			replacement := GenerateNodeLockKeyByPod(other)
			cs := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{NodeLockKey: stale}}})
			client.KubeClient = cs
			reads := 0
			cs.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads == tt.replaceOnRead {
					obj, err := cs.Tracker().Get(corev1.SchemeGroupVersion.WithResource("nodes"), "", name)
					if err != nil {
						t.Fatal(err)
					}
					node, ok := obj.(*corev1.Node)
					if !ok {
						t.Fatalf("expected a Node, got %T", obj)
					}
					n := node.DeepCopy()
					n.Annotations[NodeLockKey] = replacement
					if err := cs.Tracker().Update(corev1.SchemeGroupVersion.WithResource("nodes"), n, ""); err != nil {
						t.Fatal(err)
					}
				}
				return false, nil, nil
			})
			candidate := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "candidate", Namespace: "ns"}}
			err := LockNode(name, "", candidate)
			if !IsNodeLockContention(err) {
				t.Errorf("LockNode() = %v, want contention", err)
			}
			node, err := cs.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := node.Annotations[NodeLockKey]; got != replacement {
				t.Errorf("lock = %q, want replacement %q", got, replacement)
			}
		})
	}
}
