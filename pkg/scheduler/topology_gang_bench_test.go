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
	"fmt"
	"maps"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"
)

// BenchmarkTopologyGangFirstFilter500Nodes measures the first Filter of a hard
// topology gang on an idle 500-node fabric. #3908 recorded 2 to 5 seconds for
// that path; this keeps the measurement in make bench so later changes can be
// compared with benchstat. Wall time is informational. Allocation counts are
// reported for inspection and are not gated until the benchmark is on master.
func BenchmarkTopologyGangFirstFilter500Nodes(b *testing.B) {
	quietKlog(b)
	nodes := scaleTopologyNodes(500)
	for _, size := range []int{2, 8, 16} {
		b.Run(fmt.Sprintf("members=%d", size), func(b *testing.B) {
			cluster := newGangCluster(b, nodes, 8)
			gang := cluster.gang(fmt.Sprintf("bench-%d", size), size, 2, 100)
			pod := gang[0]
			original := pod.DeepCopy()
			group := topologyGroupKey(pod)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res, err := cluster.s.Filter(extenderv1.ExtenderArgs{Pod: original, NodeNames: &cluster.nodeNames})
				if err != nil {
					b.Fatal(err)
				}
				if res.Error != "" || res.NodeNames == nil || len(*res.NodeNames) == 0 {
					b.Fatalf("first Filter of a %d-member gang must fit, err=%q", size, res.Error)
				}
				b.StopTimer()
				resetGangFirstFilter(b, cluster, original, group)
				b.StartTimer()
			}
		})
	}
}

func resetGangFirstFilter(b *testing.B, cluster *gangCluster, pod *corev1.Pod, group string) {
	b.Helper()
	if pi, ok := cluster.s.podManager.TakeAndDeletePod(pod); ok {
		cluster.s.quotaManager.RmUsage(pod, pi.Devices)
	}
	delete(cluster.s.topologyGangLeaseAdmitted, pod.UID)
	cluster.s.topologyDomainLease.Release(group)

	live, err := cluster.api.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		b.Fatal(err)
	}
	live = live.DeepCopy()
	live.Annotations = maps.Clone(pod.Annotations)
	if _, err = cluster.api.CoreV1().Pods(pod.Namespace).Update(context.Background(), live, metav1.UpdateOptions{}); err != nil {
		b.Fatal(err)
	}
	if err = cluster.pods.Update(live); err != nil {
		b.Fatal(err)
	}
}
