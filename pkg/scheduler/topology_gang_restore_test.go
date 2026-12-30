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
	"flag"
	"fmt"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func simulateSchedulerRestart(c *gangCluster) {
	c.t.Helper()
	view := c.s.topology.Load()
	c.s.onStoppedLeading()
	c.s.topology.Store(view)
	c.s.synced.Store(true)
}

// TestGangClaimSurvivesRestartWithMissingOrGatedSibling verifies that when a
// half-placed bound gang has at least one ungated pending sibling and another
// sibling is transiently missing or scheduling-gated during a scheduler
// restart, restoreTopologyGangClaims still holds the bound gang's Domain Lease
// instead of letting a rival gang steal the rack.
func TestGangClaimSurvivesRestartWithMissingOrGatedSibling(t *testing.T) {
	cases := []struct {
		name  string
		block func(c *gangCluster, pod *corev1.Pod)
		unblk func(c *gangCluster, pod *corev1.Pod)
	}{
		{
			name: "missing_sibling_awaiting_recreation",
			block: func(c *gangCluster, pod *corev1.Pod) {
				c.remove(pod.Name)
			},
			unblk: func(c *gangCluster, pod *corev1.Pod) {
				require.NoError(c.t, c.pods.Add(pod))
			},
		},
		{
			name: "gated_sibling",
			block: func(c *gangCluster, pod *corev1.Pod) {
				c.sync(pod.Name, func(p *corev1.Pod) {
					p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
				})
			},
			unblk: func(c *gangCluster, pod *corev1.Pod) {
				c.sync(pod.Name, nil)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			a := c.gang("a", 3, 1, 100)
			b := c.gang("b", 2, 1, 100)
			c.place(a[0])

			tc.block(c, a[2])
			simulateSchedulerRestart(c)

			assert.Empty(t, c.filter(b[0]), "rival gang must not steal the restarted half-placed gang's rack")
			group := topologyGroupKey(a[0])
			owned := c.s.topologyDomainLease.OwnedDomains(group)
			assert.NotEmpty(t, owned, "bound gang must hold a Domain Lease after restart")

			tc.unblk(c, a[2])
			c.place(a[1])
			c.place(a[2])
			assert.False(t, c.s.topologyDomainLease.Owns(group), "completed gang must release its Domain Lease")
		})
	}
}

// TestGangClaimSurvivesRestartWhenAllMembersUnreadable verifies that a bound
// hard topology gang keeps its Domain Lease across a restart even if every
// member currently has an unreadable device request (extending #3979, which
// relies on at least one readable sibling as a stand-in).
func TestGangClaimSurvivesRestartWhenAllMembersUnreadable(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	b := c.gang("b", 2, 1, 100)
	node0 := c.place(a[0])

	for _, pod := range a {
		c.sync(pod.Name, func(p *corev1.Pod) {
			if p.Name == a[0].Name {
				p.Spec.NodeName = node0
			}
			unreadableRequest(p)
		})
	}
	simulateSchedulerRestart(c)

	assert.Empty(t, c.filter(b[0]), "rival gang must not steal the rack while members are unreadable")
	group := topologyGroupKey(a[0])
	assert.True(t, c.s.topologyDomainLease.Owns(group))

	for _, pod := range a {
		c.sync(pod.Name, func(p *corev1.Pod) {
			if p.Name == a[0].Name {
				p.Spec.NodeName = node0
			}
		})
	}
	c.place(a[1])
	c.place(a[2])
	assert.False(t, c.s.topologyDomainLease.Owns(group), "completed gang must release its Domain Lease")
}

// TestGangClaimSurvivesRestartWhileRackTemporarilyFull verifies that a bound
// hard topology gang still holds its Domain Lease across a restart when
// transient pods temporarily occupy the rack, so freed cards are not stolen
// by ordinary pods before the remaining gang members retry.
func TestGangClaimSurvivesRestartWhileRackTemporarilyFull(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	c.place(a[0], "node0")

	// Fill two of the remaining three cards so a[1]+a[2] cannot fit yet.
	low0 := c.pod("low-0", "", 0, 0, 100)
	low1 := c.pod("low-1", "", 0, 0, 100)
	c.occupy(low0, "node0")
	c.occupy(low1, "node1")

	simulateSchedulerRestart(c)
	c.s.allocLock.Lock()
	c.s.restoreTopologyGangClaims()
	c.s.allocLock.Unlock()

	group := topologyGroupKey(a[0])
	require.True(t, c.s.topologyDomainLease.Owns(group),
		"bound gang must retain its Domain Lease even while the rack is temporarily full")

	// Once one transient pod exits, two cards remain in the rack—exactly what
	// a[1] and a[2] need. An ordinary pod must not steal one of those cards.
	c.remove("low-0")
	plain := c.pod("plain", "", 0, 0, 100)
	assert.Empty(t, c.filter(plain), "ordinary pod must not take the card freed for the bound gang")

	c.place(a[1])
	c.place(a[2])
	assert.False(t, c.s.topologyDomainLease.Owns(group))
}

// TestGangClaimSurvivesRestartWithOnlyBoundMemberRemaining verifies the
// pending[group]==nil path when the only remaining pod in the lister is the
// already-bound member itself (pod.Spec.NodeName != ""), ensuring boundCount
// includes that member and preserves the exact remaining slot count.
func TestGangClaimSurvivesRestartWithOnlyBoundMemberRemaining(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	b := c.gang("b", 2, 1, 100)
	c.place(a[0], "node0")

	c.remove(a[1].Name)
	c.remove(a[2].Name)
	simulateSchedulerRestart(c)

	assert.Empty(t, c.filter(b[0]), "rival gang must not steal the rack while replacement pods are pending creation")
	group := topologyGroupKey(a[0])
	owned := c.s.topologyDomainLease.OwnedDomains(group)
	require.NotEmpty(t, owned)
	assert.Equal(t, 2, c.s.topologyDomainLease.ForeignRemaining("other", owned[0]))

	require.NoError(t, c.pods.Add(a[1]))
	require.NoError(t, c.pods.Add(a[2]))
	c.place(a[1])
	c.place(a[2])
	assert.False(t, c.s.topologyDomainLease.Owns(group))
}

// TestGangClaimSurvivesRestartAscend950DT is a Filter/Bind integration test
// with the Ascend950DT backend using a fake Kubernetes client and simulated
// topology nodes (no physical NPU hardware). It verifies that a half-placed
// Ascend950DT gang retains its rack Domain Lease across scheduler restart when
// another sibling is transiently scheduling-gated.
func TestGangClaimSurvivesRestartAscend950DT(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	oldDevicesToHandle := device.DevicesToHandle
	oldInRequestDevices := maps.Clone(device.InRequestDevices)
	oldSupportDevices := maps.Clone(device.SupportDevices)
	oldHandshakeAnnos := maps.Clone(util.HandshakeAnnos)
	oldClient := client.KubeClient
	t.Cleanup(func() {
		device.DevicesMap = oldDevicesMap
		device.DevicesToHandle = oldDevicesToHandle
		device.InRequestDevices = oldInRequestDevices
		device.SupportDevices = oldSupportDevices
		util.HandshakeAnnos = oldHandshakeAnnos
		client.KubeClient = oldClient
	})
	resetQuotaManager(t)

	flags := flag.NewFlagSet("ascend950dt-gang-restore", flag.ContinueOnError)
	ascend.ParseConfig(flags)
	require.NoError(t, flags.Set("enable-ascend", "true"))
	t.Cleanup(func() {
		require.NoError(t, flags.Set("enable-ascend", "false"))
	})
	config.InitDefaultDevices()
	dev, ok := device.DevicesMap["Ascend950DT"]
	require.True(t, ok, "default configuration must register Ascend950DT")

	nodes := cceTopologyNodes()[:2]
	api := fake.NewClientset()
	client.KubeClient = api
	s := topologyTestScheduler(t, nodes)
	s.kubeClient = api
	s.eventRecorder = record.NewFakeRecorder(1000)
	podsIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	s.podLister = listerscorev1.NewPodLister(podsIndexer)
	nodeIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	s.nodeLister = listerscorev1.NewNodeLister(nodeIndexer)
	nodeNames := make([]string, 0, len(nodes))
	for i, node := range nodes {
		node.Annotations = map[string]string{
			"hami.io/node-register-Ascend950DT": fmt.Sprintf(
				`[{"ID":"950dt-%d-0","Count":1,"Devmem":98304,"Devcore":32,"Type":"Ascend950DT","Health":true},{"ID":"950dt-%d-1","Count":1,"Devmem":98304,"Devcore":32,"Type":"Ascend950DT","Health":true}]`,
				i, i,
			),
		}
		registered, err := dev.GetNodeDevices(*node)
		require.NoError(t, err)
		info := &device.NodeInfo{
			ID:      node.Name,
			Node:    node,
			Devices: map[string][]device.DeviceInfo{"Ascend950DT": make([]device.DeviceInfo, 0, len(registered))},
		}
		for _, d := range registered {
			info.Devices["Ascend950DT"] = append(info.Devices["Ascend950DT"], *d)
		}
		s.addNode(node.Name, info)
		require.NoError(t, nodeIndexer.Add(node))
		_, err = api.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		require.NoError(t, err)
		nodeNames = append(nodeNames, node.Name)
	}

	makePod := func(name, group string, size int) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				UID:       types.UID(name),
				Annotations: map[string]string{
					util.TopologyGroupAnnotationKey:       group,
					util.TopologyModeAnnotationKey:        util.TopologyModeHard,
					util.TopologyHighestTierAnnotationKey: "1",
					util.TopologyGangSizeAnnotationKey:    fmt.Sprint(size),
				},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceName("huawei.com/Ascend950DT"): resource.MustParse("1"),
				}},
			}}},
		}
		_, err := api.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, podsIndexer.Add(pod))
		return pod
	}

	a0 := makePod("npu-a-0", "npu-a", 3)
	_ = makePod("npu-a-1", "npu-a", 3)
	a2 := makePod("npu-a-2", "npu-a", 3)
	b0 := makePod("npu-b-0", "npu-b", 2)
	_ = makePod("npu-b-1", "npu-b", 2)

	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: a0, NodeNames: &nodeNames})
	require.NoError(t, err)
	require.NotNil(t, res.NodeNames)
	require.Len(t, *res.NodeNames, 1)
	chosen := (*res.NodeNames)[0]

	liveA0, err := api.CoreV1().Pods("default").Get(context.Background(), a0.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, podsIndexer.Update(liveA0.DeepCopy()))
	bindRes, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: a0.Name, PodNamespace: "default", PodUID: a0.UID, Node: chosen})
	require.NoError(t, err)
	require.Empty(t, bindRes.Error)
	boundA0 := liveA0.DeepCopy()
	boundA0.Spec.NodeName = chosen
	require.NoError(t, podsIndexer.Update(boundA0))
	s.onUpdatePod(liveA0, boundA0)

	// Gate third member and simulate restart.
	gatedA2 := a2.DeepCopy()
	gatedA2.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
	_, err = api.CoreV1().Pods("default").Update(context.Background(), gatedA2, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, podsIndexer.Update(gatedA2))

	view := s.topology.Load()
	s.onStoppedLeading()
	s.topology.Store(view)
	s.synced.Store(true)

	rivalRes, err := s.Filter(extenderv1.ExtenderArgs{Pod: b0, NodeNames: &nodeNames})
	require.NoError(t, err)
	assert.True(t, rivalRes.NodeNames == nil || len(*rivalRes.NodeNames) == 0,
		"rival Ascend950DT gang must not steal the rack held by a half-placed gang after restart")
	assert.True(t, s.topologyDomainLease.Owns(topologyGroupKey(a0)))
}

// TestGangClaimRestoreCountsGatedSiblingsBeforeSucceededPods verifies that
// when all pending members are gated, an older succeeded pod is not counted
// against slots still owned by those gated members.
func TestGangClaimRestoreCountsGatedSiblingsBeforeSucceededPods(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	c.place(a[0])

	for _, pod := range a[1:] {
		c.sync(pod.Name, func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
		})
	}
	stale := c.pod("a-old-succeeded", "a", 3, 1, 100)
	c.finish(stale.Name)

	simulateSchedulerRestart(c)
	c.s.allocLock.Lock()
	c.s.restoreTopologyGangClaims()
	c.s.allocLock.Unlock()

	group := topologyGroupKey(a[0])
	owned := c.s.topologyDomainLease.OwnedDomains(group)
	require.NotEmpty(t, owned, "bound gang with gated siblings must hold a Domain Lease after restart")
	assert.Equal(t, 2, c.s.topologyDomainLease.ForeignRemaining("other", owned[0]),
		"two gated siblings still need two slots; stale succeeded pod must not shrink remaining")
}

// TestGangClaimRestoreUnlimitedTierLastMemberDoesNotClaimCluster verifies that
// restoreTopologyGangClaims mirrors applyTopologyGangFilter and does not claim
// the cluster-wide MaxTier domain when only one member remains under an
// unlimited tier cap (both when the remaining member is gated and when it is
// pending).
func TestGangClaimRestoreUnlimitedTierLastMemberDoesNotClaimCluster(t *testing.T) {
	unlimited := func(p *corev1.Pod) {
		delete(p.Annotations, util.TopologyHighestTierAnnotationKey)
	}
	for _, gated := range []bool{true, false} {
		name := "ungated_sibling_pending_non_nil"
		if gated {
			name = "gated_sibling_pending_nil"
		}
		t.Run(name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			a0 := c.pod("a-0", "a", 2, 0, 100, unlimited)
			a1 := c.pod("a-1", "a", 2, 0, 100, unlimited)
			c.place(a0)
			if gated {
				c.sync(a1.Name, func(p *corev1.Pod) {
					p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
				})
			}

			simulateSchedulerRestart(c)
			c.s.allocLock.Lock()
			c.s.restoreTopologyGangClaims()
			c.s.allocLock.Unlock()

			assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a0)),
				"last remaining member with unlimited tier must not claim cluster-wide MaxTier domain")
		})
	}
}

// TestGangClaimRestoreDefersFallbackClaims verifies that normal pending
// restorations run before fallback holds, and that narrower fallback holds run
// before wider parent-domain holds, so a wider fallback claim cannot block an
// independent gang's rack claim while still preserving uncontested fallbacks.
func TestGangClaimRestoreDefersFallbackClaims(t *testing.T) {
	t.Run("normal_pending_gang_beats_wider_fallback", func(t *testing.T) {
		c := newGangCluster(t, cceTopologyNodes()[:4], 2)
		a := c.gang("a", 3, 2, 100)
		b := c.gang("b", 3, 1, 100)
		c.place(a[0], "node0")
		c.place(b[0], "node2")

		// Gate a[2] so a's normal restore fails and falls back to holdBound (tier-2).
		c.sync(a[2].Name, func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
		})
		simulateSchedulerRestart(c)

		// Gang b's normal rack restore must succeed before a's tier-2 fallback runs.
		assert.NotEmpty(t, c.filter(b[1]), "gang b must remain schedulable in its own rack after restart")
		assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(b[0])))
		c.place(b[1])
		c.place(b[2])
		assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(b[0])))
	})

	t.Run("uncontested_wider_fallback_still_preserved", func(t *testing.T) {
		c := newGangCluster(t, cceTopologyNodes()[:4], 2)
		a := c.gang("a", 3, 2, 100)
		rival := c.gang("r", 3, 1, 100)
		c.place(a[0], "node0")

		c.sync(a[2].Name, func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
		})
		simulateSchedulerRestart(c)

		assert.Empty(t, c.filter(rival[0]), "uncontested tier-2 fallback claim must still protect gang a")
		assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])))
	})

	t.Run("narrower_deferred_fallback_beats_wider_fallback", func(t *testing.T) {
		c := newGangCluster(t, cceTopologyNodes()[:4], 2)
		a := c.gang("a", 3, 2, 100)
		b := c.gang("b", 3, 1, 100)
		c.place(a[0], "node0")
		c.place(b[0], "node2")

		c.sync(a[2].Name, func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
		})
		c.sync(b[2].Name, func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "wait"}}
		})
		simulateSchedulerRestart(c)

		c.s.allocLock.Lock()
		c.s.restoreTopologyGangClaims()
		c.s.allocLock.Unlock()

		assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(b[0])),
			"tier-1 fallback gang must claim its rack before tier-2 fallback claims the parent domain")
		c.sync(b[2].Name, nil)
		c.place(b[1])
		c.place(b[2])
		assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(b[0])))
	})
}
