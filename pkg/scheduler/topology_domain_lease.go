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
	"sync"
	"time"

	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/scheduler/topology"
)

const (
	// defaultTopologyDomainLeaseTTL is how long a domain claim lasts after the
	// gang last made progress. Every Filter that fits and every Bind renews it,
	// so a gang that cannot be completed stops blocking the domain.
	defaultTopologyDomainLeaseTTL = 5 * time.Minute
)

// topologyDomainClaim reserves remaining gang member slots in one topology
// domain so two gangs cannot both pass a read-only capacity check and then
// strand each other. Claims are scheduler-local; a restart clears them and the
// next Filter rebuilds them.
type topologyDomainClaim struct {
	domainKey string
	gangKey   string
	remaining int
	expireAt  time.Time
	// sticky marks a claim that has survived at least one successful Bind.
	// ReleaseUnconfirmed keeps sticky claims for the members still to come.
	sticky bool
	// pins holds the in-flight Bind tokens from ProtectBind. gcLocked keeps
	// the claim while a Bind is still running, even if the TTL elapses.
	pins map[uint64]struct{}
	// dropAfterUnpin deletes the claim once the last Bind pin is released.
	dropAfterUnpin bool
	// nodes are the nodes this claim protected when it was created. They keep
	// overlap checks correct across topology rebuilds that rename domain keys.
	nodes []string
}

func (c *topologyDomainClaim) pinned() bool {
	return c != nil && len(c.pins) > 0
}

// topologyDomainLeaseStore is the in-memory Domain Lease for topology gangs.
type topologyDomainLeaseStore struct {
	mu     sync.Mutex
	claims map[string]*topologyDomainClaim // domainKey -> claim
	ttl    time.Duration
	now    func() time.Time
	pinSeq uint64
}

func newTopologyDomainLeaseStore(ttl time.Duration) *topologyDomainLeaseStore {
	if ttl <= 0 {
		ttl = defaultTopologyDomainLeaseTTL
	}
	return &topologyDomainLeaseStore{
		claims: make(map[string]*topologyDomainClaim),
		ttl:    ttl,
		now:    time.Now,
	}
}

// ForeignRemaining returns how many member slots other gangs have claimed on
// domainKey. Expired claims are dropped.
func (s *topologyDomainLeaseStore) ForeignRemaining(gangKey, domainKey string) int {
	if s == nil || domainKey == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	claim := s.claims[domainKey]
	if claim == nil || claim.gangKey == gangKey {
		return 0
	}
	return claim.remaining
}

// topologyForeignClaim is one live Domain Lease claim owned by another gang.
type topologyForeignClaim struct {
	domain    string
	gangKey   string
	remaining int
	nodes     []string
}

// ForeignClaims returns live claims owned by gangs other than gangKey.
func (s *topologyDomainLeaseStore) ForeignClaims(gangKey string) []topologyForeignClaim {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	out := make([]topologyForeignClaim, 0, len(s.claims))
	for domain, claim := range s.claims {
		if claim.gangKey == gangKey || claim.remaining <= 0 {
			continue
		}
		out = append(out, topologyForeignClaim{
			domain:    domain,
			gangKey:   claim.gangKey,
			remaining: claim.remaining,
			nodes:     append([]string(nil), claim.nodes...),
		})
	}
	return out
}

// ReservedByDomain returns foreign remaining slots keyed by domain.
func (s *topologyDomainLeaseStore) ReservedByDomain(gangKey string) map[string]int {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	out := make(map[string]int, len(s.claims))
	for domain, claim := range s.claims {
		if claim.gangKey == gangKey || claim.remaining <= 0 {
			continue
		}
		out[domain] = claim.remaining
	}
	return out
}

// TryClaim reserves remaining member slots on domainKey for gangKey. It fails
// when another live claim already holds domainKey, any related domain
// (ancestor/descendant overlap), or any overlapping node set. remaining is
// absolute: the number of gang members still unbound. Filter owns that number
// so Bind does not decrement the same member twice. related should include
// domainKey and every overlapping domain key; nodes are the nodes protected by
// this claim and survive topology rebuilds that rename keys.
func (s *topologyDomainLeaseStore) TryClaim(domainKey, gangKey string, remaining int, related []string, nodes []string) bool {
	if s == nil || domainKey == "" || gangKey == "" || remaining <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	relatedSet := make(map[string]struct{}, len(related)+1)
	relatedSet[domainKey] = struct{}{}
	for _, key := range related {
		if key != "" {
			relatedSet[key] = struct{}{}
		}
	}
	nodeSet := make(map[string]struct{}, len(nodes))
	for _, nodeID := range nodes {
		if nodeID != "" {
			nodeSet[nodeID] = struct{}{}
		}
	}
	for domain, claim := range s.claims {
		if claim.gangKey == gangKey || claim.remaining <= 0 {
			continue
		}
		if _, ok := relatedSet[domain]; ok {
			return false
		}
		for _, nodeID := range claim.nodes {
			if _, ok := nodeSet[nodeID]; ok {
				return false
			}
		}
	}
	storedNodes := append([]string(nil), nodes...)
	slices.Sort(storedNodes)
	storedNodes = slices.Compact(storedNodes)
	if existing := s.claims[domainKey]; existing != nil {
		if existing.gangKey != gangKey {
			return false
		}
		existing.remaining = remaining
		if len(storedNodes) > 0 {
			existing.nodes = storedNodes
		}
		existing.dropAfterUnpin = false
		existing.expireAt = s.now().Add(s.ttl)
		return true
	}
	s.claims[domainKey] = &topologyDomainClaim{
		domainKey: domainKey,
		gangKey:   gangKey,
		remaining: remaining,
		expireAt:  s.now().Add(s.ttl),
		nodes:     storedNodes,
	}
	klog.V(4).InfoS("Topology domain lease claimed", "domain", domainKey, "group", gangKey, "remaining", remaining, "nodes", len(storedNodes))
	return true
}

// ProtectBind verifies gangKey still owns a live claim and pins it until
// UnprotectBind. Bind can outlast the Domain Lease TTL; without the pin,
// gcLocked would drop the claim while the API bind is still in flight and
// another gang could take the domain. Stale admissions must re-Filter.
// The returned token belongs to this Bind; UnprotectBind must release that
// token so a delayed exit cannot unpin a replacement claim.
func (s *topologyDomainLeaseStore) ProtectBind(gangKey string) (uint64, bool) {
	if s == nil || gangKey == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	found := false
	s.pinSeq++
	pin := s.pinSeq
	for _, claim := range s.claims {
		if claim.gangKey != gangKey {
			continue
		}
		found = true
		if claim.pins == nil {
			claim.pins = make(map[uint64]struct{})
		}
		claim.pins[pin] = struct{}{}
		claim.expireAt = s.now().Add(s.ttl)
	}
	if !found {
		return 0, false
	}
	return pin, true
}

// UnprotectBind drops the pin acquired by this Bind and renews the TTL so the
// claim still covers the remaining members after Bind returns.
func (s *topologyDomainLeaseStore) UnprotectBind(gangKey string, pin uint64) {
	if s == nil || gangKey == "" || pin == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for domain, claim := range s.claims {
		if claim.gangKey != gangKey {
			continue
		}
		if _, ok := claim.pins[pin]; !ok {
			continue
		}
		delete(claim.pins, pin)
		if claim.pinned() {
			continue
		}
		if claim.dropAfterUnpin {
			delete(s.claims, domain)
			klog.V(4).InfoS("Topology domain lease dropped after Bind pin released", "domain", domain, "group", gangKey)
			continue
		}
		claim.expireAt = s.now().Add(s.ttl)
	}
}

func (s *topologyDomainLeaseStore) dropClaimLocked(domain string, claim *topologyDomainClaim, reason string) {
	if claim == nil {
		return
	}
	if claim.pinned() {
		claim.dropAfterUnpin = true
		klog.V(4).InfoS("Topology domain lease kept until Bind pin released", "domain", domain, "group", claim.gangKey, "reason", reason)
		return
	}
	delete(s.claims, domain)
	klog.V(4).InfoS(reason, "domain", domain, "group", claim.gangKey)
}

// Owns reports whether gangKey currently holds any live claim.
func (s *topologyDomainLeaseStore) Owns(gangKey string) bool {
	if s == nil || gangKey == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	for _, claim := range s.claims {
		if claim.gangKey == gangKey {
			return true
		}
	}
	return false
}

// Confirm marks every claim owned by gangKey as sticky after a successful Bind.
// It does not change remaining: Filter's TryClaim already refreshed that count
// from placedMembers, so Confirm must not decrement the same member again.
func (s *topologyDomainLeaseStore) Confirm(gangKey string) {
	if s == nil || gangKey == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	for domain, claim := range s.claims {
		if claim.gangKey != gangKey {
			continue
		}
		claim.sticky = true
		claim.expireAt = s.now().Add(s.ttl)
		klog.V(4).InfoS("Topology domain lease confirmed", "domain", domain, "group", gangKey, "remaining", claim.remaining)
	}
}

// Release drops every claim owned by gangKey.
func (s *topologyDomainLeaseStore) Release(gangKey string) {
	if s == nil || gangKey == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for domain, claim := range s.claims {
		if claim.gangKey != gangKey {
			continue
		}
		s.dropClaimLocked(domain, claim, "Topology domain lease released")
	}
}

// Clear drops every claim.
func (s *topologyDomainLeaseStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.claims)
}

// ReleaseUnconfirmed drops non-sticky claims owned by gangKey. Sticky claims
// from earlier successful binds are preserved until Release or abandon cleanup.
func (s *topologyDomainLeaseStore) ReleaseUnconfirmed(gangKey string) {
	if s == nil || gangKey == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for domain, claim := range s.claims {
		if claim.gangKey != gangKey || claim.sticky {
			continue
		}
		s.dropClaimLocked(domain, claim, "Topology domain lease unconfirmed release")
	}
}

// ReleaseExcept drops every claim owned by gangKey except keepDomain.
func (s *topologyDomainLeaseStore) ReleaseExcept(gangKey, keepDomain string) {
	if s == nil || gangKey == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for domain, claim := range s.claims {
		if claim.gangKey != gangKey || domain == keepDomain {
			continue
		}
		s.dropClaimLocked(domain, claim, "Topology domain lease released unused domain")
	}
}

// OwnedDomains returns the live domain keys claimed by gangKey.
func (s *topologyDomainLeaseStore) OwnedDomains(gangKey string) []string {
	if s == nil || gangKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	out := make([]string, 0)
	for domain, claim := range s.claims {
		if claim.gangKey == gangKey {
			out = append(out, domain)
		}
	}
	slices.Sort(out)
	return out
}

// Reconcile remaps or drops claims after a topology rebuild so overlap checks
// keep protecting the same nodes under possibly renamed domain keys.
func (s *topologyDomainLeaseStore) Reconcile(tree *topology.Tree) {
	if s == nil || tree == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	index := topologyGangDomainNodeIndex(tree)
	type move struct {
		from, to string
		claim    *topologyDomainClaim
	}
	var moves []move
	for domain, claim := range s.claims {
		if currentNodes, ok := index[domain]; ok {
			if len(claim.nodes) == 0 {
				claim.nodes = append([]string(nil), currentNodes...)
				continue
			}
			if !slices.ContainsFunc(currentNodes, func(nodeID string) bool { return slices.Contains(claim.nodes, nodeID) }) {
				// The key survived with entirely different nodes. As long as
				// one node remains the claim stays, or another gang could
				// take the places a half placed gang still needs.
				s.dropClaimLocked(domain, claim, "Topology domain lease dropped after membership change")
				continue
			}
			claim.nodes = append([]string(nil), currentNodes...)
			continue
		}
		remapped := topologyGangRemapDomain(index, claim.nodes)
		if remapped == "" || remapped == domain {
			s.dropClaimLocked(domain, claim, "Topology domain lease dropped after rebuild")
			continue
		}
		moves = append(moves, move{from: domain, to: remapped, claim: claim})
	}
	for _, m := range moves {
		fromNodes := append([]string(nil), m.claim.nodes...)
		delete(s.claims, m.from)
		m.claim.domainKey = m.to
		if nodes := index[m.to]; len(nodes) > 0 {
			m.claim.nodes = append([]string(nil), nodes...)
		}
		if existing := s.claims[m.to]; existing != nil && existing.gangKey != m.claim.gangKey {
			// Two half placed gangs landed in one domain after a rebuild.
			// Keeping either exclusive claim would block both until the TTL,
			// unless a Bind is still in flight on one of them.
			klog.V(4).InfoS("Topology domain lease remap conflict after rebuild", "from", m.from, "to", m.to, "group", m.claim.gangKey)
			switch {
			case existing.pinned() && m.claim.pinned():
				// Keep the in-flight claim on its original key and nodes.
				// Updating the node set to the merged domain would make
				// domain-keyed feasibility miss a claim that overlap checks
				// and the ordinary-Pod hold still see.
				m.claim.nodes = fromNodes
				s.claims[m.from] = m.claim
				m.claim.domainKey = m.from
			case existing.pinned():
				// The moving claim is unpinned, so dropping it leaves the
				// in-flight Bind on the destination protected.
			case m.claim.pinned():
				s.dropClaimLocked(m.to, existing, "Topology domain lease remap conflict after rebuild")
				s.claims[m.to] = m.claim
			default:
				s.dropClaimLocked(m.to, existing, "Topology domain lease remap conflict after rebuild")
			}
			continue
		}
		s.claims[m.to] = m.claim
		klog.V(4).InfoS("Topology domain lease remapped after rebuild", "from", m.from, "to", m.to, "group", m.claim.gangKey)
	}
	s.dropOverlapsLocked()
}

// dropOverlapsLocked drops claims of different gangs that share a node after a
// rebuild. A rack that joins another one can leave its claim on a single node
// inside the merged rack, so the two keys differ and both gangs would wait for
// each other until the TTL. A claim with a Bind in flight stays.
func (s *topologyDomainLeaseStore) dropOverlapsLocked() {
	owner := make(map[string]string)
	shared := make(map[string]bool)
	for _, claim := range s.claims {
		for _, nodeID := range claim.nodes {
			if gang, ok := owner[nodeID]; ok && gang != claim.gangKey {
				shared[nodeID] = true
			}
			owner[nodeID] = claim.gangKey
		}
	}
	for domain, claim := range s.claims {
		if !claim.pinned() && slices.ContainsFunc(claim.nodes, func(nodeID string) bool { return shared[nodeID] }) {
			s.dropClaimLocked(domain, claim, "Topology domain lease dropped for an overlap after rebuild")
		}
	}
}

func (s *topologyDomainLeaseStore) gcLocked() {
	now := s.now()
	for domain, claim := range s.claims {
		if claim.pinned() {
			continue
		}
		if claim.dropAfterUnpin || !claim.expireAt.After(now) {
			delete(s.claims, domain)
			klog.V(4).InfoS("Topology domain lease expired", "domain", domain, "group", claim.gangKey)
		}
	}
}
