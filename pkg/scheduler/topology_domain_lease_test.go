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

	"github.com/Project-HAMi/HAMi/pkg/util"
)

// TestTopologyDomainLeaseDualGangRace covers the dual-gang case: the first
// gang that fits a domain claims it, and a second gang cannot steal the same
// slots until the first Release.
func TestTopologyDomainLeaseDualGangRace(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	domain := "tier1/switch-1"

	require.True(t, store.TryClaim(domain, "gang-a", 2))
	assert.Equal(t, 2, store.ForeignRemaining("gang-b", domain))
	assert.Equal(t, 0, store.ForeignRemaining("gang-a", domain))
	assert.Equal(t, map[string]int{domain: 2}, store.ReservedByDomain("gang-b"))
	assert.Empty(t, store.ReservedByDomain("gang-a"))

	require.False(t, store.TryClaim(domain, "gang-b", 2),
		"a second gang must not claim a live foreign domain")

	require.True(t, store.TryClaim(domain, "gang-a", 1),
		"the owning gang may refresh its absolute remaining demand")
	assert.Equal(t, 1, store.ForeignRemaining("gang-b", domain))

	store.Confirm("gang-a")
	assert.Equal(t, 1, store.ForeignRemaining("gang-b", domain),
		"Confirm must not decrement remaining; Filter owns the absolute count")

	store.Release("gang-a")
	require.True(t, store.TryClaim(domain, "gang-b", 2),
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

	require.True(t, scheduler.topologyDomainLease.TryClaim("tier1/b", "gang-b", 2))
}

// TestTopologyDomainLeaseRejectsRelatedForeignClaim covers ancestor/descendant
// conflict: a claim on a child domain blocks a parent-domain claim.
func TestTopologyDomainLeaseRejectsRelatedForeignClaim(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier0/gang-a", "gang-x", 1))
	require.False(t, store.TryClaim("tier1/switch-1", "gang-y", 3, "tier1/switch-1", "tier0/gang-a", "tier0/gang-b"),
		"a parent domain must not claim over a live child reservation")
	require.True(t, store.TryClaim("tier0/gang-b", "gang-y", 1, "tier0/gang-b"),
		"a disjoint sibling domain remains claimable")
}

// TestTopologyDomainLeaseReleaseUnconfirmedKeepsSticky covers Bind failure
// cleanup: only unconfirmed claims are dropped.
func TestTopologyDomainLeaseReleaseUnconfirmedKeepsSticky(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier1/a", "gang-a", 2))
	store.Confirm("gang-a")
	require.True(t, store.TryClaim("tier1/b", "gang-a", 1))

	store.ReleaseUnconfirmed("gang-a")
	assert.Equal(t, []string{"tier1/a"}, store.OwnedDomains("gang-a"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-b", "tier1/a"))
	assert.Equal(t, 0, store.ForeignRemaining("gang-b", "tier1/b"))
}

// TestTopologyGangHasOutstandingAdmission keeps shared unconfirmed claims
// while another Filter-reserved sibling can still bind.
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
	assert.False(t, scheduler.topologyGangHasOutstandingAdmission(task, group),
		"already-bound siblings do not keep an unconfirmed claim outstanding")
}

// TestTopologyDomainLeaseConfirmAndRelease checks that Confirm makes claims
// sticky and Release drops every claim owned by a gang.
func TestTopologyDomainLeaseConfirmAndRelease(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier1/a", "gang-a", 3))
	require.True(t, store.TryClaim("tier2/b", "gang-a", 3))
	require.True(t, store.TryClaim("tier1/c", "gang-b", 2))

	store.Confirm("gang-a")
	assert.Equal(t, 3, store.ForeignRemaining("gang-b", "tier1/a"))
	assert.Equal(t, 3, store.ForeignRemaining("gang-b", "tier2/b"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-a", "tier1/c"))

	require.True(t, store.TryClaim("tier1/a", "gang-a", 1))
	assert.Equal(t, 1, store.ForeignRemaining("gang-b", "tier1/a"))

	store.Release("gang-a")
	assert.Empty(t, store.ReservedByDomain("gang-b"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-a", "tier1/c"))

	store.Release("gang-b")
	assert.Empty(t, store.ReservedByDomain("gang-a"))
}

// TestTopologyDomainLeaseTTLExpiry verifies that an unconfirmed claim expires,
// while a sticky confirmed claim survives TTL GC.
func TestTopologyDomainLeaseTTLExpiry(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	store := newTopologyDomainLeaseStore(time.Minute)
	store.now = func() time.Time { return now }

	require.True(t, store.TryClaim("tier1/switch-1", "gang-a", 2))
	now = now.Add(time.Minute - time.Nanosecond)
	require.False(t, store.TryClaim("tier1/switch-1", "gang-b", 2),
		"claim must stay live until its expire instant")

	now = now.Add(time.Nanosecond)
	require.True(t, store.TryClaim("tier1/switch-1", "gang-b", 2),
		"expired claims must be dropped before a new TryClaim")
	assert.Equal(t, 0, store.ForeignRemaining("gang-b", "tier1/switch-1"))

	store.Confirm("gang-b")
	now = now.Add(2 * time.Minute)
	require.False(t, store.TryClaim("tier1/switch-1", "gang-a", 2),
		"sticky confirmed claims must not expire while the gang is unfinished")
	assert.Equal(t, 2, store.ForeignRemaining("gang-a", "tier1/switch-1"))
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

	feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, nil)
	require.NotEmpty(t, feasible)
	require.NotEmpty(t, domains)

	// Reserve enough slots that every previously fitting domain fails
	// upper-reserved < remaining (each member is admitted, so upper is 2).
	reserved := map[string]int{}
	for domain := range domains {
		reserved[domain] = 2
	}
	feasible, _ = topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, reserved)
	assert.Empty(t, feasible, "foreign reserved slots must make the domain look full")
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
	feasible, domains := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 3, reserved)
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

	feasible, _ := topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 5, nil, verify)
	assert.Len(t, feasible, 2, "greedy capacity 4 must not drop a domain the search can place")

	assignmentsReject := map[string]topologyGangNodeFit{
		"gang-a": gangNodeFit([]int{0, 1, 2, 3}, 2),
		"gang-b": gangNodeFit([]int{0, 1, 2, 3}, 2),
	}
	feasible, _ = topologyGangFeasibleNodes(tree, candidates, assignmentsReject, nil, 1, 5, nil, verify)
	assert.Empty(t, feasible, "a member admitted nowhere must still reject the domain")
}
