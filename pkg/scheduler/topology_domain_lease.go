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
)

const (
	// defaultTopologyDomainLeaseTTL is how long an unconfirmed domain claim
	// lasts when a gang has filtered but has not yet bound a member. Claims
	// that survive at least one Bind become sticky and are only cleared by
	// Release once the gang is fully placed or abandoned.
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
	// Sticky claims are not dropped by TTL GC so an unfinished admitted gang
	// cannot lose its reserved slots to another gang.
	sticky bool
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
// when another live claim already holds domainKey or any related domain
// (ancestor/descendant overlap). remaining is absolute: the number of gang
// members still unbound. Filter owns that number so Bind does not decrement
// the same member twice. related must include domainKey and every overlapping
// domain key; when empty, only the literal domainKey is checked.
func (s *topologyDomainLeaseStore) TryClaim(domainKey, gangKey string, remaining int, related ...string) bool {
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
	for domain, claim := range s.claims {
		if claim.gangKey == gangKey || claim.remaining <= 0 {
			continue
		}
		if _, ok := relatedSet[domain]; ok {
			return false
		}
	}
	if existing := s.claims[domainKey]; existing != nil {
		if existing.gangKey != gangKey {
			return false
		}
		existing.remaining = remaining
		if !existing.sticky {
			existing.expireAt = s.now().Add(s.ttl)
		}
		return true
	}
	s.claims[domainKey] = &topologyDomainClaim{
		domainKey: domainKey,
		gangKey:   gangKey,
		remaining: remaining,
		expireAt:  s.now().Add(s.ttl),
	}
	klog.V(4).InfoS("Topology domain lease claimed", "domain", domainKey, "group", gangKey, "remaining", remaining)
	return true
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

func (s *topologyDomainLeaseStore) gcLocked() {
	now := s.now()
	for domain, claim := range s.claims {
		if claim.sticky {
			continue
		}
		if !claim.expireAt.After(now) {
			delete(s.claims, domain)
			klog.V(4).InfoS("Topology domain lease expired", "domain", domain, "group", claim.gangKey)
		}
	}
}
