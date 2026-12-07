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
	"maps"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func TestMalformedNodeMovePreservesReservation(t *testing.T) {
	for _, event := range []string{"add", "update"} {
		t.Run(event, func(t *testing.T) {
			s := moveReplica(t)
			old := assignedTo(movePod(), moveNodeX, 1000)
			s.onAddPod(old)
			bad := assignedTo(old, moveNodeY, 2000)
			bad.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]] = "broken"
			if event == "add" {
				s.onAddPod(bad)
			} else {
				s.onUpdatePod(old, bad)
			}
			assert.Equal(t, trackedNode(s, old), moveNodeX)
			assert.Equal(t, quotaUsed(s), int64(1000))
			pi, ok := s.podManager.GetPod(old)
			assert.Assert(t, ok)
			assert.Equal(t, pi.RawDevices[nvidia.NvidiaGPUDevice][0][0].UUID, "node-x-gpu-0")
			good := assignedTo(old, moveNodeY, 2000)
			if event == "add" {
				s.onAddPod(good)
			} else {
				s.onUpdatePod(bad, good)
			}
			assert.Equal(t, trackedNode(s, old), moveNodeY)
			assert.Equal(t, quotaUsed(s), int64(2000))
		})
	}
}

func TestInformerReconcilesLegacyHygonAnnotation(t *testing.T) {
	for _, event := range []string{"add", "update"} {
		t.Run(event, func(t *testing.T) {
			s := moveReplica(t)
			oldSupport, oldAliases := maps.Clone(device.SupportDevices), maps.Clone(device.PodDeviceAnnoAliases)
			t.Cleanup(func() { device.SupportDevices, device.PodDeviceAnnoAliases = oldSupport, oldAliases })
			const vendor, primary, legacy = "HCU", "hami.io/dcu-devices-allocated", "hami.io/hcu-devices-allocated"
			device.SupportDevices[vendor] = primary
			device.PodDeviceAnnoAliases[primary] = []string{legacy}
			memory := device.DevicesMap[vendor].GetResourceNames().ResourceMemoryName
			old := movePod()
			old.Annotations = map[string]string{util.AssignedNodeAnnotations: moveNodeX, legacy: "HCU-a,HCU,1000,0:;"}
			s.onAddPod(old)
			changed := old.DeepCopy()
			delete(changed.Annotations, legacy)
			changed.Annotations[primary] = "HCU-b,HCU,2000,0:;"
			if event == "add" {
				s.onAddPod(changed)
			} else {
				s.onUpdatePod(old, changed)
			}
			pi, ok := s.podManager.GetPod(old)
			assert.Assert(t, ok)
			assert.Equal(t, pi.Devices[vendor][0][0].UUID, "HCU-b")
			assert.Equal(t, pi.RawDevices[vendor][0][0].UUID, "HCU-b")
			quota := s.quotaManager.GetResourceQuota()[old.Namespace]
			assert.Equal(t, (*quota)[memory].Used, int64(2000))
		})
	}
}

func TestAllocationRewriteAnnotationPrecedence(t *testing.T) {
	const vendor, primary, legacy, second = "HCU", "test/active", "test/legacy", "test/older"
	oldSupport, oldAliases := device.SupportDevices, device.PodDeviceAnnoAliases
	t.Cleanup(func() { device.SupportDevices, device.PodDeviceAnnoAliases = oldSupport, oldAliases })
	device.SupportDevices = map[string]string{vendor: primary}
	device.PodDeviceAnnoAliases = map[string][]string{primary: {legacy, second}}
	for _, tc := range []struct {
		name          string
		before, after map[string]string
		want          bool
	}{
		{"legacy to primary", map[string]string{legacy: "old"}, map[string]string{primary: "new"}, true},
		{"primary to legacy", map[string]string{primary: "old"}, map[string]string{legacy: "new"}, true},
		{"same across keys", map[string]string{legacy: "same"}, map[string]string{primary: "same"}, false},
		{"primary wins", map[string]string{primary: "same", legacy: "old"}, map[string]string{primary: "same", legacy: "new"}, false},
		{"empty primary wins", map[string]string{primary: "", legacy: "old"}, map[string]string{primary: "new"}, false},
		{"alias order", map[string]string{legacy: "old", second: "same"}, map[string]string{primary: "same"}, true},
		{"absent after", map[string]string{primary: "old"}, map[string]string{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, next := movePod(), movePod()
			old.Annotations, next.Annotations = tc.before, tc.after
			assert.Equal(t, allocationRewritten(old, next), tc.want)
		})
	}
}

func TestMalformedSameNodeUpdateKeepsLastGoodMetadata(t *testing.T) {
	s := moveReplica(t)
	old := assignedTo(movePod(), moveNodeX, 1000)
	s.onAddPod(old)
	bad := assignedTo(old, moveNodeX, 2000)
	bad.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]] = "broken"
	for _, previous := range []*corev1.Pod{old, bad} {
		s.onUpdatePod(previous, bad)
		pi, ok := s.podManager.GetPod(old)
		assert.Assert(t, ok)
		assert.Equal(t, pi.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]], old.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]])
		assert.Equal(t, quotaUsed(s), int64(1000))
	}
	good := assignedTo(old, moveNodeX, 2000)
	s.onUpdatePod(bad, good)
	assert.Equal(t, quotaUsed(s), int64(2000))
}

func TestMalformedMovedAddKeepsPendingFilterWrite(t *testing.T) {
	pod := movePod()
	s, kubeClient := filterLeader(t, pod, 1)
	current := filterTo(t, s, kubeClient, pod, moveNodeY)
	write := s.filterWrites[pod.UID]
	write.at = write.at.Add(-filterWriteSettle)
	s.filterWrites[pod.UID] = write
	bad := assignedTo(pod, moveNodeX, 1000)
	bad.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]] = "broken"
	s.onAddPod(bad)
	assert.Equal(t, trackedNode(s, pod), moveNodeY)
	assert.Equal(t, len(s.filterWrites), 1)
	assert.Equal(t, quotaUsed(s), int64(1000))
	s.onAddPod(current)
	assert.Equal(t, len(s.filterWrites), 0)
	assert.Equal(t, trackedNode(s, pod), moveNodeY)
}

func TestMalformedBoundNodeMoveReportsWarningAndPreservesUsage(t *testing.T) {
	s := moveReplica(t)
	recorder := record.NewFakeRecorder(1)
	s.eventRecorder = recorder
	old := assignedTo(movePod(), moveNodeX, 1000)
	s.onAddPod(old)
	bad := assignedTo(old, moveNodeY, 2000)
	bad.Spec.NodeName = moveNodeY
	bad.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]] = "malformed"
	s.onAddPod(bad)
	assert.Equal(t, trackedNode(s, old), moveNodeX)
	assert.Equal(t, quotaUsed(s), int64(1000))
	select {
	case event := <-recorder.Events:
		assert.Assert(t, strings.Contains(event, EventReasonAllocationDecodeFailed), "event: %s", event)
		assert.Assert(t, strings.Contains(event, moveNodeY), "event: %s", event)
	case <-time.After(time.Second):
		t.Fatal("expected malformed allocation warning")
	}
}

func TestMovedAddRejectsMismatchedPodIdentity(t *testing.T) {
	s := moveReplica(t)
	old := assignedTo(movePod(), moveNodeX, 1000)
	s.onAddPod(old)
	other := assignedTo(old, moveNodeY, 2000)
	other.Name = "different-name"
	s.onAddPod(other)
	pi, ok := s.podManager.GetPod(old)
	assert.Assert(t, ok)
	assert.Equal(t, pi.Name, old.Name)
	assert.Equal(t, pi.NodeID, moveNodeX)
	assert.Equal(t, pi.Devices[nvidia.NvidiaGPUDevice][0][0].UUID, "node-x-gpu-0")
	assert.Equal(t, quotaUsed(s), int64(1000))
}
