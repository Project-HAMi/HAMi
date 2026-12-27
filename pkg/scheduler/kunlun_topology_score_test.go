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
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/kunlun"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Under binpack the pod should take the cards that complete a group, and leave
// the larger free group of the other node to a pod that needs it. Under spread
// it should still go to the less used node, and keep the free groups at equal
// usage.
func TestFilterKunlunKeepsFreeGroups(t *testing.T) {
	assert.NilError(t, initTestDevices(t, &config.Config{KunlunConfig: kunlun.KunlunConfig{ResourceCountName: "kunlunxin.com/xpu"}}))
	for _, tc := range []struct {
		name, policy string
		count        int64
		want, other  []int // cards in use on each node
	}{
		{"one card", "binpack", 1, []int{0, 1, 2}, []int{0, 1, 4, 5}},
		{"two cards", "binpack", 2, []int{0, 1}, []int{0, 1, 2}},
		{"four cards under spread", "spread", 4, nil, []int{0}},
		{"less used node under spread", "spread", 1, []int{0}, []int{0, 1}},
		{"equal usage under spread", "spread", 1, []int{0, 1, 4, 5}, []int{0, 1, 2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := makeGPUPod("worker", "default", "", 1)
			pod.Annotations = map[string]string{util.NodeSchedulerPolicyAnnotationKey: tc.policy}
			pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"kunlunxin.com/xpu": *resource.NewQuantity(tc.count, resource.DecimalSI)}
			s := schedulerWithPods(t, pod)
			t.Cleanup(s.Stop)
			previousClient := client.KubeClient
			client.KubeClient = s.kubeClient
			t.Cleanup(func() { client.KubeClient = previousClient })

			var nodes []*corev1.Node
			for name, used := range map[string][]int{"want": tc.want, "other": tc.other} {
				node := makeNodeWithLabels(name, nil)
				node.Status.Allocatable = corev1.ResourceList{"kunlunxin.com/xpu": resource.MustParse("8")}
				node.Status.Capacity = node.Status.Allocatable
				infos, err := device.GetDevices()[kunlun.KunlunGPUCommonWord].GetNodeDevices(*node)
				assert.NilError(t, err)
				cards := make([]device.DeviceInfo, 0, len(infos))
				for _, info := range infos {
					cards = append(cards, *info)
				}
				s.addNode(name, &device.NodeInfo{ID: name, Node: node, Devices: map[string][]device.DeviceInfo{kunlun.KunlunGPUDevice: cards}})
				for _, i := range used {
					resident := makeGPUPod(fmt.Sprintf("%s-%d", name, i), "default", "", 1)
					s.podManager.AddPod(resident, name, device.PodDevices{kunlun.KunlunGPUDevice: {{{Idx: i, UUID: cards[i].ID, Type: kunlun.KunlunGPUDevice}}}})
				}
				nodes = append(nodes, node)
			}
			s.nodeLister = newTestNodeLister(t, nodes...)

			names := []string{"want", "other"}
			result, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &names})
			assert.NilError(t, err)
			assert.Assert(t, result.NodeNames != nil, "not scheduled: %v", result.FailedNodes)
			assert.DeepEqual(t, *result.NodeNames, []string{"want"})
		})
	}
}
