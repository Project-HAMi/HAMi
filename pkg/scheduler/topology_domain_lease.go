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
	"sync"
	"time"

	"k8s.io/klog/v2"
)

const (
	// defaultTopologyDomainLeaseTTL is how long a domain claim lasts when a
	// gang has anchored but has not yet placed every remaining member.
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
// when another live claim already holds the domain.
func (s *topologyDomainLeaseStore) TryClaim(domainKey, gangKey string, remaining int) bool {
	if s == nil || domainKey == "" || gangKey == "" || remaining <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	if existing := s.claims[domainKey]; existing != nil {
		if existing.gangKey != gangKey {
			return false
		}
		// Refresh our own claim to the latest remaining demand.
		existing.remaining = remaining
		existing.expireAt = s.now().Add(s.ttl)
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

// Confirm places one member of gangKey: every claim owned by the gang loses one
// remaining slot, and empty claims are released.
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
		claim.remaining--
		if claim.remaining <= 0 {
			delete(s.claims, domain)
			klog.V(4).InfoS("Topology domain lease released after full placement",
				"domain", domain, "group", gangKey)
			continue
		}
		claim.expireAt = s.now().Add(s.ttl)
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

func (s *topologyDomainLeaseStore) gcLocked() {
	now := s.now()
	for domain, claim := range s.claims {
		if !claim.expireAt.After(now) {
			delete(s.claims, domain)
			klog.V(4).InfoS("Topology domain lease expired", "domain", domain, "group", claim.gangKey)
		}
	}
}
