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

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// An online sGPU pod whose two containers fit on the node's only card used to
// be refused, because the second container did not count the first as a pod
// of the online class on that card.
func TestCalcScorePlacesAnOnlineMetaxPodOnOneCard(t *testing.T) {
	cfg := defaultTestDeviceConfig()
	cfg.MetaxConfig = metax.MetaxConfig{
		ResourceCountName:   "metax-tech.com/gpu",
		ResourceVCountName:  "metax-tech.com/sgpu",
		ResourceVMemoryName: "metax-tech.com/vmemory",
		ResourceVCoreName:   "metax-tech.com/vcore",
	}
	if err := initTestDevices(t, cfg); err != nil {
		t.Fatalf("failed to initialize devices: %v", err)
	}

	for _, appClass := range []string{metax.Online, metax.Offline} {
		t.Run(appClass, func(t *testing.T) {
			limits := corev1.ResourceList{
				"metax-tech.com/sgpu":    resource.MustParse("1"),
				"metax-tech.com/vmemory": resource.MustParse("4"),
				"metax-tech.com/vcore":   resource.MustParse("10"),
			}
			task := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "online", Namespace: "default", Annotations: map[string]string{
					metax.MetaxSGPUAppClass:  appClass,
					metax.MetaxSGPUQosPolicy: metax.BestEffort,
				}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "a", Resources: corev1.ResourceRequirements{Limits: limits}},
					{Name: "b", Resources: corev1.ResourceRequirements{Limits: limits}},
				}},
			}
			reqs, err := device.Resourcereqs(task)
			assert.NilError(t, err)

			nodes := map[string]*NodeUsage{"node1": {
				Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}},
				Devices: policy.DeviceUsageList{
					Policy: util.GPUSchedulerPolicyBinpack.String(),
					DeviceLists: []*policy.DeviceListsScore{{Device: &device.DeviceUsage{
						ID: "card-0", Count: 16, Totalmem: 32768, Totalcore: 100,
						Type: metax.MetaxSGPUDevice, Health: true,
						CustomInfo: map[string]any{"QosPolicy": metax.BestEffort},
					}}},
				},
			}}
			s := NewScheduler()
			s.addNode("node1", &device.NodeInfo{ID: "node1", Node: nodes["node1"].Node, Devices: map[string][]device.DeviceInfo{
				metax.MetaxSGPUDevice: {{ID: "card-0", Count: 16, Devmem: 32768, Devcore: 100, Type: metax.MetaxSGPUDevice, Health: true}},
			}})
			failed := map[string]string{}
			scores, err := s.calcScore(&nodes, reqs, task, failed)
			assert.NilError(t, err)
			assert.Equal(t, len(scores.NodeList), 1, "the node was refused: %v", failed)
			assert.Equal(t, len(scores.NodeList[0].Devices[metax.MetaxSGPUDevice]), 2)
		})
	}
}
