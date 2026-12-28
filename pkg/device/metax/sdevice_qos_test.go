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

package metax

import (
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

// When an idle card still has a stale entry in jqCache (for example, a prior
// pod with another QoS ended before the node annotation synced), container 1
// of a multi-container pod claims the idle card, and container 2 must not be
// rejected with CardQosPolicyMismatch against that stale jqCache entry.
func TestFitPlacesMultiContainerPodOnIdleCardWithStaleQosCache(t *testing.T) {
	req := device.ContainerDeviceRequest{Nums: 1, Type: MetaxSGPUDevice, Memreq: 4096, Coresreq: 20}
	for _, tc := range []struct {
		name     string
		staleQos string
		podQos   string
	}{
		{name: "stale fixed-share overridden by best-effort pod", staleQos: FixedShare, podQos: BestEffort},
		{name: "stale burst-share overridden by fixed-share pod", staleQos: BurstShare, podQos: FixedShare},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jqCache := NewJitteryQosCache()
			jqCache.Add("card-0", tc.staleQos)
			dev := &MetaxSDevices{jqCache: jqCache}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "multi-qos",
					Namespace:   "default",
					Annotations: map[string]string{MetaxSGPUQosPolicy: tc.podQos},
				},
			}
			card := sgpuCard("card-0")
			fit, reason, allocated := placeContainers(t, dev, []*device.DeviceUsage{card}, pod, req, req)
			assert.Assert(t, fit, "the second container was refused: %s", reason)
			assert.Equal(t, len((*allocated)[MetaxSGPUDevice]), 2)
			assert.Equal(t, card.Used, int64(2))

			// Committing the placement must refresh or clear the stale jqCache entry
			// so later pods are checked against the committed QoS policy.
			annos := map[string]string{}
			dev.PatchAnnotations(pod, &annos, *allocated)
			if tc.podQos == BestEffort {
				_, ok := jqCache.Get("card-0")
				assert.Equal(t, ok, false, "stale jqCache entry should be cleared when committed QoS matches reported QoS")
			} else {
				gotQos, ok := jqCache.Get("card-0")
				assert.Equal(t, ok, true)
				assert.Equal(t, gotQos, tc.podQos)
			}
		})
	}
}

// A card already occupied by another pod must still reject a pod with a
// different QoS policy, including when jqCache holds the occupied card's QoS
// or when the incoming pod already has an earlier container on the card.
func TestFitKeepsQosPolicyIsolationForOccupiedCard(t *testing.T) {
	req := device.ContainerDeviceRequest{Nums: 1, Type: MetaxSGPUDevice, Memreq: 4096, Coresreq: 20}
	otherPod := &device.PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "other",
				Namespace:   "default",
				Annotations: map[string]string{MetaxSGPUQosPolicy: FixedShare},
			},
		},
	}

	t.Run("first container rejected against occupied card", func(t *testing.T) {
		jqCache := NewJitteryQosCache()
		jqCache.Add("card-0", FixedShare)
		dev := &MetaxSDevices{jqCache: jqCache}

		card := sgpuCard("card-0")
		card.Used, card.Usedmem, card.Usedcores = 1, 4096, 20
		card.PodInfos = []*device.PodInfo{otherPod}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "p",
				Namespace:   "default",
				Annotations: map[string]string{MetaxSGPUQosPolicy: BestEffort},
			},
		}
		fit, reason, _ := placeContainers(t, dev, []*device.DeviceUsage{card}, pod, req)
		assert.Equal(t, fit, false)
		assert.Equal(t, reason, "1/1 "+CardQosPolicyMismatch)
	})

	t.Run("second container rejected when another pod also occupies the card", func(t *testing.T) {
		jqCache := NewJitteryQosCache()
		jqCache.Add("card-0", FixedShare)
		dev := &MetaxSDevices{jqCache: jqCache}

		card := sgpuCard("card-0")
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "p",
				Namespace:   "default",
				Annotations: map[string]string{MetaxSGPUQosPolicy: BestEffort},
			},
		}
		fit, reason, allocated := placeContainers(t, dev, []*device.DeviceUsage{card}, pod, req)
		assert.Assert(t, fit, "first container failed: %s", reason)

		// Another pod now occupies the card alongside container 1 of pod p.
		card.Used++
		card.Usedmem += 4096
		card.Usedcores += 20
		card.PodInfos = []*device.PodInfo{otherPod}

		fit, _, reason = dev.Fit([]*device.DeviceUsage{card}, req, pod, &device.NodeInfo{}, allocated)
		assert.Equal(t, fit, false)
		assert.Equal(t, reason, "1/1 "+CardQosPolicyMismatch)
	})
}

// A pod that joins a card in use follows the policy of the pods there when the
// card has it too, and the policy in jqCache otherwise.
func TestFitIgnoresStaleQosCacheOnOccupiedCard(t *testing.T) {
	req := device.ContainerDeviceRequest{Nums: 1, Type: MetaxSGPUDevice, Memreq: 4096, Coresreq: 20}
	pod := func(appClass, qos string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: map[string]string{
			MetaxSGPUAppClass: appClass, MetaxSGPUQosPolicy: qos,
		}}}
	}
	for _, tc := range []struct {
		name       string
		customInfo map[string]any
		placed     []*corev1.Pod
		want       bool
	}{
		{"pods have the policy of the card", map[string]any{"QosPolicy": BestEffort}, []*corev1.Pod{pod("", BestEffort), pod("", BestEffort)}, true},
		{"one pod has another policy", map[string]any{"QosPolicy": BestEffort}, []*corev1.Pod{pod("", BestEffort), pod("", FixedShare)}, false},
		{"online pods set no policy", map[string]any{"QosPolicy": BestEffort}, []*corev1.Pod{pod(Online, BestEffort)}, false},
		{"card reports no policy", nil, []*corev1.Pod{pod("", BestEffort)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jqCache := NewJitteryQosCache()
			jqCache.Add("card-0", FixedShare)
			dev := &MetaxSDevices{jqCache: jqCache}
			card := sgpuCard("card-0")
			card.CustomInfo = tc.customInfo
			for _, p := range tc.placed {
				card.Used++
				card.PodInfos = append(card.PodInfos, &device.PodInfo{Pod: p})
			}
			assert.Equal(t, dev.checkDeviceQos(BestEffort, *card, req), tc.want)
		})
	}
}
