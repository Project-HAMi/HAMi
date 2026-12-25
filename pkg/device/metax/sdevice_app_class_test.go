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

// placeContainers fits each request of pod in turn on devices and records the
// usage the way the scheduler does between two containers of one pod.
func placeContainers(t *testing.T, dev *MetaxSDevices, devices []*device.DeviceUsage, pod *corev1.Pod, reqs ...device.ContainerDeviceRequest) (bool, string, *device.PodDevices) {
	t.Helper()
	allocated := &device.PodDevices{}
	for _, req := range reqs {
		fit, tmp, reason := dev.Fit(devices, req, pod, &device.NodeInfo{}, allocated)
		if !fit {
			return false, reason, allocated
		}
		for i := range tmp[MetaxSGPUDevice] {
			for _, du := range devices {
				if du.ID == tmp[MetaxSGPUDevice][i].UUID {
					assert.NilError(t, dev.AddResourceUsage(pod, du, &tmp[MetaxSGPUDevice][i]))
				}
			}
		}
		(*allocated)[MetaxSGPUDevice] = append((*allocated)[MetaxSGPUDevice], tmp[MetaxSGPUDevice])
	}
	return true, "", allocated
}

func sgpuCard(id string) *device.DeviceUsage {
	return &device.DeviceUsage{
		ID:         id,
		Count:      16,
		Totalmem:   32768,
		Totalcore:  100,
		Type:       MetaxSGPUDevice,
		Health:     true,
		CustomInfo: map[string]any{"QosPolicy": BestEffort},
	}
}

// Two containers of an online or offline pod fit together on one card, so
// the second must not be turned away from the card the first one took.
func TestFitPlacesTheContainersOfAnAppClassPodOnOneCard(t *testing.T) {
	req := device.ContainerDeviceRequest{Nums: 1, Type: MetaxSGPUDevice, Memreq: 4096, Coresreq: 10}
	for _, appClass := range []string{"", Online, Offline} {
		t.Run("app class "+appClass, func(t *testing.T) {
			annos := map[string]string{MetaxSGPUQosPolicy: BestEffort}
			if appClass != "" {
				annos[MetaxSGPUAppClass] = appClass
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: annos}}
			card := sgpuCard("card-0")
			fit, reason, allocated := placeContainers(t, &MetaxSDevices{jqCache: NewJitteryQosCache()}, []*device.DeviceUsage{card}, pod, req, req)
			assert.Assert(t, fit, "the second container was refused: %s", reason)
			assert.Equal(t, len((*allocated)[MetaxSGPUDevice]), 2)
			assert.Equal(t, card.Used, int64(2))
		})
	}
}

// A card that another pod uses keeps its app class rules.
func TestFitKeepsTheAppClassRulesForOtherPods(t *testing.T) {
	req := device.ContainerDeviceRequest{Nums: 1, Type: MetaxSGPUDevice, Memreq: 4096, Coresreq: 10}
	other := func(annos map[string]string) *device.PodInfo {
		return &device.PodInfo{Pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default", Annotations: annos}}}
	}
	tests := []struct {
		name     string
		onCard   map[string]string
		appClass string
		fit      bool
	}{
		{name: "online pod onto a card with a normal pod", onCard: map[string]string{}, appClass: Online},
		{name: "normal pod onto a card with an online pod", onCard: map[string]string{MetaxSGPUAppClass: Online}, appClass: ""},
		{name: "offline pod onto a card with an online pod", onCard: map[string]string{MetaxSGPUAppClass: Online}, appClass: Offline},
		{name: "online pod onto a card with an offline pod", onCard: map[string]string{MetaxSGPUAppClass: Offline}, appClass: Online, fit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			card := sgpuCard("card-0")
			card.Used, card.Usedmem, card.Usedcores = 1, 4096, 10
			card.PodInfos = []*device.PodInfo{other(tt.onCard)}
			annos := map[string]string{}
			if tt.appClass != "" {
				annos[MetaxSGPUAppClass] = tt.appClass
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: annos}}
			fit, _, _ := placeContainers(t, &MetaxSDevices{jqCache: NewJitteryQosCache()}, []*device.DeviceUsage{card}, pod, req)
			assert.Equal(t, fit, tt.fit)
		})
	}
}
