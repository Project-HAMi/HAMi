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
	"github.com/Project-HAMi/HAMi/pkg/device/mthreads"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// Moore Threads keeps every container of a pod on one card, so the first
// container must pick a card that has room for the whole pod.
func TestCalcScoreKeepsAMthreadsPodOnACardWithRoom(t *testing.T) {
	cfg := defaultTestDeviceConfig()
	cfg.MthreadsConfig = mthreads.MthreadsConfig{
		ResourceCountName:  "mthreads.com/vgpu",
		ResourceMemoryName: "mthreads.com/sgpu-memory",
		ResourceCoreName:   "mthreads.com/sgpu-core",
	}
	if err := initTestDevices(t, cfg); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	// usedCores below 0 means a pod without cores is on the card.
	card := func(index int, usedCores int64) *device.DeviceUsage {
		used := int64(0)
		if usedCores != 0 {
			used = 1
		}
		usedCores = max(usedCores, 0)
		return &device.DeviceUsage{
			ID: fmt.Sprintf("node1-mthreads-%d", index), Index: uint(index),
			Count: 100, Used: used, Usedcores: usedCores, Totalcore: 16,
			Usedmem: usedCores * 1024, Totalmem: 49152,
			Type: mthreads.MthreadsGPUDevice, Health: true,
		}
	}
	ctr := func(name, cores string) corev1.Container {
		limits := corev1.ResourceList{
			"mthreads.com/vgpu":        resource.MustParse("1"),
			"mthreads.com/sgpu-memory": resource.MustParse("16"),
		}
		if cores != "" {
			limits["mthreads.com/sgpu-core"] = resource.MustParse(cores)
		}
		return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Limits: limits}}
	}

	tests := []struct {
		name   string
		policy util.SchedulerPolicyName
		used   [2]int64
		cores  [2]string // of the two containers, 8 each when unset
		want   string
	}{
		{name: "binpack, only card 0 has room for the pod", policy: util.GPUSchedulerPolicyBinpack, used: [2]int64{0, 8}, want: "node1-mthreads-0"},
		{name: "spread, only card 0 has room for the pod", policy: util.GPUSchedulerPolicySpread, used: [2]int64{0, 8}, want: "node1-mthreads-0"},
		{name: "mutex, two idle cards", policy: util.GPUSchedulerPolicyMutex},
		{name: "all cores after a container without cores", policy: util.GPUSchedulerPolicySpread, cores: [2]string{"", "16"}},
		{name: "no cores after a container with all cores", policy: util.GPUSchedulerPolicySpread, cores: [2]string{"16", ""}},
		{name: "all cores needs a card no other pod uses", policy: util.GPUSchedulerPolicyBinpack, used: [2]int64{0, -1}, cores: [2]string{"", "16"}, want: "node1-mthreads-0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.cores == [2]string{} {
				tt.cores = [2]string{"8", "8"}
			}
			task := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "default", Annotations: map[string]string{
					util.GPUSchedulerPolicyAnnotationKey: tt.policy.String(),
				}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{ctr("a", tt.cores[0]), ctr("b", tt.cores[1])}},
			}
			reqs, err := device.Resourcereqs(task)
			assert.NilError(t, err)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
			nodes := map[string]*NodeUsage{"node1": {
				Node: node,
				Devices: policy.DeviceUsageList{
					Policy:      tt.policy.String(),
					DeviceLists: []*policy.DeviceListsScore{{Device: card(0, tt.used[0])}, {Device: card(1, tt.used[1])}},
				},
			}}
			s := NewScheduler()
			s.addNode("node1", &device.NodeInfo{ID: "node1", Node: node, Devices: map[string][]device.DeviceInfo{
				mthreads.MthreadsGPUDevice: {
					{ID: "node1-mthreads-0", Index: 0, Count: 100, Devmem: 49152, Devcore: 16, Type: mthreads.MthreadsGPUDevice, Health: true},
					{ID: "node1-mthreads-1", Index: 1, Count: 100, Devmem: 49152, Devcore: 16, Type: mthreads.MthreadsGPUDevice, Health: true},
				},
			}})
			failed := map[string]string{}
			scores, err := s.calcScore(&nodes, reqs, task, failed)
			assert.NilError(t, err)
			assert.Equal(t, len(scores.NodeList), 1, "the node was refused though a card holds the pod: %v", failed)
			var got []string
			for _, c := range scores.NodeList[0].Devices[mthreads.MthreadsGPUDevice] {
				for _, d := range c {
					got = append(got, d.UUID)
				}
			}
			if tt.want != "" {
				assert.DeepEqual(t, got, []string{tt.want, tt.want})
			} else {
				assert.Equal(t, len(got), 2)
				assert.Equal(t, got[0], got[1], "the pod was split over two cards")
			}
		})
	}
}
