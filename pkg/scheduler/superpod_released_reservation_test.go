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
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func releasedSuperpodPod(name, task string) *corev1.Pod {
	p := makeGPUPod(name, "default", "", 1)
	p.Labels[util.TaskIDLabel] = task
	p.Labels[util.SuperpodTotalRequestLabel] = "2"
	p.Annotations = map[string]string{
		util.NodeSchedulerPolicyAnnotationKey: util.NodeSchedulerPolicySuperpod.String(),
	}
	return p
}

func TestSuperpodSkipsReleasedAllocationAnnotations(t *testing.T) {
	resetSuperpodTestDevices(t)
	resetQuotaManager(t)
	previousPolicy := config.NodeSchedulerPolicy
	config.NodeSchedulerPolicy = "binpack"
	t.Cleanup(func() { config.NodeSchedulerPolicy = previousPolicy })

	a0 := releasedSuperpodPod("a-0", "task-a")
	b0 := releasedSuperpodPod("b-0", "task-b")
	s := schedulerWithPods(t, a0, b0)
	t.Cleanup(s.Stop)
	previousClient := client.KubeClient
	client.KubeClient = s.kubeClient
	t.Cleanup(func() { client.KubeClient = previousClient })

	node := makeNodeWithLabels("n1", map[string]string{util.SuperPodIDLabel: "sp-1"})
	node.Status.Allocatable = corev1.ResourceList{corev1.ResourcePods: resource.MustParse("110")}
	s.superpodInformersSynced = true
	s.nodeLister = newTestNodeLister(t, node)
	s.addNode("n1", &device.NodeInfo{
		ID:   "n1",
		Node: node,
		Devices: map[string][]device.DeviceInfo{
			nvidia.NvidiaGPUDevice: {
				makeGPUDeviceInfo("n1-gpu0", 0, 1),
				makeGPUDeviceInfo("n1-gpu1", 1, 1),
			},
		},
	})
	names := []string{"n1"}

	// Filter reserves on n1, then kube-scheduler fails the cycle before the
	// annotation-cleanup patch reaches podLister.
	got, err := s.Filter(extenderv1.ExtenderArgs{Pod: a0, NodeNames: &names})
	require.NoError(t, err)
	require.Len(t, *got.NodeNames, 1)

	filtered, err := s.kubeClient.CoreV1().Pods("default").Get(context.Background(), "a-0", metav1.GetOptions{})
	require.NoError(t, err)
	s.onUpdatePod(a0, filtered)
	failed := withSchedulingFailure(filtered, "Permit timeout")
	s.onUpdatePod(filtered, failed)
	s.podLister = newTestPodLister(t, failed, b0)

	_, held := s.podManager.GetPod(failed)
	require.False(t, held, "allocation of a-0 should be released")
	require.True(t, s.reservationReleased(failed))
	require.Equal(t, "n1", failed.Annotations[util.AssignedNodeAnnotations])

	_, overall, _, err := s.getNodesUsage(nil, nil)
	require.NoError(t, err)
	for _, d := range (*overall)["n1"].Devices.DeviceLists {
		require.Zero(t, d.Device.Used, "device %s should be free", d.Device.ID)
	}

	reservations, err := s.collectAnchoredTaskReservations(map[string]struct{}{"sp-1": {}}, *overall, b0)
	require.NoError(t, err)
	require.Zero(t, reservations["sp-1"], "released allocation should not reserve superpod capacity")

	got, err = s.Filter(extenderv1.ExtenderArgs{Pod: b0, NodeNames: &names})
	require.NoError(t, err)
	require.NotNil(t, got.NodeNames, "b-0 should fit in sp-1 after a-0 was released, failed nodes: %v", got.FailedNodes)
	require.Equal(t, []string{"n1"}, *got.NodeNames)

	ctx := s.prepareSuperpodContext(releasedSuperpodPod("a-1", "task-a"), util.NodeSchedulerPolicySuperpod.String())
	require.NotNil(t, ctx)
	require.False(t, ctx.TaskAnchored, "task-a should not be anchored by a released allocation, got superpods %v", ctx.Superpods)
}
