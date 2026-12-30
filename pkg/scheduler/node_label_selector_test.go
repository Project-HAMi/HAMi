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

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/labels"
)

// A node that stops matching --node-label-selector must leave the scheduler
// cache. The chart's NVIDIA device plugin runs only on gpu=on nodes, so
// removing that label also removes the plugin, and a pod still placed there
// fails kubelet admission.
func Test_register_NodeLeavingLabelSelectorIsDropped(t *testing.T) {
	s, indexer := newCordonTestScheduler(t)
	selector := labels.Set{"gpu": "on"}.AsSelector()

	node := cordonTestNode("")
	node.Labels = map[string]string{"gpu": "on"}
	require.NoError(t, indexer.Add(node))
	s.register(selector)
	fit, reason := fitsOneGPU(t, s)
	require.True(t, fit, "a node matching the selector must take a one-GPU pod; reason %q", reason)

	// Only the label changes. The scheduler no longer reads this node.
	unlabeled := node.DeepCopy()
	delete(unlabeled.Labels, "gpu")
	require.NoError(t, indexer.Update(unlabeled))
	s.register(selector)
	_, err := s.GetNode(node.Name)
	require.Error(t, err, "a node outside the selector must not stay in the cache")
	fit, _ = fitsOneGPU(t, s)
	require.False(t, fit, "a node outside the selector must not take a GPU pod")

	// Labelling the node again must register its GPUs again, although its
	// register annotation and GPU count never changed.
	require.NoError(t, indexer.Update(node.DeepCopy()))
	s.register(selector)
	fit, reason = fitsOneGPU(t, s)
	require.True(t, fit, "a node back inside the selector must take a one-GPU pod; reason %q", reason)
}
