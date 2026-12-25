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

package enflame

import (
	"fmt"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

func oneCardDRS(index int, used int64) *device.DeviceUsage {
	return &device.DeviceUsage{
		ID:       fmt.Sprintf("node-a-enflame-drs-%d", index),
		Index:    uint(index),
		Count:    6,
		Used:     used,
		Usedmem:  used * 6 * 1024,
		Totalmem: 40960,
		Type:     EnflameVGCUDevice,
		Health:   true,
		CustomInfo: map[string]any{
			"minor":    fmt.Sprint(index),
			"index":    fmt.Sprint(index),
			"profiles": map[string]string{"1g.6gb": "0", "3g.20gb": "1", "6g.40gb": "2"},
		},
	}
}

func drsPod(annos map[string]string, slices ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: annos}}
	for i, s := range slices {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
			Name: fmt.Sprintf("c%d", i),
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"enflame.com/drs-gcu": resource.MustParse(s),
			}},
		})
	}
	return pod
}

// placeDRSPod fits the containers of pod in turn and records the usage the way
// the scheduler does between two containers of one pod.
func placeDRSPod(t *testing.T, devices []*device.DeviceUsage, pod *corev1.Pod) (bool, string, device.PodDevices) {
	t.Helper()
	dev := InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"})
	allocated := device.PodDevices{}
	for i := range pod.Spec.Containers {
		req, err := dev.GenerateResourceRequests(&pod.Spec.Containers[i])
		assert.NilError(t, err)
		fit, tmp, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, &allocated)
		if !fit {
			return false, reason, allocated
		}
		for j := range tmp[EnflameVGCUDevice] {
			for _, du := range devices {
				if du.ID == tmp[EnflameVGCUDevice][j].UUID {
					assert.NilError(t, dev.AddResourceUsage(pod, du, &tmp[EnflameVGCUDevice][j]))
				}
			}
		}
		allocated[EnflameVGCUDevice] = append(allocated[EnflameVGCUDevice], tmp[EnflameVGCUDevice])
	}
	return true, "", allocated
}

// cardsOf lists the card each container got.
func cardsOf(allocated device.PodDevices) []string {
	var cards []string
	for _, ctr := range allocated[EnflameVGCUDevice] {
		for _, d := range ctr {
			cards = append(cards, d.UUID)
		}
	}
	return cards
}

// The device plugin creates the DRS slice of every container on the one card
// in gcu-assigned-index, so the containers of a pod must share a card.
func TestFitPutsTheDRSContainersOfAPodOnOneCard(t *testing.T) {
	t.Run("the first container's card has no room for the second", func(t *testing.T) {
		devices := []*device.DeviceUsage{oneCardDRS(0, 0), oneCardDRS(1, 3)}
		fit, reason, allocated := placeDRSPod(t, devices, drsPod(map[string]string{}, "3", "3"))
		assert.Assert(t, fit, reason)
		assert.DeepEqual(t, cardsOf(allocated), []string{"node-a-enflame-drs-0", "node-a-enflame-drs-0"})

		annos := map[string]string{}
		InitEnflameDevice(EnflameConfig{ResourceNameDRSGCU: "enflame.com/drs-gcu"}).PatchAnnotations(drsPod(nil, "3", "3"), &annos, allocated)
		assert.Equal(t, annos[PodAssignedGCUIdx], "0")
	})

	t.Run("no card has room for the whole pod", func(t *testing.T) {
		devices := []*device.DeviceUsage{oneCardDRS(0, 3), oneCardDRS(1, 3)}
		fit, _, allocated := placeDRSPod(t, devices, drsPod(map[string]string{}, "3", "3"))
		assert.Assert(t, !fit, "the pod was split over %v", cardsOf(allocated))
	})

	t.Run("mutex keeps the pod on the card its first container took", func(t *testing.T) {
		devices := []*device.DeviceUsage{oneCardDRS(0, 0), oneCardDRS(1, 0)}
		pod := drsPod(map[string]string{util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyMutex.String()}, "1", "1")
		fit, reason, allocated := placeDRSPod(t, devices, pod)
		assert.Assert(t, fit, reason)
		cards := cardsOf(allocated)
		assert.Equal(t, cards[0], cards[1])
	})

	t.Run("mutex still refuses a card another pod uses", func(t *testing.T) {
		devices := []*device.DeviceUsage{oneCardDRS(0, 1)}
		pod := drsPod(map[string]string{util.GPUSchedulerPolicyAnnotationKey: util.GPUSchedulerPolicyMutex.String()}, "1", "1")
		fit, _, _ := placeDRSPod(t, devices, pod)
		assert.Assert(t, !fit)
	})

	t.Run("a single container pod is unchanged", func(t *testing.T) {
		devices := []*device.DeviceUsage{oneCardDRS(0, 0), oneCardDRS(1, 3)}
		fit, reason, allocated := placeDRSPod(t, devices, drsPod(map[string]string{}, "3"))
		assert.Assert(t, fit, reason)
		assert.DeepEqual(t, cardsOf(allocated), []string{"node-a-enflame-drs-1"})
	})
}
