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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Project-HAMi/HAMi/pkg/util"
)

// TestTopologyDomainLeaseDualGangRace covers the dual-gang case: the first
// gang that fits a domain claims it, and a second gang cannot steal the same
// slots until the first Release.
func TestTopologyDomainLeaseDualGangRace(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	domain := "tier1/switch-1"

	require.True(t, store.TryClaim(domain, "gang-a", 2, nil, nil))
	assert.Equal(t, 2, store.ForeignRemaining("gang-b", domain))
	assert.Equal(t, 0, store.ForeignRemaining("gang-a", domain))
	assert.Equal(t, map[string]int{domain: 2}, store.ReservedByDomain("gang-b"))
	assert.Empty(t, store.ReservedByDomain("gang-a"))

	require.False(t, store.TryClaim(domain, "gang-b", 2, nil, nil),
		"a second gang must not claim a live foreign domain")

	require.True(t, store.TryClaim(domain, "gang-a", 1, nil, nil),
		"the owning gang may refresh its absolute remaining demand")
	assert.Equal(t, 1, store.ForeignRemaining("gang-b", domain))

	store.Confirm("gang-a")
	assert.Equal(t, 1, store.ForeignRemaining("gang-b", domain),
		"Confirm must not decrement remaining; Filter owns the absolute count")

	store.Release("gang-a")
	require.True(t, store.TryClaim(domain, "gang-b", 2, nil, nil),
		"after release the domain is free for another gang")
}

// TestTopologyDomainLeaseClaimOneDomain verifies Filter keeps a single domain
// claim and releases unused peer domains for other gangs.
func TestTopologyDomainLeaseClaimOneDomain(t *testing.T) {
	scheduler := NewScheduler()
	scheduler.topologyDomainLease = newTopologyDomainLeaseStore(time.Minute)

	claimed := scheduler.claimFittingGangDomains(nil, "gang-a", 2, []string{"tier1/b", "tier1/a"})
	require.Equal(t, []string{"tier1/a"}, claimed, "claims must be deterministic and singular")
	assert.Equal(t, []string{"tier1/a"}, scheduler.topologyDomainLease.OwnedDomains("gang-a"))
	assert.Equal(t, 0, scheduler.topologyDomainLease.ForeignRemaining("gang-b", "tier1/b"),
		"unused peer domains must stay free")
	assert.Equal(t, 2, scheduler.topologyDomainLease.ForeignRemaining("gang-b", "tier1/a"))

	require.True(t, scheduler.topologyDomainLease.TryClaim("tier1/b", "gang-b", 2, nil, nil))
}

// TestTopologyDomainLeaseRejectsRelatedForeignClaim covers ancestor/descendant
// conflict: a claim on a child domain blocks a parent-domain claim.
func TestTopologyDomainLeaseRejectsRelatedForeignClaim(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier0/gang-a", "gang-x", 1, nil, nil))
	require.False(t, store.TryClaim("tier1/switch-1", "gang-y", 3, []string{"tier1/switch-1", "tier0/gang-a", "tier0/gang-b"}, nil),
		"a parent domain must not claim over a live child reservation")
	require.True(t, store.TryClaim("tier0/gang-b", "gang-y", 1, []string{"tier0/gang-b"}, nil),
		"a disjoint sibling domain remains claimable")
}

// TestTopologyDomainLeaseReleaseUnconfirmedKeepsSticky covers Bind failure
// cleanup: only unconfirmed claims are dropped.
func TestTopologyDomainLeaseReleaseUnconfirmedKeepsSticky(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier1/a", "gang-a", 2, nil, nil))
	store.Confirm("gang-a")
	require.True(t, store.TryClaim("tier1/b", "gang-a", 1, nil, nil))

	store.ReleaseUnconfirmed("gang-a")
	assert.Equal(t, []string{"tier1/a"}, store.OwnedDomains("gang-a"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-b", "tier1/a"))
	assert.Equal(t, 0, store.ForeignRemaining("gang-b", "tier1/b"))
}

// TestTopologyGangHasOutstandingAdmission keeps shared unconfirmed claims
// while another Filter-reserved sibling can still bind or Confirm.
func TestTopologyGangHasOutstandingAdmission(t *testing.T) {
	scheduler := NewScheduler()
	task := topologyPod(map[string]string{util.TopologyGangSizeAnnotationKey: "2"}, map[string]string{"job-name": "train"})
	sibling := topologyPod(map[string]string{util.TopologyGangSizeAnnotationKey: "2"}, map[string]string{"job-name": "train"})
	sibling.Name = "sibling"
	sibling.UID = "sibling-uid"
	require.True(t, scheduler.podManager.AddPod(sibling, "node0", nil))

	group := topologyGroupKey(task)
	assert.True(t, scheduler.topologyGangHasOutstandingAdmission(task, group))

	bound := sibling.DeepCopy()
	bound.Spec.NodeName = "node0"
	scheduler.podManager.AddPod(bound, "node0", nil)
	assert.True(t, scheduler.topologyGangHasOutstandingAdmission(task, group),
		"a bound sibling still in podManager must keep the claim until Confirm")

	scheduler.podManager.TakeAndDeletePod(bound)
	assert.False(t, scheduler.topologyGangHasOutstandingAdmission(task, group))
}

// TestTopologyHardGangLease gates Domain Lease on hard mode only.
func TestTopologyHardGangLease(t *testing.T) {
	hard := topologyPod(map[string]string{
		util.TopologyModeAnnotationKey:        util.TopologyModeHard,
		util.TopologyHighestTierAnnotationKey: "1",
		util.TopologyGangSizeAnnotationKey:    "2",
	}, map[string]string{"job-name": "train"})
	group, size, ok := topologyHardGangLease(hard)
	assert.True(t, ok)
	assert.Equal(t, 2, size)
	assert.Equal(t, topologyGroupKey(hard), group)

	soft := topologyPod(map[string]string{
		util.TopologyModeAnnotationKey:        util.TopologyModeSoft,
		util.TopologyHighestTierAnnotationKey: "1",
		util.TopologyGangSizeAnnotationKey:    "2",
	}, map[string]string{"job-name": "train"})
	_, _, ok = topologyHardGangLease(soft)
	assert.False(t, ok, "soft mode must not require Domain Lease")

	// Without a claim or Filter admission, Bind must not ProtectBind — including
	// the last-member path after restart where Filter never claims.
	bare := NewScheduler()
	_, _, ok = bare.topologyHardGangNeedsLease(hard)
	assert.False(t, ok, "hard gang without a claim or admission must not require a lease")

	withTopo := topologyTestScheduler(t, gangFabric())
	_, _, ok = withTopo.topologyHardGangNeedsLease(hard)
	assert.False(t, ok, "a live topology view alone must not require Domain Lease")

	domain := withTopo.topologySnapshot().tree.Chain("gang-a")[1].String()
	group = topologyGroupKey(hard)
	require.True(t, withTopo.topologyDomainLease.TryClaim(domain, group, 2, nil, []string{"gang-a", "gang-b"}))
	_, _, ok = withTopo.topologyHardGangNeedsLease(hard)
	assert.True(t, ok, "an owned Domain Lease claim requires ProtectBind")

	// After Filter claimed, clearing the topology view (leadership loss) must
	// still require ProtectBind via the admission marker.
	withTopo.topologyDomainLease.Release(group)
	withTopo.markTopologyGangLeaseAdmitted(hard.UID, group)
	withTopo.topology.Store(nil)
	_, _, ok = withTopo.topologyHardGangNeedsLease(hard)
	assert.True(t, ok, "Filter-admitted hard gang must keep the lease check without a view")
}

// TestTopologyHardGangNeedsLeaseLastMemberAfterRestart covers a size-two gang
// that already has one bound member when the scheduler restarts between Filter
// and Bind of the last one: the claim is gone, so Bind must not demand it.
func TestTopologyHardGangNeedsLeaseLastMemberAfterRestart(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	bound := topologyPod(map[string]string{
		util.TopologyModeAnnotationKey:        util.TopologyModeHard,
		util.TopologyHighestTierAnnotationKey: "1",
		util.TopologyGangSizeAnnotationKey:    "2",
	}, map[string]string{"job-name": "train"})
	bound.Name = "bound"
	bound.UID = "bound-uid"
	bound.Spec.NodeName = "gang-a"

	pending := bound.DeepCopy()
	pending.Name = "pending"
	pending.UID = "pending-uid"
	pending.Spec.NodeName = ""

	require.True(t, scheduler.podManager.AddPod(bound, "gang-a", nil))
	_, placedMembers, _, _ := scheduler.topologyGroupPlacement(pending, topologyGroupKey(pending))
	require.Equal(t, 1, placedMembers, "one bound member leaves remaining==1")

	_, _, ok := scheduler.topologyHardGangNeedsLease(pending)
	assert.False(t, ok, "unclaimed last member after restart must bind without ProtectBind")
}

// TestReconcileTopologyGangLeaseUsesCachedPodAnnotations covers removal
// objects that omit gang annotations: cleanup must use the cached Pod.
func TestReconcileTopologyGangLeaseUsesCachedPodAnnotations(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	pod := topologyPod(map[string]string{
		util.TopologyModeAnnotationKey:        util.TopologyModeHard,
		util.TopologyHighestTierAnnotationKey: "1",
		util.TopologyGangSizeAnnotationKey:    "2",
	}, map[string]string{"job-name": "train"})
	require.True(t, scheduler.podManager.AddPod(pod, "gang-a", nil))
	domain := scheduler.topologySnapshot().tree.Chain("gang-a")[1].String()
	require.True(t, scheduler.topologyDomainLease.TryClaim(domain, topologyGroupKey(pod), 1, nil, []string{"gang-a"}))
	scheduler.topologyDomainLease.Confirm(topologyGroupKey(pod))

	stripped := pod.DeepCopy()
	stripped.Annotations = nil
	stripped.Labels = nil
	scheduler.removePodAllocation(stripped)
	assert.Empty(t, scheduler.topologyDomainLease.OwnedDomains(topologyGroupKey(pod)),
		"cached Pod annotations must release the abandoned sticky claim")
}

// TestCompleteTopologyGangBind covers the production Bind completion helper
// for both tracked and removed admissions.
func TestCompleteTopologyGangBind(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	task := topologyPod(map[string]string{
		util.TopologyModeAnnotationKey:        util.TopologyModeHard,
		util.TopologyHighestTierAnnotationKey: "1",
		util.TopologyGangSizeAnnotationKey:    "2",
	}, map[string]string{"job-name": "train"})
	group := topologyGroupKey(task)
	domain := scheduler.topologySnapshot().tree.Chain("gang-a")[1].String()
	require.True(t, scheduler.topologyDomainLease.TryClaim(domain, group, 2, nil, []string{"gang-a", "gang-b"}))
	scheduler.markTopologyGangLeaseAdmitted(task.UID, group)

	t.Run("removed admission is skipped", func(t *testing.T) {
		scheduler.allocLock.Lock()
		ok := scheduler.completeTopologyGangBind(task, group, 2)
		scheduler.allocLock.Unlock()
		assert.False(t, ok)
		assert.Empty(t, scheduler.topologyGangBound)
		assert.Equal(t, []string{domain}, scheduler.topologyDomainLease.OwnedDomains(group),
			"untracked Bind must not Confirm or Release the claim")
	})

	t.Run("tracked admission records and confirms", func(t *testing.T) {
		require.True(t, scheduler.podManager.AddPod(task, "gang-a", nil))
		scheduler.allocLock.Lock()
		ok := scheduler.completeTopologyGangBind(task, group, 2)
		scheduler.allocLock.Unlock()
		assert.True(t, ok)
		assert.Equal(t, group, scheduler.topologyGangBound[task.UID])
		assert.True(t, scheduler.topologyDomainLease.Owns(group))
		// Sticky after Confirm: foreign claim still blocked.
		assert.False(t, scheduler.topologyDomainLease.TryClaim(domain, "other", 2, nil, []string{"gang-a", "gang-b"}))
	})
}

// TestTopologyGangMemberCountsPrefersBoundOverReservation covers informer lag:
// a sibling already bound by Spec.NodeName must not also count as reserved.
func TestTopologyGangMemberCountsPrefersBoundOverReservation(t *testing.T) {
	scheduler := NewScheduler()
	task := topologyPod(map[string]string{
		util.TopologyModeAnnotationKey:     util.TopologyModeHard,
		util.TopologyGangSizeAnnotationKey: "2",
	}, map[string]string{"job-name": "train"})
	sibling := task.DeepCopy()
	sibling.Name = "sibling"
	sibling.UID = "sibling-uid"
	sibling.Spec.NodeName = "node0"

	// Simulate a lagging PodManager entry without Spec.NodeName.
	stale := sibling.DeepCopy()
	stale.Spec.NodeName = ""
	require.True(t, scheduler.podManager.AddPod(stale, "node0", nil))
	scheduler.recordTopologyGangBound(sibling.UID, topologyGroupKey(task))

	bound, reserved, pending := scheduler.topologyGangMemberCounts(task, topologyGroupKey(task))
	assert.Equal(t, 1, bound)
	assert.Equal(t, 0, reserved)
	assert.Equal(t, 0, pending)
}

// TestTopologyDomainLeaseConfirmAndRelease checks that Confirm makes claims
// sticky and Release drops every claim owned by a gang.
func TestTopologyDomainLeaseConfirmAndRelease(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier1/a", "gang-a", 3, nil, nil))
	require.True(t, store.TryClaim("tier2/b", "gang-a", 3, nil, nil))
	require.True(t, store.TryClaim("tier1/c", "gang-b", 2, nil, nil))

	store.Confirm("gang-a")
	assert.Equal(t, 3, store.ForeignRemaining("gang-b", "tier1/a"))
	assert.Equal(t, 3, store.ForeignRemaining("gang-b", "tier2/b"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-a", "tier1/c"))

	require.True(t, store.TryClaim("tier1/a", "gang-a", 1, nil, nil))
	assert.Equal(t, 1, store.ForeignRemaining("gang-b", "tier1/a"))

	store.Release("gang-a")
	assert.Empty(t, store.ReservedByDomain("gang-b"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-a", "tier1/c"))

	store.Release("gang-b")
	assert.Empty(t, store.ReservedByDomain("gang-a"))
}

// TestTopologyDomainLeaseTTLExpiry verifies that a claim expires a TTL after the
// gang last made progress, also when a member already bound.
func TestTopologyDomainLeaseTTLExpiry(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	store := newTopologyDomainLeaseStore(time.Minute)
	store.now = func() time.Time { return now }

	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 2, nil, nil))
	now = now.Add(time.Minute - time.Nanosecond)
	require.False(t, store.TryClaim("tier1/switch-1", "gang-b", 2, nil, nil),
		"claim must stay live until its expire instant")

	now = now.Add(time.Nanosecond)
	require.True(t, store.TryClaim("tier1/switch-1", "gang-b", 2, nil, nil),
		"expired claims must be dropped before a new TryClaim")
	assert.Equal(t, 0, store.ForeignRemaining("gang-b", "tier1/switch-1"))

	now = now.Add(time.Minute - time.Nanosecond)
	store.Confirm("gang-b")
	now = now.Add(time.Minute - time.Nanosecond)
	require.False(t, store.TryClaim("tier1/switch-1", "gang-a", 2, nil, nil),
		"Bind must renew the claim")
	now = now.Add(time.Nanosecond)
	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 2, nil, nil),
		"a gang that stopped making progress must not block the domain forever")
}

// TestTopologyDomainLeaseProtectBindRejectsExpiredAdmission covers Bind
// refusing to proceed after TTL GC drops the unconfirmed claim.
func TestTopologyDomainLeaseProtectBindRejectsExpiredAdmission(t *testing.T) {
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	store := newTopologyDomainLeaseStore(time.Minute)
	store.now = func() time.Time { return now }

	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 2, nil, []string{"gang-a", "gang-b"}))
	pin, ok := store.ProtectBind("gang-a")
	require.True(t, ok)
	store.UnprotectBind("gang-a", pin)

	now = now.Add(time.Minute + time.Second)
	_, ok = store.ProtectBind("gang-a")
	require.False(t, ok,
		"an expired unconfirmed claim must force a new Filter before Bind")
	require.True(t, store.TryClaim("tier1/switch-1", "gang-b", 2, nil, []string{"gang-a", "gang-b"}),
		"another gang may claim after the expired admission is refused")
}

// TestTopologyDomainLeaseProtectBindOutlastsTTL keeps the claim while Bind is
// still running after the Domain Lease TTL has elapsed.
func TestTopologyDomainLeaseProtectBindOutlastsTTL(t *testing.T) {
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	store := newTopologyDomainLeaseStore(time.Minute)
	store.now = func() time.Time { return now }

	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 2, nil, []string{"gang-a", "gang-b"}))
	pin, ok := store.ProtectBind("gang-a")
	require.True(t, ok)

	now = now.Add(2 * time.Minute)
	require.True(t, store.Owns("gang-a"), "an in-flight Bind must keep the claim past the TTL")
	require.False(t, store.TryClaim("tier1/switch-1", "gang-b", 2, nil, []string{"gang-a", "gang-b"}),
		"another gang must not take the domain while Bind is still running")

	store.UnprotectBind("gang-a", pin)
	require.True(t, store.Owns("gang-a"), "UnprotectBind renews the TTL after Bind returns")
	now = now.Add(time.Minute + time.Second)
	require.False(t, store.Owns("gang-a"))
	require.True(t, store.TryClaim("tier1/switch-1", "gang-b", 2, nil, []string{"gang-a", "gang-b"}))
}

// TestTopologyDomainLeaseReconcileRemapsDomainKeys keeps node protection when
// a topology rebuild renames the domain key covering the same nodes.
func TestTopologyDomainLeaseReconcileRemapsDomainKeys(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	oldKey := tree.Chain("gang-a")[1].String()
	nodes := append([]string(nil), tree.Chain("gang-a")[1].Nodes...)

	store := scheduler.topologyDomainLease
	require.True(t, store.TryClaim(oldKey, "gang-a", 2, nil, nodes))
	require.Equal(t, []string{oldKey}, store.OwnedDomains("gang-a"))

	// Stable key rebuild: claim stays on the same domain.
	scheduler.rebuildTopology(gangFabric())
	require.Equal(t, []string{oldKey}, store.OwnedDomains("gang-a"))
	require.True(t, store.Owns("gang-a"))
	require.False(t, store.TryClaim(oldKey, "gang-b", 2, nil, nodes),
		"remapped claim must still block a foreign gang on the same nodes")

	t.Run("renames switch without changing nodes", func(t *testing.T) {
		renamed := gangFabricRenamedSwitch("switch-1", "switch-1b")
		scheduler.rebuildTopology(renamed)
		newKey := scheduler.topologySnapshot().tree.Chain("gang-a")[1].String()
		require.NotEqual(t, oldKey, newKey)
		assert.NotContains(t, store.OwnedDomains("gang-a"), oldKey,
			"old domain key must disappear after rename")
		require.Equal(t, []string{newKey}, store.OwnedDomains("gang-a"))
		require.False(t, store.TryClaim(newKey, "gang-b", 2, nil, nodes),
			"foreign gang must not claim the remapped domain")
	})

	t.Run("a domain that lost a node keeps its claim", func(t *testing.T) {
		scheduler := topologyTestScheduler(t, gangFabric())
		tree := scheduler.topologySnapshot().tree
		key := tree.Chain("gang-a")[1].String()
		nodes := append([]string(nil), tree.Chain("gang-a")[1].Nodes...)
		store := scheduler.topologyDomainLease
		require.True(t, store.TryClaim(key, "gang-a", 2, nil, nodes))

		// Move gang-b onto switch-2; switch-1 still exists with only gang-a.
		split := gangFabric()
		for _, node := range split {
			if node.Name == "gang-b" {
				node.Labels["test-tier-1"] = "switch-2"
				node.Labels["test-tier-2"] = "row-2"
			}
		}
		scheduler.rebuildTopology(split)
		assert.Equal(t, []string{key}, store.OwnedDomains("gang-a"))
		require.False(t, store.TryClaim(key, "gang-b", 1, nil, []string{"gang-a"}),
			"the places left in the domain are still reserved")
	})

	t.Run("two remapped gangs that land in one domain drop both claims", func(t *testing.T) {
		scheduler := topologyTestScheduler(t, gangFabric())
		tree := scheduler.topologySnapshot().tree
		nodes := append([]string(nil), tree.Chain("gang-a")[1].Nodes...)
		store := scheduler.topologyDomainLease
		store.claims["stale-a"] = &topologyDomainClaim{domainKey: "stale-a", gangKey: "gang-a", remaining: 1, expireAt: time.Now().Add(time.Minute), nodes: nodes}
		store.claims["stale-b"] = &topologyDomainClaim{domainKey: "stale-b", gangKey: "gang-b", remaining: 1, expireAt: time.Now().Add(time.Minute), nodes: nodes}

		scheduler.rebuildTopology(gangFabricRenamedSwitch("switch-1", "switch-1b"))
		assert.Empty(t, store.OwnedDomains("gang-a"))
		assert.Empty(t, store.OwnedDomains("gang-b"))
		newKey := scheduler.topologySnapshot().tree.Chain("gang-a")[1].String()
		require.True(t, store.TryClaim(newKey, "gang-a", 1, nil, scheduler.topologySnapshot().tree.Chain("gang-a")[1].Nodes),
			"dropping both claims must let a gang reclaim the remapped domain")
	})

	t.Run("pinned remap conflict keeps the original key and nodes", func(t *testing.T) {
		scheduler := topologyTestScheduler(t, gangFabric())
		tree := scheduler.topologySnapshot().tree
		nodes := append([]string(nil), tree.Chain("gang-a")[1].Nodes...)
		store := scheduler.topologyDomainLease
		store.claims["stale-a"] = &topologyDomainClaim{domainKey: "stale-a", gangKey: "gang-a", remaining: 1, expireAt: time.Now().Add(time.Minute), nodes: nodes, pins: map[uint64]struct{}{1: {}}}
		store.claims["stale-b"] = &topologyDomainClaim{domainKey: "stale-b", gangKey: "gang-b", remaining: 1, expireAt: time.Now().Add(time.Minute), nodes: nodes, pins: map[uint64]struct{}{2: {}}}

		scheduler.rebuildTopology(gangFabricRenamedSwitch("switch-1", "switch-1b"))
		ownedA := store.OwnedDomains("gang-a")
		ownedB := store.OwnedDomains("gang-b")
		require.Len(t, ownedA, 1)
		require.Len(t, ownedB, 1)
		assert.NotEqual(t, ownedA[0], ownedB[0])
		newKey := scheduler.topologySnapshot().tree.Chain("gang-a")[1].String()
		assert.True(t, ownedA[0] == newKey || ownedB[0] == newKey)
		for _, claim := range store.ForeignClaims("other") {
			if claim.domain == "stale-a" || claim.domain == "stale-b" {
				assert.Equal(t, nodes, claim.nodes, "a pinned claim kept on the retired key must keep the nodes Bind is using")
			}
		}
	})
}

// TestTopologyGangFeasibleNodesHonorsReservedCapacity verifies that Domain
// Lease reservations shrink the capacity a second gang can see on a domain.
func TestTopologyGangFeasibleNodesHonorsReservedCapacity(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	candidates := candidateNodes("gang-a", "gang-b", "gang-c")
	assignments := map[string]topologyGangNodeFit{
		"gang-a": gangNodeFit([]int{0, 1}, 2),
		"gang-b": gangNodeFit([]int{0, 1}, 2),
		"gang-c": gangNodeFit([]int{0, 1}, 2),
	}

	feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil, nil)
	require.NotEmpty(t, feasible)
	require.NotEmpty(t, domains)

	// Reserve enough slots that every previously fitting domain fails
	// upper-reserved < remaining (each member is admitted, so upper is 2).
	reserved := map[string]int{}
	for domain := range domains {
		reserved[domain] = 2
	}
	feasible, _ = topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, reserved, nil)
	assert.Empty(t, feasible, "foreign reserved slots must make the domain look full")

	t.Run("exact-key tier0 reservation", func(t *testing.T) {
		tier0 := candidateNodes("gang-a")
		fit := map[string]topologyGangNodeFit{"gang-a": gangNodeFit([]int{0, 1}, 2)}
		ok, domains := topologyGangFeasibleNodes(tree, tier0, fit, nil, 0, 2, nil, nil)
		require.NotEmpty(t, ok)
		require.Contains(t, domains, tree.Chain("gang-a")[0].String())
		blocked, _ := topologyGangFeasibleNodes(tree, tier0, fit, nil, 0, 2, map[string]int{tree.Chain("gang-a")[0].String(): 2}, nil)
		assert.Empty(t, blocked, "exact-key reservation on the node domain must reject")
	})
}

// TestTopologyGangFeasibleNodesBlocksRelatedForeignClaim verifies a child
// domain reservation blocks its parent domain for another gang.
func TestTopologyGangFeasibleNodesBlocksRelatedForeignClaim(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	candidates := candidateNodes("gang-a", "gang-b")
	assignments := map[string]topologyGangNodeFit{
		"gang-a": gangNodeFit([]int{0, 1, 2}, 2),
		"gang-b": gangNodeFit([]int{0, 1, 2}, 2),
	}
	reserved := map[string]int{tree.Chain("gang-a")[0].String(): 1}
	feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 3, reserved, nil)
	assert.Empty(t, feasible, "parent domain must not admit over a child reservation")
	assert.Empty(t, domains)
}

// TestTopologyGangFeasibleNodesUsesAdmitUpperBound covers the case where greedy
// capacity is too low (2+2 for five members) but every member is admitted
// somewhere and the verified search can still place the gang.
func TestTopologyGangFeasibleNodesUsesAdmitUpperBound(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	candidates := candidateNodes("gang-a", "gang-b")
	assignments := map[string]topologyGangNodeFit{
		"gang-a": gangNodeFit([]int{0, 1, 2, 3, 4}, 2),
		"gang-b": gangNodeFit([]int{0, 1, 2, 3, 4}, 2),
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

	feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 5, nil, nil, verify)
	assert.Len(t, feasible, 2, "greedy capacity 4 must not drop a domain the search can place")

	assignmentsReject := map[string]topologyGangNodeFit{
		"gang-a": gangNodeFit([]int{0, 1, 2, 3}, 2),
		"gang-b": gangNodeFit([]int{0, 1, 2, 3}, 2),
	}
	feasible, _ = topologyGangFeasibleNodes(tree, candidates, assignmentsReject, nil, 1, 5, nil, nil, verify)
	assert.Empty(t, feasible, "a member admitted nowhere must still reject the domain")
}

func hardGangPod(name string) *corev1.Pod {
	pod := topologyPod(map[string]string{
		util.TopologyModeAnnotationKey:        util.TopologyModeHard,
		util.TopologyHighestTierAnnotationKey: "1",
		util.TopologyGangSizeAnnotationKey:    "2",
	}, map[string]string{"job-name": "train"})
	pod.Name = name
	pod.UID = types.UID(name)
	return pod
}

func TestOnDelPodReleasesUntrackedHardGang(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	pending := hardGangPod("pending")
	group := topologyGroupKey(pending)
	domain := scheduler.topologySnapshot().tree.Chain("gang-a")[1].String()
	require.True(t, scheduler.topologyDomainLease.TryClaim(domain, group, 2, nil, []string{"gang-a", "gang-b"}))
	scheduler.topologyDomainLease.Confirm(group)
	scheduler.recordTopologyGangBound("bound-uid", group)

	scheduler.onDelPod(pending)

	assert.Equal(t, []string{domain}, scheduler.topologyDomainLease.OwnedDomains(group),
		"deleting a waiting member must keep the claim while a bound sibling still needs a replacement")
}

func TestRollbackTopologyGangAdmission(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	task := hardGangPod("task")
	group := topologyGroupKey(task)
	domain := scheduler.topologySnapshot().tree.Chain("gang-a")[1].String()
	require.True(t, scheduler.topologyDomainLease.TryClaim(domain, group, 2, nil, []string{"gang-a", "gang-b"}))
	scheduler.markTopologyGangLeaseAdmitted(task.UID, group)

	t.Run("lone unconfirmed claim is released", func(t *testing.T) {
		scheduler.allocLock.Lock()
		scheduler.rollbackTopologyGangAdmission(task)
		scheduler.allocLock.Unlock()
		assert.Empty(t, scheduler.topologyDomainLease.OwnedDomains(group))
		_, still := scheduler.topologyGangLeaseAdmitted[task.UID]
		assert.False(t, still)
	})

	t.Run("admitted sibling keeps the shared claim", func(t *testing.T) {
		require.True(t, scheduler.topologyDomainLease.TryClaim(domain, group, 2, nil, []string{"gang-a", "gang-b"}))
		sibling := hardGangPod("sibling")
		require.True(t, scheduler.podManager.AddPod(sibling, "gang-a", nil))
		scheduler.markTopologyGangLeaseAdmitted(task.UID, group)
		scheduler.allocLock.Lock()
		scheduler.rollbackTopologyGangAdmission(task)
		scheduler.allocLock.Unlock()
		assert.Equal(t, []string{domain}, scheduler.topologyDomainLease.OwnedDomains(group))
	})
}

func TestTopologyDomainLeaseKeepsPinnedClaimOnRelease(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 2, nil, []string{"gang-a", "gang-b"}))
	pin, ok := store.ProtectBind("gang-a")
	require.True(t, ok)

	store.Release("gang-a")
	require.True(t, store.Owns("gang-a"), "Release must keep a claim while Bind is still running")
	require.False(t, store.TryClaim("tier1/switch-1", "gang-b", 2, nil, []string{"gang-a", "gang-b"}))

	store.UnprotectBind("gang-a", pin)
	require.False(t, store.Owns("gang-a"), "the claim may drop after the Bind pin is released")
}

func TestTopologyDomainLeaseUnprotectBindIgnoresReplacementClaim(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 2, nil, []string{"gang-a", "gang-b"}))
	oldPin, ok := store.ProtectBind("gang-a")
	require.True(t, ok)

	store.claims = map[string]*topologyDomainClaim{}
	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 1, nil, []string{"gang-a", "gang-b"}))
	newPin, ok := store.ProtectBind("gang-a")
	require.True(t, ok)

	store.UnprotectBind("gang-a", oldPin)
	store.Release("gang-a")
	require.True(t, store.Owns("gang-a"), "an earlier Bind must not unpin the replacement claim")

	store.UnprotectBind("gang-a", newPin)
	require.False(t, store.Owns("gang-a"))
}

func TestTopologyDomainLeaseReconcileKeepsPinnedClaim(t *testing.T) {
	scheduler := topologyTestScheduler(t, gangFabric())
	tree := scheduler.topologySnapshot().tree
	key := tree.Chain("gang-a")[1].String()
	nodes := append([]string(nil), tree.Chain("gang-a")[1].Nodes...)
	store := scheduler.topologyDomainLease
	require.True(t, store.TryClaim(key, "gang-a", 2, nil, nodes))
	pin, ok := store.ProtectBind("gang-a")
	require.True(t, ok)

	split := gangFabric()
	for _, node := range split {
		if node.Name == "gang-a" {
			node.Labels["test-tier-1"] = "switch-a"
		}
		if node.Name == "gang-b" {
			node.Labels["test-tier-1"] = "switch-b"
			node.Labels["test-tier-2"] = "row-b"
		}
	}
	scheduler.rebuildTopology(split)
	require.True(t, store.Owns("gang-a"), "Reconcile must keep a claim while Bind is still running")

	store.UnprotectBind("gang-a", pin)
	require.False(t, store.Owns("gang-a"), "the rebuilt domain may drop the claim after Bind returns")
}
