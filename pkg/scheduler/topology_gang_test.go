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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// gangFabric describes a three-node fabric: A and B share a switch in row-1,
// C sits alone in row-2, and all three share fabric-1. It is the smallest
// fabric that exercises every configured level.
func gangFabric() []*corev1.Node {
	fabric := [][4]string{
		{"gang-a", "switch-1", "row-1", "fabric-1"},
		{"gang-b", "switch-1", "row-1", "fabric-1"},
		{"gang-c", "switch-2", "row-2", "fabric-1"},
	}
	nodes := make([]*corev1.Node, 0, len(fabric))
	for _, entry := range fabric {
		nodes = append(nodes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: entry[0],
			Labels: map[string]string{
				"test-tier-1": entry[1],
				"test-tier-2": entry[2],
				"test-tier-3": entry[3],
			},
		}})
	}
	return nodes
}

// gangFabricRenamedSwitch returns gangFabric with fromSwitch renamed to
// toSwitch while keeping the same node membership.
func gangFabricRenamedSwitch(fromSwitch, toSwitch string) []*corev1.Node {
	nodes := gangFabric()
	for _, node := range nodes {
		if node.Labels["test-tier-1"] == fromSwitch {
			node.Labels["test-tier-1"] = toSwitch
		}
	}
	return nodes
}

// gangNodeFit is shorthand for the two properties returned by the per-node
// simulation: the members that fit alone and the number that fit together.
func gangNodeFit(admits []int, capacity int) topologyGangNodeFit {
	return topologyGangNodeFit{admits: admits, capacity: capacity}
}

// TestTopologyGangSize checks the annotation parser and its fixed safety bound.
func TestTopologyGangSize(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want int
	}{
		{name: "unset keeps incremental behavior", raw: "", want: 1},
		{name: "trimmed valid size", raw: " 8 ", want: 8},
		{name: "maximum is accepted", raw: "1024", want: 1024},
		{name: "above maximum is rejected", raw: "1025", want: 1},
		{name: "zero is rejected", raw: "0", want: 1},
		{name: "negative is rejected", raw: "-1", want: 1},
		{name: "non-numeric is rejected", raw: "abc", want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := topologyPod(map[string]string{util.TopologyGangSizeAnnotationKey: tt.raw}, nil)
			assert.Equal(t, tt.want, topologyGangSize(pod))
		})
	}
	assert.Equal(t, 1, topologyGangSize(nil))
}

// TestTopologyGangFilterFailsClosedOnUnknownPlacedNode verifies that a gang
// already anchored outside the described fabric cannot claim a domain fit.
func TestTopologyGangFilterFailsClosedOnUnknownPlacedNode(t *testing.T) {
	unlabeled := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-unlabeled"}}
	scheduler := topologyTestScheduler(t, append(cceTopologyNodes(), unlabeled))
	task := topologyPod(nil, nil)
	sibling := topologyPod(nil, nil)
	sibling.Name = "topology-sibling"
	sibling.UID = "topology-sibling-uid"
	plan := &topologyPlan{
		view:          scheduler.topologySnapshot(),
		group:         "default/job-name/train",
		mode:          util.TopologyModeHard,
		highest:       1,
		gangSize:      3,
		placedMembers: 1,
		placed:        []string{"node-unlabeled"},
		pending:       []*corev1.Pod{sibling},
	}
	nodes := candidateNodes("node0", "node1", "node-unlabeled")
	failedNodes := map[string]string{}

	scheduler.applyTopologyGangFilter(plan, task, nil, &nodes, failedNodes, false, false)

	assert.Empty(t, nodes)
	assert.Len(t, failedNodes, 3)
	for node := range candidateNodes("node0", "node1", "node-unlabeled") {
		assert.Equal(t, 1, common.ParseReason(failedNodes[node])[common.GangTopologyNotFit])
	}
}

// TestTopologyGangFeasibleNodes covers the domain arithmetic of the
// all-or-nothing check independently of device scoring.
func TestTopologyGangFeasibleNodes(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	candidates := candidateNodes("gang-a", "gang-b", "gang-c")

	t.Run("two separate ToRs cannot hold a gang of two", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0}, 1),
			"gang-b": gangNodeFit(nil, 0),
			"gang-c": gangNodeFit([]int{1}, 1),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil, nil)
		assert.Empty(t, feasible, "each tier 1 domain only has room for one member")
	})

	t.Run("only the ToR with a complete assignment can hold the gang", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0}, 1),
			"gang-b": gangNodeFit([]int{0, 1}, 2),
			"gang-c": gangNodeFit([]int{0}, 1),
		}
		feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil, nil)
		assert.Contains(t, feasible, "gang-a")
		assert.Contains(t, feasible, "gang-b")
		assert.NotContains(t, feasible, "gang-c")
		assert.Len(t, domains, 2, "gang-b and switch-1 both fit the gang")
	})

	t.Run("a pinned member cannot be displaced from its anchor", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0, 1}, 1),
			"gang-b": gangNodeFit([]int{0}, 1),
			"gang-c": gangNodeFit(nil, 0),
		}
		feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil, nil)
		assert.Equal(t, map[string]struct{}{"gang-b": {}}, feasible,
			"only the anchor that leaves member 1 a node can be feasible")
		assert.Len(t, domains, 1)
	})

	t.Run("a member counted on two nodes cannot satisfy the gang", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0}, 1),
			"gang-b": gangNodeFit([]int{0}, 1),
			"gang-c": gangNodeFit(nil, 0),
		}
		feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil, nil)
		assert.Empty(t, feasible, "member 0 cannot stand in for member 1 on both nodes")
		assert.Empty(t, domains)
	})

	t.Run("a node that can only host a sibling is not a candidate", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0}, 1),
			"gang-b": gangNodeFit([]int{1}, 1),
			"gang-c": gangNodeFit(nil, 0),
		}
		feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil, nil)
		assert.Equal(t, map[string]struct{}{"gang-a": {}}, feasible)
		assert.Len(t, domains, 1)
	})

	t.Run("a middle tier domain can satisfy the gang on its own", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit(nil, 0),
			"gang-b": gangNodeFit(nil, 0),
			"gang-c": gangNodeFit([]int{0, 1}, 2),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 2, 2, nil, nil)
		assert.Equal(t, map[string]struct{}{"gang-c": {}}, feasible)
	})

	t.Run("the cluster tier admits every node", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0, 1}, 2),
			"gang-b": gangNodeFit([]int{0, 1}, 2),
			"gang-c": gangNodeFit([]int{0, 1}, 2),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 3, 2, nil, nil)
		assert.Len(t, feasible, 3)
	})

	t.Run("a placed member pins the gang to its domain", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit(nil, 0),
			"gang-b": gangNodeFit([]int{0}, 1),
			"gang-c": gangNodeFit([]int{0}, 1),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, []string{"gang-a"}, 1, 1, nil, nil)
		assert.Equal(t, map[string]struct{}{"gang-b": {}}, feasible)
	})

	t.Run("no domain under the cap can hold the last member", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit(nil, 0),
			"gang-b": gangNodeFit(nil, 0),
			"gang-c": gangNodeFit([]int{0}, 1),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, []string{"gang-a"}, 2, 1, nil, nil)
		assert.Empty(t, feasible, "gang-c is in another rack and the cap is rack level")
	})

	t.Run("a wider cap lets the last member leave the rack", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit(nil, 0),
			"gang-b": gangNodeFit(nil, 0),
			"gang-c": gangNodeFit([]int{0}, 1),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, []string{"gang-a"}, 3, 1, nil, nil)
		assert.Equal(t, map[string]struct{}{"gang-c": {}}, feasible)
	})

	t.Run("pinning a member consumes a shared slot", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0, 1}, 1),
			"gang-b": gangNodeFit(nil, 0),
			"gang-c": gangNodeFit(nil, 0),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidateNodes("gang-a"), assignments, nil, 1, 2, nil, nil)
		assert.Empty(t, feasible, "the node admits both members alone but has only one shared slot")
	})

	t.Run("pinning a member does not consume an extra shared slot", func(t *testing.T) {
		assignments := map[string]topologyGangNodeFit{
			"gang-a": gangNodeFit([]int{0, 1}, 2),
			"gang-b": gangNodeFit(nil, 0),
			"gang-c": gangNodeFit(nil, 0),
		}
		feasible, _ := topologyGangFeasibleNodes(tree, candidateNodes("gang-a"), assignments, nil, 1, 2, nil, nil)
		assert.Equal(t, map[string]struct{}{"gang-a": {}}, feasible,
			"the pinned member occupies one of the node's two shared slots, not two")
	})
}

// TestTopologyGangDomainCanAssignSearchesAfterRejectedFit verifies that the
// matcher tries another partition when device verification rejects the fast
// capacity match.
func TestTopologyGangDomainCanAssignSearchesAfterRejectedFit(t *testing.T) {
	nodes := []string{"node-a", "node-b"}
	fits := map[string]topologyGangDomainFit{
		"node-a": {admits: []bool{true, true, true}, capacity: 2},
		"node-b": {admits: []bool{true, true, true}, capacity: 2},
	}
	verify := func(nodeID string, members []int) bool {
		if nodeID != "node-a" {
			return true
		}
		return !slices.Contains(members, 2)
	}

	assigned, ok := topologyGangDomainCanAssign(nodes, fits, "node-a", 3, verify)
	require.True(t, ok)
	assert.Equal(t, []int{0, 1}, assigned["node-a"])
	assert.Equal(t, []int{2}, assigned["node-b"])
}

// TestTopologyGangDomainCanAssignSearchesWhenCapacityIsTooLow covers the
// review case of 80,20,20,20,20 on two 100-core nodes. The greedy shared-node
// simulation admits only two members per node (80+20), so the fast capacity
// matcher rejects the domain even though 80+20 on one node and 20+20+20 on the
// other is a valid partition. The verified search must find it.
func TestTopologyGangDomainCanAssignSearchesWhenCapacityIsTooLow(t *testing.T) {
	nodes := []string{"node-a", "node-b"}
	fits := map[string]topologyGangDomainFit{
		"node-a": {admits: []bool{true, true, true, true, true}, capacity: 2},
		"node-b": {admits: []bool{true, true, true, true, true}, capacity: 2},
	}
	verify := func(_ string, members []int) bool {
		used := 0
		for _, member := range members {
			if member == 0 {
				used += 80
				continue
			}
			used += 20
		}
		return used <= 100
	}

	assigned, ok := topologyGangDomainCanAssign(nodes, fits, "", 5, verify)
	require.True(t, ok)
	require.Len(t, assigned, 2)

	total := 0
	for nodeID, members := range assigned {
		total += len(members)
		assert.True(t, verify(nodeID, members), "node %s exceeds its 100 cores: %v", nodeID, members)
	}
	assert.Equal(t, 5, total)
}

// TestTopologyGangMemoizedVerifierCanonicalizesMemberOrder covers an
// order-sensitive device allocator: reaching the same member set in another
// search order must verify the set in member-index order and reuse that result.
func TestTopologyGangMemoizedVerifierCanonicalizesMemberOrder(t *testing.T) {
	calls := 0
	verify := topologyGangMemoizedVerifier(func(nodeID string, members []int) bool {
		calls++
		assert.Equal(t, "node-a", nodeID)
		assert.Equal(t, []int{0, 1, 2}, members)
		return true
	}, nil)

	require.True(t, verify("node-a", []int{2, 0, 1}))
	require.True(t, verify("node-a", []int{1, 2, 0}))
	assert.Equal(t, 1, calls, "the cached result should be reused independent of arrival order")
}

// TestTopologyGangSearchBudgetSharedAndFailsClosed verifies that consecutive
// searches charged to one budget do not reset it, and that an exhausted budget
// rejects the search before another device verification runs.
func TestTopologyGangSearchBudgetSharedAndFailsClosed(t *testing.T) {
	nodes := []string{"node-a"}
	fits := map[string]topologyGangDomainFit{
		"node-a": {admits: []bool{true, true}, capacity: 1},
	}
	verifyCalls := 0
	verify := func(_ string, _ []int) bool {
		verifyCalls++
		return false
	}
	budget := &topologyGangSearchBudget{attempts: maxTopologyGangSearchStates - 1}

	_, ok := topologyGangDomainCanAssignWithin(nodes, fits, "", 2, budget, verify)
	require.False(t, ok)
	assert.Equal(t, 1, verifyCalls)
	assert.Equal(t, maxTopologyGangSearchStates, budget.attempts)

	_, ok = topologyGangDomainCanAssignWithin(nodes, fits, "", 2, budget, verify)
	require.False(t, ok)
	assert.Equal(t, 1, verifyCalls, "an exhausted shared budget must fail closed before verification")
	assert.Equal(t, maxTopologyGangSearchStates+1, budget.attempts)
}

// TestTopologyGangNeedsDistinctNodes checks that the capacity simulation knows
// when a hostname anti-affinity term makes one Pod per node the limit.
func TestTopologyGangNeedsDistinctNodes(t *testing.T) {
	affinity := func(selectorLabels map[string]string) *corev1.Pod {
		pod := topologyPod(nil, map[string]string{"job": "train"})
		pod.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:   corev1.LabelHostname,
				LabelSelector: &metav1.LabelSelector{MatchLabels: selectorLabels},
			}},
		}}
		return pod
	}

	assert.True(t, topologyGangNeedsDistinctNodes(affinity(map[string]string{"job": "train"})))
	assert.False(t, topologyGangNeedsDistinctNodes(affinity(map[string]string{"job": "other"})))
	assert.False(t, topologyGangNeedsDistinctNodes(topologyPod(nil, nil)))
}

// TestTopologyGangAntiAffinityNamespaceScope verifies Namespaces /
// NamespaceSelector gating so a term aimed at another namespace does not
// separate same-namespace siblings.
func TestTopologyGangAntiAffinityNamespaceScope(t *testing.T) {
	s := &Scheduler{}
	makePod := func(ns string, labels map[string]string, namespaces []string, nsSelector *metav1.LabelSelector) *corev1.Pod {
		pod := topologyPod(nil, labels)
		pod.Namespace = ns
		pod.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:       corev1.LabelHostname,
				Namespaces:        namespaces,
				NamespaceSelector: nsSelector,
				LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"job": "train"}},
			}},
		}}
		return pod
	}
	a := makePod("train", map[string]string{"job": "train"}, nil, nil)
	b := makePod("train", map[string]string{"job": "train"}, nil, nil)
	assert.True(t, s.topologyGangAntiAffinityConflicts(a, b), "default scope is the pod namespace")

	otherNS := makePod("train", map[string]string{"job": "train"}, []string{"other"}, nil)
	sameNS := makePod("train", map[string]string{"job": "train"}, nil, nil)
	assert.False(t, s.topologyGangAntiAffinityMatches(otherNS, sameNS),
		"a term scoped to another namespace must not match train siblings")

	allNS := makePod("train", map[string]string{"job": "train"}, nil, &metav1.LabelSelector{})
	assert.True(t, s.topologyGangAntiAffinityMatches(allNS, sameNS),
		"an empty NamespaceSelector matches every namespace")
}

// TestTopologyGangRelatedDomainsIncludesAncestors verifies Domain Lease
// conflict scope spans parent and child domains that share nodes.
func TestTopologyGangRelatedDomainsIncludesAncestors(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	child := tree.Chain("gang-a")[0].String()
	parent := tree.Chain("gang-a")[1].String()
	related := topologyGangRelatedDomains(tree, child)
	assert.Contains(t, related, child)
	assert.Contains(t, related, parent)
	assert.False(t, topologyGangDomainsOverlap(tree, child, tree.Chain("gang-c")[0].String()))
	assert.True(t, topologyGangForeignRelatedBlocks(tree, parent, map[string]int{child: 1}))
}

// TestTopologyGangFeasibleNodesRetainsDomainAnchors ensures a domain keeps only
// anchors that passed that domain's own pinned check.
func TestTopologyGangFeasibleNodesRetainsDomainAnchors(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	candidates := candidateNodes("gang-a", "gang-b")
	// Member 0 fits on both nodes; member 1 fits only on gang-b with capacity 1.
	// Pinning member 0 to gang-a leaves gang-b for member 1. Pinning member 0
	// to gang-b leaves member 1 nowhere, so only gang-a is a verified anchor.
	assignments := map[string]topologyGangNodeFit{
		"gang-a": gangNodeFit([]int{0}, 1),
		"gang-b": gangNodeFit([]int{0, 1}, 1),
	}
	feasible, domainAnchors := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil, nil)
	parent := tree.Chain("gang-a")[1].String()
	assert.Equal(t, map[string]struct{}{"gang-a": {}}, feasible)
	assert.Equal(t, []string{"gang-a"}, domainAnchors[parent])
	assert.NotContains(t, domainAnchors[parent], "gang-b")
}

const gangTestDeviceType = "gang-test"

var gangTestResourceName corev1.ResourceName = gangTestDeviceType + "/cores"

type gangTestDevice struct{}

func (m *gangTestDevice) CommonWord() string { return gangTestDeviceType }

func (m *gangTestDevice) MutateAdmission(_ *corev1.Container, _ *corev1.Pod) (bool, error) {
	return false, nil
}

func (m *gangTestDevice) CheckHealth(_ string, _ *corev1.Node) (bool, bool) { return true, true }

func (m *gangTestDevice) NodeCleanUp(_ string) error { return nil }

func (m *gangTestDevice) GetResourceNames() device.ResourceNames { return device.ResourceNames{} }

func (m *gangTestDevice) GetNodeDevices(_ corev1.Node) ([]*device.DeviceInfo, error) {
	return nil, nil
}

func (m *gangTestDevice) LockNode(_ *corev1.Node, _ *corev1.Pod) error { return nil }

func (m *gangTestDevice) ReleaseNodeLock(_ *corev1.Node, _ *corev1.Pod) error { return nil }

func (m *gangTestDevice) GenerateResourceRequests(ctr *corev1.Container) (device.ContainerDeviceRequest, error) {
	cores := ctr.Resources.Limits[gangTestResourceName]
	if cores.IsZero() {
		return device.ContainerDeviceRequest{}, nil
	}
	return device.ContainerDeviceRequest{Nums: 1, Type: gangTestDeviceType, Coresreq: cores.Value()}, nil
}

func (m *gangTestDevice) PatchAnnotations(_ *corev1.Pod, _ *map[string]string, _ device.PodDevices) map[string]string {
	return nil
}

func (m *gangTestDevice) ScoreNode(_ *corev1.Node, _ device.PodSingleDevice, _ []*device.DeviceUsage, _ string) float32 {
	return 0
}

func (m *gangTestDevice) AddResourceUsage(_ *corev1.Pod, usage *device.DeviceUsage, allocated *device.ContainerDevice) error {
	usage.Used++
	usage.Usedcores += allocated.Usedcores
	return nil
}

func (m *gangTestDevice) Fit(devices []*device.DeviceUsage, request device.ContainerDeviceRequest, _ *corev1.Pod, _ *device.NodeInfo, _ *device.PodDevices) (bool, map[string]device.ContainerDevices, string) {
	for _, usage := range devices {
		if usage.Health && usage.Totalcore-usage.Usedcores >= request.Coresreq {
			return true, map[string]device.ContainerDevices{
				gangTestDeviceType: {{UUID: usage.ID, Type: usage.Type, Usedcores: request.Coresreq}},
			}, ""
		}
	}
	return false, nil, "not enough gang-test cores"
}

func gangTestPod(name string, cores int64) *corev1.Pod {
	pod := topologyPod(nil, map[string]string{"job-name": "train"})
	pod.Name = name
	pod.UID = types.UID(name)
	pod.Spec.Containers = []corev1.Container{{
		Name: "worker",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{gangTestResourceName: *resource.NewQuantity(cores, resource.DecimalSI)},
		},
	}}
	return pod
}

// TestTopologyGangMembersWaitsForAllMembers verifies hard mode does not stand
// in for unknown siblings with the current Pod's request.
func TestTopologyGangMembersWaitsForAllMembers(t *testing.T) {
	task := gangTestPod("train-0", 40)
	scheduler := NewScheduler()
	resourceReqs, err := device.Resourcereqs(task)
	require.NoError(t, err)

	members, err := scheduler.topologyGangMembers(task, resourceReqs, nil, 2)
	var waiting *topologyGangWaitingError
	require.ErrorAs(t, err, &waiting)
	assert.Equal(t, 1, waiting.have)
	assert.Equal(t, 2, waiting.need)
	assert.Nil(t, members)
}

// TestTopologyGangMembersUseEachPodsRequest verifies that every gang member
// keeps its own device request instead of inheriting the first Pod's.
func TestTopologyGangMembersUseEachPodsRequest(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })
	device.DevicesMap = map[string]device.Devices{gangTestDeviceType: &gangTestDevice{}}

	task := gangTestPod("train-0", 40)
	sibling := gangTestPod("train-1", 80)
	resourceReqs, err := device.Resourcereqs(task)
	require.NoError(t, err)

	scheduler := NewScheduler()
	members, err := scheduler.topologyGangMembers(task, resourceReqs, []*corev1.Pod{sibling}, 2)
	require.NoError(t, err)
	require.Len(t, members, 2)
	assert.Equal(t, int64(40), members[0].resourceReqs[0][gangTestDeviceType].Coresreq)
	assert.Equal(t, int64(80), members[1].resourceReqs[0][gangTestDeviceType].Coresreq)
}

// TestTopologyGangFilterRejectsDuplicateAssignments is the regression test for
// summing per-node capacities. Both tier 1 nodes can host the 40-core current
// Pod but neither can host the 120-core sibling. The filter must not count the
// current Pod on both nodes and admit a gang that can never become Ready.
func TestTopologyGangFilterRejectsDuplicateAssignments(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })
	device.DevicesMap = map[string]device.Devices{gangTestDeviceType: &gangTestDevice{}}

	scheduler := topologyTestScheduler(t, cceTopologyNodes())
	task := gangTestPod("train-0", 40)
	task.Annotations = map[string]string{
		util.TopologyModeAnnotationKey:        util.TopologyModeHard,
		util.TopologyHighestTierAnnotationKey: "1",
	}
	resourceReqs, err := device.Resourcereqs(task)
	require.NoError(t, err)

	nodes := make(map[string]*NodeUsage, 2)
	for _, nodeName := range []string{"node0", "node1"} {
		nodes[nodeName] = buildNodeUsage(&device.NodeInfo{
			ID:   nodeName,
			Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}},
			Devices: map[string][]device.DeviceInfo{
				gangTestDeviceType: {{
					ID: nodeName + "-dev-0", Index: 0, Count: 1, Devcore: 100,
					Type: gangTestDeviceType, Health: true,
				}},
			},
		}, task)
	}
	failedNodes := map[string]string{}
	plan := &topologyPlan{
		view:     scheduler.topologySnapshot(),
		group:    "default/job-name/train",
		mode:     util.TopologyModeHard,
		highest:  1,
		gangSize: 2,
		pending:  []*corev1.Pod{gangTestPod("train-1", 120)},
	}

	err = scheduler.applyTopologyGangFilter(plan, task, resourceReqs, &nodes, failedNodes, false, false)
	require.NoError(t, err)

	assert.Empty(t, nodes)
	assert.Len(t, failedNodes, 2)
	for _, nodeName := range []string{"node0", "node1"} {
		assert.Equal(t, 1, common.ParseReason(failedNodes[nodeName])[common.GangTopologyNotFit])
	}
}

// TestTopologyGangFilterWaitsWhenMembersAreMissing verifies that a hard gang
// whose siblings are not cached yet stays retryable: candidates and failedNodes
// are left untouched, and the error tells kube-scheduler to back off.
func TestTopologyGangFilterWaitsWhenMembersAreMissing(t *testing.T) {
	scheduler := topologyTestScheduler(t, cceTopologyNodes())
	task := topologyPod(nil, map[string]string{"job-name": "train"})
	plan := &topologyPlan{
		view:     scheduler.topologySnapshot(),
		group:    "default/job-name/train",
		mode:     util.TopologyModeHard,
		highest:  1,
		gangSize: 2,
	}
	nodes := candidateNodes("node0", "node1")
	failedNodes := map[string]string{}

	err := scheduler.applyTopologyGangFilter(plan, task, nil, &nodes, failedNodes, true, true)

	var waiting *topologyGangWaitingError
	require.ErrorAs(t, err, &waiting)
	assert.Equal(t, 1, waiting.have)
	assert.Equal(t, 2, waiting.need)
	assert.Empty(t, failedNodes)
	assert.Len(t, nodes, 2)
	assert.Contains(t, nodes, "node0")
	assert.Contains(t, nodes, "node1")
}

// TestTopologyGangFilterRejectsInvalidSibling verifies that a sibling whose
// scoring weights cannot be read is still a hard rejection. Only a short
// member list is retryable.
func TestTopologyGangFilterRejectsInvalidSibling(t *testing.T) {
	scheduler := topologyTestScheduler(t, cceTopologyNodes())
	task := topologyPod(nil, map[string]string{"job-name": "train"})
	sibling := topologyPod(map[string]string{
		util.DeviceScoringWeightsAnnotationKey: "slot=1,core=-1,memory=3",
	}, map[string]string{"job-name": "train"})
	sibling.Name = "topology-sibling"
	sibling.UID = "topology-sibling-uid"
	plan := &topologyPlan{
		view:     scheduler.topologySnapshot(),
		group:    "default/job-name/train",
		mode:     util.TopologyModeHard,
		highest:  1,
		gangSize: 2,
		pending:  []*corev1.Pod{sibling},
	}
	nodes := candidateNodes("node0", "node1")
	failedNodes := map[string]string{}

	err := scheduler.applyTopologyGangFilter(plan, task, nil, &nodes, failedNodes, false, false)

	require.NoError(t, err)
	assert.Empty(t, nodes)
	assert.Len(t, failedNodes, 2)
	for _, nodeName := range []string{"node0", "node1"} {
		assert.Equal(t, 1, common.ParseReason(failedNodes[nodeName])[common.GangTopologyNotFit])
	}
}

func TestTopologyGangRemapDomainUsesSortedKeys(t *testing.T) {
	index := map[string][]string{
		"tier1/b": {"n1"},
		"tier0/a": {"n1"},
	}
	got := topologyGangRemapDomain(index, []string{"n1"})
	assert.Equal(t, "tier0/a", got)
	assert.Equal(t, got, topologyGangRemapDomain(index, []string{"n1"}))
}

func TestTopologyGangNodeSetFitsRejectsInsufficientCPU(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"),
		}},
	}
	usage := &NodeUsage{Node: node}
	cpuPod := func(name string) *corev1.Pod {
		pod := topologyPod(nil, nil)
		pod.Name = name
		pod.UID = types.UID(name)
		pod.Spec.Containers = []corev1.Container{{
			Name: "c",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("100m"),
			}},
		}}
		return pod
	}
	members := []topologyGangMember{{pod: cpuPod("a")}, {pod: cpuPod("b")}}
	scheduler := NewScheduler()
	assert.True(t, scheduler.topologyGangNodeSetFits("n1", usage, members, []int{0}, nil))
	assert.False(t, scheduler.topologyGangNodeSetFits("n1", usage, members, []int{0, 1}, nil))
}

func TestApplyRemoteFleetCarriesUsageOntoMatchingCard(t *testing.T) {
	usage := &NodeUsage{Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
		{Device: &device.DeviceUsage{ID: "gpu-a/GPU-a", Type: "RemoteGPU", Totalmem: 80000}},
		{Device: &device.DeviceUsage{ID: "local-0", Type: "NVIDIA"}},
	}}}
	fleet := map[string]remoteFleetUse{}
	recordRemoteFleet(fleet, &corev1.Pod{}, device.PodDevices{
		"RemoteGPU": {[]device.ContainerDevice{{UUID: "gpu-a/GPU-a", Type: "RemoteGPU", Usedmem: 40000, Usedcores: 50}}},
	})
	applyRemoteFleet(usage, fleet)
	assert.Equal(t, int64(40000), usage.Devices.DeviceLists[0].Device.Usedmem)
	assert.Equal(t, int64(50), usage.Devices.DeviceLists[0].Device.Usedcores)
	assert.Equal(t, int64(1), usage.Devices.DeviceLists[0].Device.Used)
	assert.Equal(t, int64(0), usage.Devices.DeviceLists[1].Device.Usedmem)
}

// TestTopologyGangSearchNodesIncludesNominatedReservations ensures expanded
// sibling nodes count devices held for a higher-priority nominated Pod, matching
// the live Filter candidate snapshot.
func TestTopologyGangSearchNodesIncludesNominatedReservations(t *testing.T) {
	oldDevicesMap := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = oldDevicesMap })
	device.DevicesMap = map[string]device.Devices{gangTestDeviceType: &gangTestDevice{}}

	fabric := gangFabric()
	scheduler := topologyTestScheduler(t, fabric)
	for _, node := range fabric {
		scheduler.addNode(node.Name, &device.NodeInfo{
			ID:   node.Name,
			Node: node,
			Devices: map[string][]device.DeviceInfo{
				gangTestDeviceType: {{
					ID: node.Name + "-dev", Index: 0, Count: 1, Devcore: 100,
					Type: gangTestDeviceType, Health: true,
				}},
			},
		})
	}

	prioHigh := int32(100)
	prioLow := int32(10)
	high := gangTestPod("high", 60)
	high.Spec.Priority = &prioHigh
	high.Status.NominatedNodeName = "gang-b"
	task := gangTestPod("task", 40)
	task.Spec.Priority = &prioLow

	scheduler.podLister = newTestPodLister(t, high, task)
	scheduler.preemptionPlans = map[types.UID]*preemptionPlan{
		high.UID: {
			pod: high,
			at:  time.Now(),
			nodes: map[string]plannedDevices{
				"gang-b": {devices: device.PodDevices{
					gangTestDeviceType: {{{UUID: "gang-b-dev", Type: gangTestDeviceType, Usedcores: 60}}},
				}},
			},
		},
	}

	anchor := scheduler.GetNodes([]string{"gang-a"})["gang-a"]
	require.NotNil(t, anchor)
	candidates := map[string]*NodeUsage{"gang-a": buildNodeUsage(anchor, task)}
	out := scheduler.topologyGangSearchNodes(&topologyPlan{view: scheduler.topologySnapshot()}, task, candidates, 1)

	require.Contains(t, out, "gang-b")
	usage := out["gang-b"].Devices.DeviceLists[0].Device
	assert.Equal(t, int64(1), usage.Used)
	assert.Equal(t, int64(60), usage.Usedcores)
}

func TestTopologyGangNativeFitsInitBeforeSidecar(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	cpu := func(n string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(n)}}
	}
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{
			{Name: "init", Resources: cpu("4")},
			{Name: "sidecar", RestartPolicy: &always, Resources: cpu("4")},
		},
		Containers: []corev1.Container{{Name: "app", Resources: cpu("1")}},
	}}
	node := &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5")}}}
	fit := (&Scheduler{}).topologyGangNodeAssignment("node", &NodeUsage{Node: node}, []topologyGangMember{{pod: pod}}, nil)
	require.Equal(t, 1, fit.capacity, "init exits before the sidecar starts, so peak CPU is five")
	pod.Spec.InitContainers[0], pod.Spec.InitContainers[1] = pod.Spec.InitContainers[1], pod.Spec.InitContainers[0]
	fit = (&Scheduler{}).topologyGangNodeAssignment("node", &NodeUsage{Node: node}, []topologyGangMember{{pod: pod}}, nil)
	require.Equal(t, 0, fit.capacity, "the sidecar stays running during a later init")
}

func TestTopologyGangPendingDownsize(t *testing.T) {
	cpu := func(value string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(value)}
	}
	node := makeNodeWithLabels("n1", nil)
	node.Status.Allocatable = cpu("4")
	usage := &NodeUsage{Node: node}
	resident := &corev1.Pod{
		Spec:   corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "worker", Resources: corev1.ResourceRequirements{Requests: cpu("1")}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "worker", AllocatedResources: cpu("3")}}},
	}
	sibling := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: cpu("2")}}}}}
	members := []topologyGangMember{{pod: sibling}}
	placed := []*corev1.Pod{resident}
	s := NewScheduler()
	for _, tc := range []struct {
		allocated string
		fits      bool
	}{{"3", false}, {"1", true}} {
		resident.Status.ContainerStatuses[0].AllocatedResources = cpu(tc.allocated)
		fit := s.topologyGangNodeAssignment(node.Name, usage, members, placed)
		assert.Equal(t, tc.fits, len(fit.admits) == 1, "allocated CPU %s", tc.allocated)
		assert.Equal(t, tc.fits, s.topologyGangNodeSetFits(node.Name, usage, members, []int{0}, placed), "allocated CPU %s", tc.allocated)
	}
}
