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
	// binds counts in-flight Bind calls that passed ProtectBind. gcLocked
	// keeps the claim while a Bind is still running, even if the TTL elapses.
	binds int
	// nodes are the nodes this claim protected when it was created. They keep
	// overlap checks correct across topology rebuilds that rename domain keys.
	nodes []string
}

// topologyDomainLeaseStore is the in-memory Domain Lease for topology gangs.
type topologyDomainLeaseStore struct {
	mu     sync.Mutex
	claims map[string]*topologyDomainClaim // domainKey -> claim
	ttl    time.Duration
	now    func() time.Time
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
func (s *topologyDomainLeaseStore) ProtectBind(gangKey string) bool {
	if s == nil || gangKey == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	found := false
	for _, claim := range s.claims {
		if claim.gangKey != gangKey {
			continue
		}
		found = true
		claim.binds++
		claim.expireAt = s.now().Add(s.ttl)
	}
	return found
}

// UnprotectBind drops one in-flight Bind pin and renews the TTL so the claim
// still covers the remaining members after Bind returns.
func (s *topologyDomainLeaseStore) UnprotectBind(gangKey string) {
	if s == nil || gangKey == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, claim := range s.claims {
		if claim.gangKey != gangKey {
			continue
		}
		if claim.binds > 0 {
			claim.binds--
		}
		if claim.binds == 0 {
			claim.expireAt = s.now().Add(s.ttl)
		}
	}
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
		delete(s.claims, domain)
		klog.V(4).InfoS("Topology domain lease released", "domain", domain, "group", gangKey)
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
		delete(s.claims, domain)
		klog.V(4).InfoS("Topology domain lease unconfirmed release", "domain", domain, "group", gangKey)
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
		delete(s.claims, domain)
		klog.V(4).InfoS("Topology domain lease released unused domain", "domain", domain, "group", gangKey, "keep", keepDomain)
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
				delete(s.claims, domain)
				klog.V(4).InfoS("Topology domain lease dropped after membership change",
					"domain", domain, "group", claim.gangKey)
				continue
			}
			claim.nodes = append([]string(nil), currentNodes...)
			continue
		}
		remapped := topologyGangRemapDomain(index, claim.nodes)
		if remapped == "" || remapped == domain {
			delete(s.claims, domain)
			klog.V(4).InfoS("Topology domain lease dropped after rebuild", "domain", domain, "group", claim.gangKey)
			continue
		}
		moves = append(moves, move{from: domain, to: remapped, claim: claim})
	}
	for _, m := range moves {
		delete(s.claims, m.from)
		m.claim.domainKey = m.to
		if nodes := index[m.to]; len(nodes) > 0 {
			m.claim.nodes = append([]string(nil), nodes...)
		}
		if existing := s.claims[m.to]; existing != nil && existing.gangKey != m.claim.gangKey {
			// Two half placed gangs landed in one domain after a rebuild.
			// Keeping either exclusive claim would block both until the TTL.
			klog.V(4).InfoS("Topology domain lease remap conflict after rebuild", "from", m.from, "to", m.to, "group", m.claim.gangKey)
			delete(s.claims, m.to)
			continue
		}
		s.claims[m.to] = m.claim
		klog.V(4).InfoS("Topology domain lease remapped after rebuild", "from", m.from, "to", m.to, "group", m.claim.gangKey)
	}
}

func (s *topologyDomainLeaseStore) gcLocked() {
	now := s.now()
	for domain, claim := range s.claims {
		if claim.binds > 0 {
			continue
		}
		if !claim.expireAt.After(now) {
			delete(s.claims, domain)
			klog.V(4).InfoS("Topology domain lease expired", "domain", domain, "group", claim.gangKey)
		}
	}
}
