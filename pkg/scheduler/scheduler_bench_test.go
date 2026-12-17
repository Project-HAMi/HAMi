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
	"fmt"
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
)

// BenchmarkGenSuccessMsg measures the cost of formatting all eligible node scores.
func BenchmarkGenSuccessMsg(b *testing.B) {
	for _, nodeCount := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("nodes=%d", nodeCount), func(b *testing.B) {
			nodes := make([]*policy.NodeScore, nodeCount)
			for i := range nodes {
				nodes[i] = &policy.NodeScore{
					NodeID: fmt.Sprintf("gpu-node-%04d", i),
					Score:  25.5 * float32(i+1) / float32(nodeCount),
				}
			}
			target := nodes[nodeCount-1].NodeID

			b.ReportAllocs()
			for b.Loop() {
				genSuccessMsg(nodeCount, target, nodes)
			}
		})
	}
}
