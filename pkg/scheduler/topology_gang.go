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
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/topology"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

const (
	// maxTopologyGangSize bounds the capacity simulation performed for one
	// gang. Larger values are treated as malformed annotations so a typo cannot
	// turn one Filter call into an unbounded amount of device scoring.
	maxTopologyGangSize = 1024

	// maxTopologyGangSearchStates bounds the fallback search used when the
	// fast capacity match produces a concrete set that the device simulation
	// rejects. The fast path handles the ordinary case; the fallback only
	// explores alternative placements after a heterogeneous conflict.
	maxTopologyGangSearchStates = 65536
)

func topologyGangNeedsDistinctNodes(task *corev1.Pod) bool {
	if task == nil || task.Spec.Affinity == nil || task.Spec.Affinity.PodAntiAffinity == nil {
		return false
	}
	own := labels.Set(task.Labels)
	for _, term := range task.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if term.TopologyKey != corev1.LabelHostname || term.LabelSelector == nil {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
		if err != nil {
			continue
		}
		if selector.Matches(own) {
			return true
		}
	}
	return false
}

// topologyGangDomainContainsPlaced reports whether domain is the domain that
// holds every member already placed. A placed member outside the model, or one
// whose chain stops below level, cannot belong to that domain, so the domain is
// not a candidate.
func topologyGangDomainContainsPlaced(tree *topology.Tree, domain *topology.HyperNode, level int, placed []string) bool {
	for _, placedNode := range placed {
		// A gang anchored on a node outside the model has no domain that can
		// be proven to hold it. Fail closed instead of treating the node's own
		// tier 0 domain as a fit, which would let an unlabeled member anchor a
		// gang anywhere in the cluster.
		if !tree.InModel(placedNode) {
			return false
		}
		chain := tree.Chain(placedNode)
		if level >= len(chain) || chain[level] != domain {
			return false
		}
	}
	return true
}

// topologyGangMember is one member of a gang that still needs a node, with
// everything the capacity simulation needs to score it exactly as Filter will:
// its own device request, node policy, preferred node affinity and scoring weights.
type topologyGangMember struct {
	pod          *corev1.Pod
	resourceReqs device.PodDeviceRequests
	nodePolicy   string
	nodeAffinity *policy.PreferredNodeAffinity
	weights      util.DeviceScoringWeights
	distinct     bool
}

// topologyGangMembers resolves one member per slot the gang still has to place.
// A gang is not required to be homogeneous, so every member is described by its
// own Pod and device.Resourcereqs result instead of the request of the Pod that
// happens to be scheduled first. Members the job controller has not created yet
// are represented by the current Pod, which keeps the check conservative while
// a gang is still being rolled out.
func (s *Scheduler) topologyGangMembers(task *corev1.Pod, resourceReqs device.PodDeviceRequests, pending []*corev1.Pod, remaining int) ([]topologyGangMember, bool) {
	members := make([]topologyGangMember, 0, remaining)
	add := func(pod *corev1.Pod, reqs device.PodDeviceRequests) bool {
		weights, err := util.GetDeviceScoringWeightsByPod(pod)
		if err != nil {
			klog.ErrorS(err, "topology gang check skipped: invalid device scoring weights", "pod", klog.KObj(pod))
			return false
		}
		members = append(members, topologyGangMember{
			pod:          pod,
			resourceReqs: reqs,
			nodePolicy:   resolveNodeSchedulerPolicy(pod),
			nodeAffinity: resolvePreferredNodeAffinity(pod),
			weights:      weights,
			distinct:     topologyGangNeedsDistinctNodes(pod),
		})
		return true
	}
	if remaining <= 0 || !add(task, resourceReqs) {
		return nil, false
	}
	for _, pod := range pending {
		if len(members) >= remaining {
			break
		}
		if pod == nil || pod.UID == task.UID {
			continue
		}
		reqs, err := device.Resourcereqs(pod)
		if err != nil {
			klog.ErrorS(err, "topology gang check skipped: cannot read a gang member's device request", "pod", klog.KObj(pod))
			return nil, false
		}
		if !add(pod, reqs) {
			return nil, false
		}
	}
	for len(members) < remaining {
		if !add(task, resourceReqs) {
			return nil, false
		}
	}
	return members, true
}

// topologyGangNodeFit describes two different properties of one node:
// admits lists the members that fit on the node on their own, while capacity
// is how many members fit together when their allocations share the node.
// Keeping them separate matters for a heterogeneous gang: a 40-core member and
// an 80-core sibling can each fit on either of two 100-core nodes, but not both
// on one node. Matching must be able to put them on separate nodes even though
// the greedy simulation records only one shared-node slot.
type topologyGangNodeFit struct {
	admits   []int
	capacity int
}

// topologyGangMemberMatchesNode applies a sibling Pod runner's required
// node affinity and node selector to a candidate node. scoreNode does not
// evaluate these fields because the apiserver normally prefilters the Pod
// being scheduled; a pending sibling has not gone through that path yet.
func topologyGangMemberMatchesNode(pod *corev1.Pod, node *corev1.Node) bool {
	if pod == nil {
		return false
	}
	if node == nil {
		required := pod.Spec.Affinity
		return len(pod.Spec.NodeSelector) == 0 &&
			(required == nil || required.NodeAffinity == nil ||
				required.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil)
	}
	match, err := nodeaffinity.GetRequiredNodeAffinity(pod).Match(node)
	return err == nil && match
}

// topologyGangNodeAssignment computes the fit information for one node. Each
// member is scored with its own request and Pod context, exactly as Filter will
// score it, on private deep copies so the scheduler's live node cache is never
// modified. The admission pass scores each member against fresh usage; the
// capacity pass then greedily shares one simulated copy. Failed fits are
// remembered per Pod: slots the job controller has not created yet reuse the
// current Pod, and repeating the same failed placeholder cannot make it fit.
func (s *Scheduler) topologyGangNodeAssignment(nodeID string, usage *NodeUsage, members []topologyGangMember, placed []string) topologyGangNodeFit {
	if len(members) == 0 || usage == nil {
		return topologyGangNodeFit{}
	}
	limit := len(members)
	distinct := false
	for i := range members {
		if members[i].distinct {
			distinct = true
			break
		}
	}
	if distinct {
		if slices.Contains(placed, nodeID) {
			return topologyGangNodeFit{}
		}
		// A hostname anti-affinity keeps every sibling off this node too.
		limit = 1
	}

	fit := topologyGangNodeFit{admits: make([]int, 0, len(members))}
	admitted := make([]bool, len(members))
	fitsAlone := make(map[*corev1.Pod]bool, len(members))
	for i := range members {
		member := &members[i]
		if !topologyGangMemberMatchesNode(member.pod, usage.Node) {
			continue
		}
		if len(member.resourceReqs) == 0 {
			fit.admits = append(fit.admits, i)
			admitted[i] = true
			continue
		}
		canFit, seen := fitsAlone[member.pod]
		if !seen {
			result := s.scoreNode(nodeID, usage.DeepCopy(), member.resourceReqs, member.pod, member.nodePolicy, member.nodeAffinity, member.weights)
			canFit = result.err == nil && result.score != nil
			fitsAlone[member.pod] = canFit
		}
		if canFit {
			fit.admits = append(fit.admits, i)
			admitted[i] = true
		}
	}
	if distinct {
		if len(fit.admits) > 0 {
			fit.capacity = 1
		}
		return fit
	}

	simulated := usage.DeepCopy()
	failed := make(map[*corev1.Pod]struct{}, len(members))
	for i := range members {
		if fit.capacity >= limit {
			break
		}
		member := &members[i]
		if len(member.resourceReqs) == 0 {
			// A member that asks for no HAMi device still takes a slot but
			// cannot make the node smaller.
			fit.capacity++
			continue
		}
		if !admitted[i] {
			failed[member.pod] = struct{}{}
			continue
		}
		if _, ok := failed[member.pod]; ok {
			continue
		}
		result := s.scoreNode(nodeID, simulated, member.resourceReqs, member.pod, member.nodePolicy, member.nodeAffinity, member.weights)
		if result.err != nil || result.score == nil {
			failed[member.pod] = struct{}{}
			continue
		}
		fit.capacity++
		// scoreNode applies the allocation to simulated through applyPeakUsage,
		// so the next member already sees the reduced capacity.
	}
	return fit
}

// topologyGangNodeSetFits re-simulates one concrete assignment on a node. The
// greedy capacity count is useful for pruning, but a heterogeneous match can
// assign a different subset whose combined request does not fit. Verifying the
// actual set keeps hard mode all-or-nothing.
func (s *Scheduler) topologyGangNodeSetFits(nodeID string, usage *NodeUsage, members []topologyGangMember, assigned []int) bool {
	if usage == nil {
		return false
	}
	seen := make(map[int]struct{}, len(assigned))
	for _, index := range assigned {
		if index < 0 || index >= len(members) {
			return false
		}
		if !topologyGangMemberMatchesNode(members[index].pod, usage.Node) {
			return false
		}
		if _, duplicate := seen[index]; duplicate {
			return false
		}
		seen[index] = struct{}{}
		if len(assigned) > 1 && members[index].distinct {
			return false
		}
	}
	simulated := usage.DeepCopy()
	for _, index := range assigned {
		member := &members[index]
		if len(member.resourceReqs) == 0 {
			continue
		}
		result := s.scoreNode(nodeID, simulated, member.resourceReqs, member.pod, member.nodePolicy, member.nodeAffinity, member.weights)
		if result.err != nil || result.score == nil {
			return false
		}
	}
	return true
}

// applyTopologyGangFilter enforces all-or-nothing placement for a gang whose
// members must share one allowed topology domain. The incremental hard filter
// only looks at members that are already placed, so without this check the
// first Pod of a gang binds before anyone knows whether the rest can follow it.
// When no domain of tier <= highest can hold every remaining member, every
// candidate is rejected, which leaves the whole gang Pending instead of
// splitting it into Running and Pending members.
//
// A node is kept only when it belongs to at least one domain that contains all
// placed members and has enough remaining capacity for the whole gang. That is
// what stops the first Pod from landing in a domain that looks locally free but
// cannot hold the gang, for example a lone node in another rack when only one
// rack has room for both members.
func (s *Scheduler) applyTopologyGangFilter(plan *topologyPlan, task *corev1.Pod, resourceReqs device.PodDeviceRequests, nodes *map[string]*NodeUsage, failedNodes map[string]string, recordEvents bool) {
	if plan == nil || plan.mode != util.TopologyModeHard || plan.gangSize <= 1 || nodes == nil || len(*nodes) == 0 {
		return
	}
	remaining := plan.gangSize - plan.placedMembers
	if remaining <= 1 {
		// The incremental filter already checks the last member against the
		// placed ones; a single member has no group-wide choice left to make.
		return
	}
	tree := plan.view.tree
	if tree == nil {
		return
	}
	highest := plan.highest
	if highest == unlimitedTier {
		highest = tree.MaxTier()
	}
	members, ok := s.topologyGangMembers(task, resourceReqs, plan.pending, remaining)
	if !ok {
		return
	}

	assignments := make(map[string]topologyGangNodeFit, len(*nodes))
	for nodeID, usage := range *nodes {
		assignments[nodeID] = s.topologyGangNodeAssignment(nodeID, usage, members, plan.placed)
	}

	var reserved map[string]int
	if s.topologyDomainLease != nil {
		reserved = s.topologyDomainLease.ReservedByDomain(plan.group)
	}
	feasible, fittingDomains := topologyGangFeasibleNodes(tree, *nodes, assignments, plan.placed, highest, remaining, reserved,
		func(nodeID string, assigned []int) bool {
			return s.topologyGangNodeSetFits(nodeID, (*nodes)[nodeID], members, assigned)
		})
	for _, domain := range fittingDomains {
		klog.V(4).InfoS("topology gang domain fits", "pod", klog.KObj(task), "group", plan.group,
			"domain", domain, "remaining", remaining)
	}

	rejected := make([]string, 0, len(*nodes))
	for nodeID := range *nodes {
		if _, ok := feasible[nodeID]; ok {
			continue
		}
		delete(*nodes, nodeID)
		failedNodes[nodeID] = common.GenReason(map[string]int{common.GangTopologyNotFit: 1}, 1)
		rejected = append(rejected, nodeID)
		klog.V(4).InfoS("topology gang rejects node", "pod", klog.KObj(task), "node", nodeID,
			"highestTierAllowed", plan.highest, "gangSize", plan.gangSize, "remaining", remaining)
	}
	if len(*nodes) > 0 {
		s.claimFittingGangDomains(plan.group, remaining, fittingDomains)
	}
	if len(rejected) == 0 {
		return
	}
	klog.InfoS("topology gang constraint rejected nodes", "pod", klog.KObj(task), "group", plan.group,
		"highestTierAllowed", plan.highest, "gangSize", plan.gangSize, "remaining", remaining,
		"rejected", len(rejected), "remainingNodes", len(*nodes))
	// Only a rejection that leaves nothing to schedule is worth an event. The
	// all-or-nothing guarantee itself comes from the empty candidate set: the
	// caller then returns FailedNodes and reserves nothing.
	if recordEvents && len(*nodes) == 0 {
		s.recordFilteringFailures(task, map[string][]string{common.GangTopologyNotFit: rejected})
	}
}

// claimFittingGangDomains records Domain Lease claims so a second gang cannot
// pass the same read-only capacity check and strand the first.
func (s *Scheduler) claimFittingGangDomains(gangKey string, remaining int, fittingDomains []string) {
	if s == nil || s.topologyDomainLease == nil || remaining <= 0 {
		return
	}
	for _, domain := range fittingDomains {
		if !s.topologyDomainLease.TryClaim(domain, gangKey, remaining) {
			klog.V(4).InfoS("Topology domain lease claim lost a race", "domain", domain, "group", gangKey)
		}
	}
}

// topologyGangFeasibleNodes returns the candidate nodes that belong to at
// least one domain which contains every placed member and can assign every
// remaining member to a node in that domain. It is the pure core of the
// all-or-nothing check: assignments are supplied by the caller so that the
// domain arithmetic can be tested without a device inventory.
//
// Member 0 is the Pod currently being scheduled, so a candidate is retained
// only when pinning member 0 to that candidate still leaves a complete
// assignment for members 1..remaining-1. Summing per-node counts is not enough:
// two nodes that can each host only member 0 would otherwise appear to have
// room for a two-member gang even though member 1 fits nowhere.
//
// Levels are visited from the node upwards, but a domain of a deeper level is
// not automatically preferred: the result is a union, and a node survives when
// any allowed domain can hold the gang. The hard tier filter that runs next
// still rejects a node that is too far from the members already placed.
func topologyGangFeasibleNodes(tree *topology.Tree, candidates map[string]*NodeUsage, assignments map[string]topologyGangNodeFit, placed []string, highest, remaining int, reserved map[string]int, verifiers ...func(string, []int) bool) (map[string]struct{}, []string) {
	feasible := make(map[string]struct{})
	var fittingDomains []string
	if tree == nil || remaining <= 0 {
		return feasible, nil
	}
	var verify func(string, []int) bool
	if len(verifiers) > 0 {
		verify = topologyGangMemoizedVerifier(verifiers[0])
	}
	// One budget covers the unpinned check and every anchor in this filter
	// call, so a wide domain cannot multiply the fallback search by its nodes.
	budget := &topologyGangSearchBudget{}
	highest = min(highest, tree.MaxTier())
	for level := 0; level <= highest; level++ {
		domains := make(map[*topology.HyperNode][]string)
		for nodeID := range candidates {
			chain := tree.Chain(nodeID)
			if level >= len(chain) || chain[level] == nil {
				continue
			}
			domains[chain[level]] = append(domains[chain[level]], nodeID)
		}
		for domain, domainNodes := range domains {
			if !topologyGangDomainContainsPlaced(tree, domain, level, placed) {
				continue
			}
			domainCap := 0
			for _, nodeID := range domainNodes {
				domainCap += assignments[nodeID].capacity
			}
			if domainCap-reserved[domain.String()] < remaining {
				continue
			}
			domainFits := topologyGangBuildDomainFits(assignments, domainNodes, remaining)
			// An unpinned match is a necessary condition: when even the
			// whole domain cannot place every member, no anchor in it can.
			if _, ok := topologyGangDomainCanAssignWithin(domainNodes, domainFits, "", remaining, budget, verify); !ok {
				continue
			}
			hasAnchor := false
			for _, nodeID := range domainNodes {
				if !domainFits[nodeID].admits[0] {
					continue
				}
				if _, ok := topologyGangDomainCanAssignWithin(domainNodes, domainFits, nodeID, remaining, budget, verify); !ok {
					continue
				}
				feasible[nodeID] = struct{}{}
				hasAnchor = true
			}
			if hasAnchor {
				fittingDomains = append(fittingDomains, domain.String())
			}
		}
	}
	return feasible, fittingDomains
}

// topologyGangMemoizedVerifier canonicalizes member sets before both caching
// and verification. Device allocation is simulated in member-index order, which
// is the order the scheduler places a gang, so arriving at the same set through
// a different search order must not change the result.
func topologyGangMemoizedVerifier(verify func(string, []int) bool) func(string, []int) bool {
	cache := make(map[string]bool)
	return func(nodeID string, members []int) bool {
		canonical := slices.Clone(members)
		slices.Sort(canonical)
		key := topologyGangMemberSetKey(nodeID, canonical)
		if result, seen := cache[key]; seen {
			return result
		}
		result := verify(nodeID, canonical)
		cache[key] = result
		return result
	}
}

// topologyGangDomainFit is the per-domain form of topologyGangNodeFit. The
// admission flags are built once per domain so matching does not repeatedly
// scan the original member index slices.
type topologyGangDomainFit struct {
	admits   []bool
	capacity int
}

func topologyGangBuildDomainFits(assignments map[string]topologyGangNodeFit, nodes []string, members int) map[string]topologyGangDomainFit {
	fits := make(map[string]topologyGangDomainFit, len(nodes))
	for _, nodeID := range nodes {
		nodeFit := assignments[nodeID]
		admits := make([]bool, members)
		for _, member := range nodeFit.admits {
			if member >= 0 && member < members {
				admits[member] = true
			}
		}
		fits[nodeID] = topologyGangDomainFit{admits: admits, capacity: nodeFit.capacity}
	}
	return fits
}

// topologyGangAssignmentFits re-simulates every node assignment produced by the
// capacity matching. capacity is only a greedy count, so a heterogeneous match
// must not be accepted until its concrete member set has been checked.
func topologyGangAssignmentFits(assigned map[string][]int, verify func(string, []int) bool) bool {
	for nodeID, members := range assigned {
		if !verify(nodeID, members) {
			return false
		}
	}
	return true
}

// topologyGangDomainCanAssign returns the member assignment for a domain. An
// empty pinnedNode performs the unpinned feasibility check. A non-empty one
// reserves member 0 on that node first, then matches the remaining members.
// The fast matcher is a capacity-only bipartite match. If its concrete
// assignment does not pass the optional device verification, search alternative
// placements for the same anchor rather than rejecting a domain that can still
// hold the gang in a different partition.
func topologyGangDomainCanAssign(nodes []string, fits map[string]topologyGangDomainFit, pinnedNode string, remaining int, verifiers ...func(string, []int) bool) (map[string][]int, bool) {
	return topologyGangDomainCanAssignWithin(nodes, fits, pinnedNode, remaining, nil, verifiers...)
}

// topologyGangDomainCanAssignWithin is topologyGangDomainCanAssign with a
// caller-owned search budget. topologyGangFeasibleNodes shares one budget
// across all domains and anchors of a filter call.
func topologyGangDomainCanAssignWithin(nodes []string, fits map[string]topologyGangDomainFit, pinnedNode string, remaining int, budget *topologyGangSearchBudget, verifiers ...func(string, []int) bool) (map[string][]int, bool) {
	var verify func(string, []int) bool
	if len(verifiers) > 0 {
		verify = verifiers[0]
	}
	if budget == nil {
		budget = &topologyGangSearchBudget{}
	}
	assigned, matched := topologyGangDomainMatch(nodes, fits, pinnedNode, remaining)
	if matched && (verify == nil || topologyGangAssignmentFits(assigned, verify)) {
		return assigned, true
	}
	if verify == nil {
		return nil, false
	}
	// The fast matcher uses a greedy per-node capacity count, which is only
	// a lower bound for heterogeneous members. A capacity miss can therefore
	// still have a valid partition; let the verified search decide.
	return topologyGangDomainSearch(nodes, fits, pinnedNode, remaining, verify, budget)
}

// topologyGangDomainMatch is the fast capacity matcher. Each node may host at
// most the number of members its shared-usage simulation admitted, and an
// augmenting path lets a member displace another member from a node that is
// already full. Member 0 is pinned to its anchor and cannot be displaced.
func topologyGangDomainMatch(nodes []string, fits map[string]topologyGangDomainFit, pinnedNode string, remaining int) (map[string][]int, bool) {
	if remaining <= 0 {
		return nil, false
	}
	assigned := make(map[string][]int, len(nodes))
	capacity := make(map[string]int, len(nodes))
	for _, nodeID := range nodes {
		capacity[nodeID] = fits[nodeID].capacity
	}
	start := 0
	if pinnedNode != "" {
		pinned, ok := fits[pinnedNode]
		if !ok || pinned.capacity == 0 || !pinned.admits[0] {
			return nil, false
		}
		assigned[pinnedNode] = []int{0}
		start = 1
	}
	if remaining == 1 && pinnedNode != "" {
		return assigned, true
	}
	var assign func(member int, visited []bool) bool
	assign = func(member int, visited []bool) bool {
		for index, nodeID := range nodes {
			nodeFit := fits[nodeID]
			if visited[index] || member >= len(nodeFit.admits) || !nodeFit.admits[member] {
				continue
			}
			visited[index] = true
			if len(assigned[nodeID]) < capacity[nodeID] {
				assigned[nodeID] = append(assigned[nodeID], member)
				return true
			}
			for _, displaced := range slices.Clone(assigned[nodeID]) {
				if pinnedNode != "" && displaced == 0 {
					// Member 0 is the current Pod. It must stay on the anchor.
					continue
				}
				if !assign(displaced, visited) {
					continue
				}
				assigned[nodeID] = slices.DeleteFunc(assigned[nodeID], func(existing int) bool {
					return existing == displaced
				})
				assigned[nodeID] = append(assigned[nodeID], member)
				return true
			}
		}
		return false
	}
	for member := start; member < remaining; member++ {
		if !assign(member, make([]bool, len(nodes))) {
			return nil, false
		}
	}
	return assigned, true
}

// topologyGangDomainSearch explores alternative member-to-node assignments
// after concrete device verification rejects the fast match. Members are tried
// fewest-candidates-first to prune early, while each node set is verified in
// member-index order because that is the order the scheduler will place them.
func topologyGangDomainSearch(nodes []string, fits map[string]topologyGangDomainFit, pinnedNode string, remaining int, verify func(string, []int) bool, budget *topologyGangSearchBudget) (map[string][]int, bool) {
	if remaining <= 0 {
		return nil, false
	}
	if budget == nil {
		budget = &topologyGangSearchBudget{}
	}
	assigned := make(map[string][]int, len(nodes))
	start := 0
	if pinnedNode != "" {
		pinned, ok := fits[pinnedNode]
		if !ok || pinned.capacity == 0 || !pinned.admits[0] {
			return nil, false
		}
		assigned[pinnedNode] = []int{0}
		if !verify(pinnedNode, assigned[pinnedNode]) {
			return nil, false
		}
		start = 1
	}
	if start >= remaining {
		return assigned, true
	}

	type memberChoice struct {
		member int
		nodes  []string
	}
	choices := make([]memberChoice, 0, remaining-start)
	for member := start; member < remaining; member++ {
		candidateNodes := make([]string, 0, len(nodes))
		for _, nodeID := range nodes {
			nodeFit := fits[nodeID]
			if nodeFit.capacity > 0 && member < len(nodeFit.admits) && nodeFit.admits[member] {
				candidateNodes = append(candidateNodes, nodeID)
			}
		}
		if len(candidateNodes) == 0 {
			return nil, false
		}
		choices = append(choices, memberChoice{member: member, nodes: candidateNodes})
	}
	slices.SortStableFunc(choices, func(a, b memberChoice) int {
		if len(a.nodes) != len(b.nodes) {
			return len(a.nodes) - len(b.nodes)
		}
		return a.member - b.member
	})

	maxMembers := make(map[string]int, len(nodes))
	for _, nodeID := range nodes {
		maxMembers[nodeID] = topologyGangAdmittedCount(fits[nodeID])
	}

	var search func(index int) bool
	search = func(index int) bool {
		if index == len(choices) {
			return true
		}
		choice := choices[index]
		for _, nodeID := range choice.nodes {
			// capacity is a greedy lower bound, not an upper bound. The
			// verified search must be able to place a larger heterogeneous
			// subset, so bound by the number of members that node admits.
			if len(assigned[nodeID]) >= maxMembers[nodeID] {
				continue
			}
			if !budget.spend() {
				return false
			}
			previous := assigned[nodeID]
			next := append(slices.Clip(previous), choice.member)
			slices.Sort(next)
			if !verify(nodeID, next) {
				continue
			}
			assigned[nodeID] = next
			if search(index + 1) {
				return true
			}
			assigned[nodeID] = previous
		}
		return false
	}
	if !search(0) {
		return nil, false
	}
	return assigned, true
}

// topologyGangSearchBudget bounds the fallback searches of one gang filter
// call. Sharing it keeps a wide domain from multiplying the exponential search
// by its number of anchors. Once exhausted the search fails closed.
type topologyGangSearchBudget struct {
	attempts int
}

func (b *topologyGangSearchBudget) spend() bool {
	b.attempts++
	return b.attempts <= maxTopologyGangSearchStates
}

// topologyGangMemberSetKey builds a verifier cache key from a node and an
// already sorted member set. The caller sorts the set before verification so
// the cached result is independent of the order a search reached it.
func topologyGangMemberSetKey(nodeID string, members []int) string {
	var key strings.Builder
	key.WriteString(nodeID)
	for _, member := range members {
		key.WriteByte('|')
		key.WriteString(strconv.Itoa(member))
	}
	return key.String()
}

func topologyGangAdmittedCount(fit topologyGangDomainFit) int {
	count := 0
	for _, admitted := range fit.admits {
		if admitted {
			count++
		}
	}
	return count
}

// applyTopologyScore ranks the fitting nodes by how close they are to the nodes
// the group already occupies, so that a job stays inside the smallest domain
// that has room for it. The bonus follows the node policy's direction: binpack
// picks the highest score and spread the lowest, and both have to prefer the
// closer node for the group to stay together.
