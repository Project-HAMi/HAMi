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
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// The scheduler cannot label a pod with a node name longer than a label value
// allows, so the pod names its node in the annotation only.
func TestCollectPodAndContainerMigInfoOnANodeNameTooLongForALabel(t *testing.T) {
	const allocation = `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-1","profile":"1g.10gb","placement":{"start":0,"size":1},"migUUID":"MIG-1","gpuInstanceID":1,"computeInstanceID":0}]`
	node := "gpu-worker-" + strings.Repeat("a", 60) + ".example.internal"
	for _, tc := range []struct {
		name     string
		assigned string
		wantSent bool
	}{
		{"placed on this node", node, true},
		{"placed on another node", "gpu-worker-2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(util.NodeNameEnvName, node)
			informerFactory := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "p", Namespace: "ns",
					Annotations: map[string]string{
						util.AssignedNodeAnnotations: tc.assigned,
						nv.MigAllocationsAnnotation:  allocation,
					},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c"}}},
			}
			if err := informerFactory.Core().V1().Pods().Informer().GetIndexer().Add(pod); err != nil {
				t.Fatal(err)
			}
			cc := ClusterManagerCollector{ClusterManager: &ClusterManager{PodLister: informerFactory.Core().V1().Pods().Lister()}}
			ch := make(chan prometheus.Metric, 10)

			if err := cc.collectPodAndContainerMigInfo(ch); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			close(ch)
			if sent := len(ch) > 0; sent != tc.wantSent {
				t.Fatalf("sent %d metrics, want any: %v", len(ch), tc.wantSent)
			}
		})
	}
}
