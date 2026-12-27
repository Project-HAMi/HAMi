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

package remotegpu

import (
	"context"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

// In a preemption trial the victims' own clients, which the server still
// reports, do not keep the card taken. A client no pod accounts for does, and a
// Fit for any other pod still counts the victims.
func TestAssumeGone_FreesOnlyTheVictimsForOneTrial(t *testing.T) {
	victim := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "victim", UID: "uid-victim", Annotations: map[string]string{AllocatedAnnos: device.EncodePodSingleDevice(device.PodSingleDevice{
			{{UUID: "gpu-a/GPU-1", Type: RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100}},
		})}},
		Spec: corev1.PodSpec{NodeName: "cpu-1"},
	}
	stubFleet(t, []corev1.Node{lupineNode("gpu-a", "10.0.0.5", "", []*device.DeviceInfo{gpu("GPU-1", 40000)})}, []corev1.Pod{victim}, nil)
	report := map[string][]string{"GPU-1": {"uid-victim/app"}}
	prev := fetchBusyDevices
	fetchBusyDevices = func(context.Context, string) (map[string][]string, error) { return report, nil }
	t.Cleanup(func() { fetchBusyDevices = prev })

	dev := InitRemoteGPUDevice(testConfig())
	trial := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "urgent", UID: "uid-urgent"}}
	fits := func(pod *corev1.Pod) bool {
		dev.pool.fetchedAt = time.Time{}
		dev.pool.snapshot(context.Background())
		// The node usage of a trial has no victims in it.
		ok, _, _ := dev.Fit([]*device.DeviceUsage{card("gpu-a", "GPU-1", 40000)}, request(1, 0), pod, nil, &device.PodDevices{})
		return ok
	}
	assert.Assert(t, !fits(trial), "the victim holds the card")

	done := dev.AssumeGone(trial, map[types.UID]struct{}{"uid-victim": {}})
	assert.Assert(t, fits(trial))
	assert.Assert(t, !fits(trial.DeepCopy()), "only the trial's own copy of the pod leaves the victim out")
	report = map[string][]string{"GPU-1": {"uid-victim/app", "10.0.0.9:host:4026531836:7"}}
	assert.Assert(t, !fits(trial), "evicting the victim does not end a client run by hand")

	report = map[string][]string{"GPU-1": {"uid-victim/app"}}
	done()
	assert.Assert(t, !fits(trial), "the victim counts again after the trial")
	assert.Equal(t, len(dev.pool.leaving), 0)
}
