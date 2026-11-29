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
)

// TestTopologyDomainLeaseDualGangRace covers the dual-gang case: the first
// gang that fits a domain claims it, and a second gang cannot steal the same
// slots until the first Confirm/Release or TTL expiry.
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
		"the owning gang may refresh its own claim")
	assert.Equal(t, 1, store.ForeignRemaining("gang-b", domain))

	store.Confirm("gang-a")
	assert.Empty(t, store.ReservedByDomain("gang-b"),
		"Confirm of the last remaining slot releases the claim")
	require.True(t, store.TryClaim(domain, "gang-b", 2),
		"after release the domain is free for another gang")
}

// TestTopologyDomainLeaseConfirmAndRelease checks that Confirm decrements
// remaining slots and Release drops every claim owned by a gang.
func TestTopologyDomainLeaseConfirmAndRelease(t *testing.T) {
	store := newTopologyDomainLeaseStore(time.Minute)
	require.True(t, store.TryClaim("tier1/a", "gang-a", 3))
	require.True(t, store.TryClaim("tier2/b", "gang-a", 3))
	require.True(t, store.TryClaim("tier1/c", "gang-b", 2))

	store.Confirm("gang-a")
	assert.Equal(t, 2, store.ForeignRemaining("gang-b", "tier1/a"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-b", "tier2/b"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-a", "tier1/c"))

	store.Confirm("gang-a")
	store.Confirm("gang-a")
	assert.Empty(t, store.ReservedByDomain("gang-b"))
	assert.Equal(t, 2, store.ForeignRemaining("gang-a", "tier1/c"))

	store.Release("gang-b")
	assert.Empty(t, store.ReservedByDomain("gang-a"))
}

// TestTopologyDomainLeaseTTLExpiry verifies that an expired claim is garbage
// collected and no longer blocks a foreign TryClaim.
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
	// domainCap-reserved < remaining (switch-1 has cap 4, switch-2 has cap 2).
	reserved := map[string]int{}
	for _, domain := range domains {
		reserved[domain] = 4
	}
	feasible, _ = topologyGangFeasibleNodes(tree, candidates, assignments, nil, 1, 2, reserved)
	assert.Empty(t, feasible, "foreign reserved slots must make the domain look full")
}
