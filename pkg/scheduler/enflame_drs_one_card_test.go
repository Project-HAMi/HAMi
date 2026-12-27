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

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/enflame"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// The Enflame device plugin creates every container's DRS slice on the one
// card in gcu-assigned-index, so a pod whose containers do not fit on one
// card together must not be split over two.
func TestCalcScoreKeepsAnEnflameDRSPodOnOneCard(t *testing.T) {
	cfg := defaultTestDeviceConfig()
	cfg.EnflameConfig = enflame.EnflameConfig{
		ResourceNameGCU:    "enflame.com/gcu",
		ResourceNameDRSGCU: "enflame.com/drs-gcu",
		ResourceNameMemory: "enflame.com/gcu-memory",
		ResourceNameCore:   "enflame.com/gcu-core",
	}
	if err := initTestDevices(t, cfg); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	card := func(index int, used int64) *device.DeviceUsage {
		return &device.DeviceUsage{
			ID: fmt.Sprintf("node1-enflame-drs-%d", index), Index: uint(index),
			Count: 6, Used: used, Usedmem: used * 6 * 1024, Totalmem: 40960, Totalcore: 100,
			Type: enflame.EnflameVGCUDevice, Health: true,
			CustomInfo: map[string]any{
				"minor": fmt.Sprint(index), "index": fmt.Sprint(index),
				"profiles": map[string]string{"1g.6gb": "0", "3g.20gb": "1", "6g.40gb": "2"},
			},
		}
	}
	ctr := func(name, slices string, restart *corev1.ContainerRestartPolicy) corev1.Container {
		return corev1.Container{Name: name, RestartPolicy: restart, Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"enflame.com/drs-gcu": resource.MustParse(slices)},
		}}
	}
	always := corev1.ContainerRestartPolicyAlways
	two := []corev1.Container{ctr("a", "3", nil), ctr("b", "3", nil)}

	tests := []struct {
		name  string
		used  [2]int64
		init  []corev1.Container
		app   []corev1.Container
		cards []string
	}{
		{name: "one card has room for the pod", used: [2]int64{0, 3}, app: two, cards: []string{"node1-enflame-drs-0", "node1-enflame-drs-0"}},
		{name: "no card has room for the pod", used: [2]int64{3, 3}, app: two},
		{
			name: "a sidecar needs room next to the app", used: [2]int64{0, 3},
			init: []corev1.Container{ctr("s", "3", &always)}, app: two[:1],
			cards: []string{"node1-enflame-drs-0", "node1-enflame-drs-0"},
		},
		{
			name: "a later init container is larger than the first", used: [2]int64{0, 5},
			init: []corev1.Container{ctr("i", "1", nil), ctr("j", "3", nil)}, app: []corev1.Container{ctr("a", "1", nil)},
			cards: []string{"node1-enflame-drs-0", "node1-enflame-drs-0", "node1-enflame-drs-0"},
		},
		{
			name: "an init container gives its slices back", used: [2]int64{6, 0},
			init: []corev1.Container{ctr("i", "6", nil)}, app: two,
			cards: []string{"node1-enflame-drs-1", "node1-enflame-drs-1", "node1-enflame-drs-1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			task := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "drs", Namespace: "default", Annotations: map[string]string{}},
				Spec:       corev1.PodSpec{InitContainers: tt.init, Containers: tt.app},
			}
			reqs, err := device.Resourcereqs(task)
			assert.NilError(t, err)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			nodes := map[string]*NodeUsage{"node1": {
				Node: node,
				Devices: policy.DeviceUsageList{
					Policy:      util.GPUSchedulerPolicyBinpack.String(),
					DeviceLists: []*policy.DeviceListsScore{{Device: card(0, tt.used[0])}, {Device: card(1, tt.used[1])}},
				},
			}}
			s := NewScheduler()
			s.addNode("node1", &device.NodeInfo{ID: "node1", Node: node, Devices: map[string][]device.DeviceInfo{
				enflame.EnflameVGCUDevice: {
					{ID: "node1-enflame-drs-0", Index: 0, Count: 6, Devmem: 40960, Devcore: 100, Type: enflame.EnflameVGCUDevice, Health: true},
					{ID: "node1-enflame-drs-1", Index: 1, Count: 6, Devmem: 40960, Devcore: 100, Type: enflame.EnflameVGCUDevice, Health: true},
				},
			}})
			failed := map[string]string{}
			scores, err := s.calcScore(&nodes, reqs, task, failed)
			assert.NilError(t, err)
			if tt.cards == nil {
				var got []string
				if len(scores.NodeList) > 0 {
					for _, ctr := range scores.NodeList[0].Devices[enflame.EnflameVGCUDevice] {
						for _, d := range ctr {
							got = append(got, d.UUID)
						}
					}
				}
				assert.Equal(t, len(scores.NodeList), 0, "the pod was split over %v", got)
				return
			}
			assert.Equal(t, len(scores.NodeList), 1, "the node was refused: %v", failed)
			var got []string
			for _, ctr := range scores.NodeList[0].Devices[enflame.EnflameVGCUDevice] {
				for _, d := range ctr {
					got = append(got, d.UUID)
				}
			}
			assert.DeepEqual(t, got, tt.cards)
		})
	}
}
