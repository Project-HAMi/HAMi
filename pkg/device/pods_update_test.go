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

package device

import (
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestUpdatePodDeviceReleasesInitContainerResources(t *testing.T) {
	m := NewPodManager()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod-uid", Name: "pod", Namespace: "ns"}}
	peak := PodDevices{"NVIDIA": {{{UUID: "GPU-a", Usedmem: 2048}}}}
	shrunk := PodDevices{"NVIDIA": {{{UUID: "GPU-a", Usedmem: 512}}}}

	m.AddPod(pod, "node-1", peak)

	old, ok := m.UpdatePodDevice(pod, shrunk)
	assert.Equal(t, ok, true)
	assert.Equal(t, old["NVIDIA"][0][0].Usedmem, int64(2048))

	pi, found := m.GetPod(pod)
	assert.Equal(t, found, true)
	assert.Equal(t, pi.Devices["NVIDIA"][0][0].Usedmem, int64(512))
	assert.Equal(t, pi.InitContainerResourceReleased, true)

	// Re-adding the pod (e.g. informer resync) must not re-inflate shrunk usage.
	m.AddPod(pod, "node-1", peak)
	pi, found = m.GetPod(pod)
	assert.Equal(t, found, true)
	assert.Equal(t, pi.Devices["NVIDIA"][0][0].Usedmem, int64(512))
}

func TestUpdatePodDeviceUnknownPod(t *testing.T) {
	m := NewPodManager()
	old, ok := m.UpdatePodDevice(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "missing"}}, nil)
	assert.Assert(t, old == nil)
	assert.Equal(t, ok, false)
}
