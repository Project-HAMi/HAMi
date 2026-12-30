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
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	resourcehelper "k8s.io/component-helpers/resource"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/topology"
	"github.com/Project-HAMi/HAMi/pkg/tracing"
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

	// maxTopologyGangJointRejections bounds how many complete assignments of
	// one Filter call may fail the joint check. A quota that is too small
	// fails every assignment, and Filter holds allocLock while it searches.
	maxTopologyGangJointRejections = 1024

	// maxTopologyGangSearchTime bounds the fallback searches of one Filter call,
	// which blocks every other Filter through allocLock meanwhile.
	maxTopologyGangSearchTime = 3 * time.Second
)

// errTopologyGangMembershipInvalid means a visible member cannot be scored,
// for example because its device request or scoring weights cannot be read.
// That is a real rejection, unlike a sibling that has not reached the cache yet.
var errTopologyGangMembershipInvalid = errors.New("topology gang membership is invalid")

// topologyGangWaitingError means other Pending members of the gang are not in
// the cache yet. Callers put it on the extender Error field and leave
// FailedNodes empty, so kube-scheduler retries the Pod. Recording the nodes as
// GangTopologyNotFit would mark the Pod Unschedulable and let a later sibling
// bind alone.
type topologyGangWaitingError struct {
	have int
	need int
}

func (e *topologyGangWaitingError) Error() string {
	return fmt.Sprintf("topology gang waiting for members have=%d need=%d", e.have, e.need)
}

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

func topologyGangRequestReadable(pod *corev1.Pod) bool {
	_, err := device.Resourcereqs(pod)
	return err == nil
}

// topologyGangKeepResources drops the extended resources of every container, or
// everything else a node has to provide.
func topologyGangKeepResources(spec *corev1.PodSpec, extended bool) {
	drop := func(name corev1.ResourceName, _ resource.Quantity) bool {
		return strings.Contains(string(name), "/") != extended
	}
	for _, ctrs := range [][]corev1.Container{spec.InitContainers, spec.Containers} {
		for i := range ctrs {
			maps.DeleteFunc(ctrs[i].Resources.Limits, drop)
			maps.DeleteFunc(ctrs[i].Resources.Requests, drop)
			if extended {
				ctrs[i].Ports = nil
			}
		}
	}
}

// topologyGangStandIn returns pod, or a copy with only its unreadable parts
// replaced: the device request by the one of the readable member, the scoring
// weights by the default. An unreadable member is refused by its own Filter, but the
// slot it leaves still belongs to the gang.
func topologyGangStandIn(pod, readable *corev1.Pod) *corev1.Pod {
	if !topologyGangRequestReadable(pod) {
		pod, readable = pod.DeepCopy(), readable.DeepCopy()
		topologyGangKeepResources(&pod.Spec, false)
		topologyGangKeepResources(&readable.Spec, true)
		// The two may differ in their containers, so none are matched up.
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, readable.Spec.InitContainers...)
		pod.Spec.Containers = append(pod.Spec.Containers, readable.Spec.Containers...)
	}
	if _, err := util.GetDeviceScoringWeightsByPod(pod); err != nil {
		pod = pod.DeepCopy()
		delete(pod.Annotations, util.DeviceScoringWeightsAnnotationKey)
	}
	return pod
}

// topologyGangMembers resolves one member per slot the gang still has to place.
// A gang is not required to be homogeneous, so every member is described by its
// own Pod and device.Resourcereqs result instead of the request of the Pod that
// happens to be scheduled first. Hard mode waits until every remaining member is
// visible: using the current Pod's request as a stand-in for an unknown sibling
// can prove a fit that the real sibling later fails. A short membership is
// topologyGangWaitingError. An unreadable request or illegal scoring weight is
// errTopologyGangMembershipInvalid.
func (s *Scheduler) topologyGangMembers(task *corev1.Pod, resourceReqs device.PodDeviceRequests, pending []*corev1.Pod, remaining int) ([]topologyGangMember, error) {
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
		return nil, errTopologyGangMembershipInvalid
	}
	for _, pod := range pending {
		if len(members) >= remaining {
			break
		}
		// A gated sibling cannot be scheduled yet, so it is still missing.
		if pod == nil || pod.UID == task.UID || len(pod.Spec.SchedulingGates) > 0 {
			continue
		}
		reqs, err := device.Resourcereqs(pod)
		if err != nil {
			klog.ErrorS(err, "topology gang check skipped: cannot read a gang member's device request", "pod", klog.KObj(pod))
			return nil, errTopologyGangMembershipInvalid
		}
		if !add(pod, reqs) {
			return nil, errTopologyGangMembershipInvalid
		}
	}
	if len(members) < remaining {
		waiting := &topologyGangWaitingError{have: len(members), need: remaining}
		klog.V(4).InfoS("topology gang waiting for members",
			"pod", klog.KObj(task), "have", waiting.have, "need", waiting.need)
		return nil, waiting
	}
	return members, nil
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
// node affinity, node selector, and hard taints to a candidate node. scoreNode
// does not evaluate these fields because the apiserver normally prefilters the
// Pod being scheduled; a pending sibling has not gone through that path yet.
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
	if err != nil || !match {
		return false
	}
	if _, untolerated := corev1helpers.FindMatchingUntoleratedTaint(
		klog.Background(),
		node.Spec.Taints,
		pod.Spec.Tolerations,
		func(taint *corev1.Taint) bool {
			return taint.Effect == corev1.TaintEffectNoSchedule ||
				taint.Effect == corev1.TaintEffectNoExecute
		},
		true,
	); untolerated {
		return false
	}
	return true
}

// topologyGangAntiAffinityMatches reports whether pod's required hostname
// anti-affinity selects other.
func (s *Scheduler) topologyGangAntiAffinityMatches(pod, other *corev1.Pod) bool {
	if pod == nil || other == nil || pod.Spec.Affinity == nil || pod.Spec.Affinity.PodAntiAffinity == nil {
		return false
	}
	otherLabels := labels.Set(other.Labels)
	for _, term := range pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if term.TopologyKey != corev1.LabelHostname || term.LabelSelector == nil {
			continue
		}
		if !s.topologyGangAntiAffinityTermApplies(term, pod.Namespace, other.Namespace) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
		if err != nil {
			continue
		}
		if selector.Matches(otherLabels) {
			return true
		}
	}
	return false
}

// topologyGangAntiAffinityTermApplies mirrors kube-scheduler namespace scoping
// for PodAffinityTerm: empty Namespaces with a nil NamespaceSelector defaults
// to the pod's own namespace; otherwise Namespaces and NamespaceSelector are
// unioned. An unavailable namespace is a non-match for a non-empty selector.
func (s *Scheduler) topologyGangAntiAffinityTermApplies(term corev1.PodAffinityTerm, podNS, otherNS string) bool {
	if len(term.Namespaces) == 0 && term.NamespaceSelector == nil {
		return otherNS == podNS
	}
	if slices.Contains(term.Namespaces, otherNS) {
		return true
	}
	if term.NamespaceSelector == nil {
		return false
	}
	selector, err := metav1.LabelSelectorAsSelector(term.NamespaceSelector)
	if err == nil && selector.Empty() {
		return true
	}
	if s.namespaceLister == nil || (s.namespaceSynced != nil && !s.namespaceSynced()) {
		return false
	}
	if err != nil {
		return true
	}
	namespace, err := s.namespaceLister.Get(otherNS)
	if err != nil {
		return false
	}
	return selector.Matches(labels.Set(namespace.Labels))
}

// topologyGangAntiAffinityConflicts is true when either Pod's required
// hostname anti-affinity selects the other, or both need the same host port.
func (s *Scheduler) topologyGangAntiAffinityConflicts(a, b *corev1.Pod) bool {
	if a == nil || b == nil || a == b {
		return false
	}
	return s.topologyGangAntiAffinityMatches(a, b) || s.topologyGangAntiAffinityMatches(b, a) || topologyGangHostPortsConflict(a, b)
}

func topologyGangHostPortsConflict(a, b *corev1.Pod) bool {
	anyIP := func(ip string) bool { return ip == "" || ip == "0.0.0.0" || ip == "::" }
	protocol := func(p corev1.ContainerPort) corev1.Protocol { return cmp.Or(p.Protocol, corev1.ProtocolTCP) }
	others := topologyGangHostPorts(b)
	return slices.ContainsFunc(topologyGangHostPorts(a), func(port corev1.ContainerPort) bool {
		return slices.ContainsFunc(others, func(other corev1.ContainerPort) bool {
			return port.HostPort == other.HostPort && protocol(port) == protocol(other) &&
				(port.HostIP == other.HostIP || anyIP(port.HostIP) || anyIP(other.HostIP))
		})
	})
}

func topologyGangHostPorts(pod *corev1.Pod) []corev1.ContainerPort {
	var out []corev1.ContainerPort
	add := func(ctr *corev1.Container) {
		for _, port := range ctr.Ports {
			if port.HostPort > 0 {
				out = append(out, port)
			}
		}
	}
	for i := range pod.Spec.Containers {
		add(&pod.Spec.Containers[i])
	}
	for i := range pod.Spec.InitContainers {
		if util.IsSidecarContainer(&pod.Spec.InitContainers[i]) {
			add(&pod.Spec.InitContainers[i])
		}
	}
	return out
}

// topologyGangNodeAssignment computes the fit information for one node. Each
// member is scored with its own request and Pod context, exactly as Filter will
// score it, on private deep copies so the scheduler's live node cache is never
// modified. The admission pass scores each member against fresh usage; the
// capacity pass then greedily shares one simulated copy. Failed fits are
// remembered per Pod: slots the job controller has not created yet reuse the
// current Pod, and repeating the same failed placeholder cannot make it fit.
func (s *Scheduler) topologyGangNodeAssignment(nodeID string, usage *NodeUsage, members []topologyGangMember, nodePods []*corev1.Pod) topologyGangNodeFit {
	if len(members) == 0 || usage == nil {
		return topologyGangNodeFit{}
	}
	fit := topologyGangNodeFit{admits: make([]int, 0, len(members))}
	admitted := make([]bool, len(members))
	fitsAlone := make(map[*corev1.Pod]bool, len(members))
	baseUsed, basePods := topologyGangSumRequests(nodePods), len(nodePods)
	for i := range members {
		member := &members[i]
		if !topologyGangMemberMatchesNode(member.pod, usage.Node) {
			continue
		}
		blocked := false
		for _, placed := range nodePods {
			if s.topologyGangAntiAffinityConflicts(member.pod, placed) {
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		if !topologyGangNativeFits(usage.Node, baseUsed, basePods, member.pod) {
			continue
		}
		if len(member.resourceReqs) == 0 {
			fit.admits = append(fit.admits, i)
			admitted[i] = true
			continue
		}
		canFit, seen := fitsAlone[member.pod]
		if !seen {
			result := s.scoreNode(nodeID, usage.copyForScoring(), member.resourceReqs, member.pod, member.nodePolicy, member.nodeAffinity, member.weights)
			canFit = result.err == nil && result.score != nil
			fitsAlone[member.pod] = canFit
		}
		if canFit {
			fit.admits = append(fit.admits, i)
			admitted[i] = true
		}
	}

	simulated := usage.copyForScoring()
	failed := make(map[*corev1.Pod]struct{}, len(members))
	packed := slices.Clone(nodePods)
	used, podCount := cloneResourceList(baseUsed), basePods
	for i := range members {
		member := &members[i]
		if len(member.resourceReqs) == 0 {
			conflict := false
			for _, other := range packed {
				if s.topologyGangAntiAffinityConflicts(member.pod, other) {
					conflict = true
					break
				}
			}
			if conflict || !topologyGangNativeFits(usage.Node, used, podCount, member.pod) {
				continue
			}
			fit.capacity++
			packed = append(packed, member.pod)
			used = topologyGangAddRequests(used, topologyGangPodRequests(member.pod))
			podCount++
			continue
		}
		if !admitted[i] {
			failed[member.pod] = struct{}{}
			continue
		}
		if _, ok := failed[member.pod]; ok {
			continue
		}
		conflict := false
		for _, other := range packed {
			if s.topologyGangAntiAffinityConflicts(member.pod, other) {
				conflict = true
				break
			}
		}
		if conflict || !topologyGangNativeFits(usage.Node, used, podCount, member.pod) {
			continue
		}
		result := s.scoreNode(nodeID, simulated, member.resourceReqs, member.pod, member.nodePolicy, member.nodeAffinity, member.weights)
		if result.err != nil || result.score == nil {
			failed[member.pod] = struct{}{}
			continue
		}
		fit.capacity++
		packed = append(packed, member.pod)
		used = topologyGangAddRequests(used, topologyGangPodRequests(member.pod))
		podCount++
		// scoreNode applies the allocation to simulated through applyPeakUsage,
		// so the next member already sees the reduced capacity.
	}
	return fit
}

// topologyGangNodeSetFits re-simulates one concrete assignment on a node. The
// greedy capacity count is useful for pruning, but a heterogeneous match can
// assign a different subset whose combined request does not fit. Verifying the
// actual set keeps hard mode all-or-nothing.
func (s *Scheduler) topologyGangNodeSetFits(nodeID string, usage *NodeUsage, members []topologyGangMember, assigned []int, nodePods []*corev1.Pod) bool {
	if usage == nil {
		return false
	}
	seen := make(map[int]struct{}, len(assigned))
	assignedPods := make([]*corev1.Pod, 0, len(assigned))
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
		assignedPods = append(assignedPods, members[index].pod)
	}
	for i := range assignedPods {
		for j := i + 1; j < len(assignedPods); j++ {
			if s.topologyGangAntiAffinityConflicts(assignedPods[i], assignedPods[j]) {
				return false
			}
		}
		for _, placed := range nodePods {
			if s.topologyGangAntiAffinityConflicts(assignedPods[i], placed) {
				return false
			}
		}
	}
	simulated := usage.copyForScoring()
	used, podCount := topologyGangSumRequests(nodePods), len(nodePods)
	for _, index := range assigned {
		member := &members[index]
		if !topologyGangNativeFits(usage.Node, used, podCount, member.pod) {
			return false
		}
		used = topologyGangAddRequests(used, topologyGangPodRequests(member.pod))
		podCount++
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

func topologyGangPodKey(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	if pod.UID != "" {
		return string(pod.UID)
	}
	return pod.Namespace + "/" + pod.Name
}

// topologyGangNodePods groups every Pod that occupies a node by that node. It
// covers the informer, the reservations of this scheduler, and the placed gang
// members. A terminating Pod still counts, as it does in kube-scheduler.
func (s *Scheduler) topologyGangNodePods(task *corev1.Pod, placed []*corev1.Pod, ignore map[k8stypes.UID]struct{}) map[string][]*corev1.Pod {
	out := make(map[string][]*corev1.Pod)
	seen := map[string]struct{}{topologyGangPodKey(task): {}}
	add := func(nodeID string, pod *corev1.Pod) {
		if pod == nil || nodeID == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			return
		}
		if _, ignored := ignore[pod.UID]; ignored {
			return
		}
		key := topologyGangPodKey(pod)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out[nodeID] = append(out[nodeID], pod)
	}
	for _, pod := range placed {
		add(pod.Spec.NodeName, pod)
	}
	if s.podLister != nil {
		pods, err := s.podLister.List(labels.Everything())
		if err != nil {
			klog.ErrorS(err, "Failed to list pods for the topology gang check")
		}
		for _, pod := range pods {
			add(pod.Spec.NodeName, pod)
		}
	}
	for _, info := range s.podManager.ListPodsInfo() {
		add(info.NodeID, info.Pod)
	}
	return out
}

func topologyGangSumRequests(pods []*corev1.Pod) corev1.ResourceList {
	used := corev1.ResourceList{}
	for _, pod := range pods {
		// A resident can still hold its previous allocation during a resize.
		if pod != nil {
			used = topologyGangAddRequests(used, existingPodRequests(pod))
		}
	}
	return used
}

// useLiveNodes swaps in the informer's labels, spec and status. The cached Node
// is refreshed only when its devices change, so its taints can be outdated. A
// resource that only some nodes advertise counts as zero on the others.
func (s *Scheduler) useLiveNodes(usages map[string]*NodeUsage) {
	advertised := make(map[corev1.ResourceName]struct{})
	for nodeID, usage := range usages {
		if usage == nil || usage.Node == nil {
			continue
		}
		node := *usage.Node
		if s.nodeLister != nil {
			if live, err := s.nodeLister.Get(nodeID); err == nil {
				node.Labels, node.Spec, node.Status = live.Labels, live.Spec, live.Status
			}
		}
		current := *usage
		current.Node = &node
		usages[nodeID] = &current
		for name := range node.Status.Allocatable {
			advertised[name] = struct{}{}
		}
	}
	for _, usage := range usages {
		if usage == nil || usage.Node == nil || len(usage.Node.Status.Allocatable) == 0 {
			continue
		}
		allocatable := maps.Clone(usage.Node.Status.Allocatable)
		for name := range advertised {
			if _, ok := allocatable[name]; !ok {
				allocatable[name] = resource.Quantity{}
			}
		}
		usage.Node.Status.Allocatable = allocatable
	}
}

func topologyGangPodRequests(pod *corev1.Pod) corev1.ResourceList {
	if pod == nil {
		return corev1.ResourceList{}
	}
	return resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{})
}

func topologyGangAddRequests(dst, src corev1.ResourceList) corev1.ResourceList {
	if len(src) == 0 {
		if dst == nil {
			return corev1.ResourceList{}
		}
		return dst
	}
	if dst == nil {
		dst = corev1.ResourceList{}
	}
	for name, qty := range src {
		if qty.IsZero() {
			continue
		}
		next := dst[name]
		next.Add(qty)
		dst[name] = next
	}
	return dst
}

func cloneResourceList(in corev1.ResourceList) corev1.ResourceList {
	out := make(corev1.ResourceList, len(in))
	maps.Copy(out, in)
	return out
}

// topologyGangNativeFits reports whether pod's CPU, memory, ephemeral storage,
// and extended resources fit on node after used. A node with no allocatable
// status is treated as unconstrained so device-only unit fixtures stay valid.
func topologyGangNativeFits(node *corev1.Node, used corev1.ResourceList, podCount int, pod *corev1.Pod) bool {
	if node == nil || len(node.Status.Allocatable) == 0 {
		return true
	}
	req := topologyGangPodRequests(pod)
	for name, want := range req {
		alloc, ok := node.Status.Allocatable[name]
		if want.IsZero() {
			continue
		}
		if !ok {
			// useLiveNodes lists a resource as zero when another node has it, so
			// no node has this one. HAMi's own resources are left to the device fit.
			if strings.HasPrefix(string(name), corev1.ResourceHugePagesPrefix) ||
				strings.Contains(string(name), "/") && !deviceResourceNames()[string(name)] {
				return false
			}
			continue
		}
		have := used[name]
		have.Add(want)
		if have.Cmp(alloc) > 0 {
			return false
		}
	}
	if alloc, ok := node.Status.Allocatable[corev1.ResourcePods]; ok && alloc.Cmp(*resource.NewQuantity(int64(podCount+1), resource.DecimalSI)) < 0 {
		return false
	}
	return true
}

type remoteFleetUse struct {
	count int64
	mem   int64
	cores int64
}

func remoteDeviceType(typ string) bool {
	return typ == remotegpu.RemoteGPUDevice || typ == remotegpu.RemoteGPUCommonWord
}

func recordRemoteFleet(fleet map[string]remoteFleetUse, pod *corev1.Pod, devices device.PodDevices) {
	for typ, rows := range devices {
		if !remoteDeviceType(typ) {
			continue
		}
		// Carry the same per-card peak as a live booking to other client
		// nodes. Ordinary init containers release their shares before apps run.
		if len(pod.Spec.InitContainers) > 0 {
			rows = device.CollapseInitContainerUsage(pod, device.PodDevices{typ: rows})[typ]
		}
		for _, row := range rows {
			for _, dev := range row {
				if dev.UUID == "" {
					continue
				}
				use := fleet[dev.UUID]
				use.count += max(dev.Slots, 1)
				use.mem += dev.Usedmem
				use.cores += dev.Usedcores
				fleet[dev.UUID] = use
			}
		}
	}
}

func applyRemoteFleet(usage *NodeUsage, fleet map[string]remoteFleetUse) {
	if usage == nil || len(fleet) == 0 {
		return
	}
	for _, dl := range usage.Devices.DeviceLists {
		if dl == nil || dl.Device == nil || !remoteDeviceType(dl.Device.Type) {
			continue
		}
		use, ok := fleet[dl.Device.ID]
		if !ok {
			continue
		}
		dl.Device.Used += use.count
		dl.Device.Usedmem += use.mem
		dl.Device.Usedcores += use.cores
	}
}

// openGangQuota opens a quota simulation for private copies of gang members and
// takes out the bound victims a Preempt call simulates away.
func (s *Scheduler) openGangQuota(pods []*corev1.Pod, ignore map[k8stypes.UID]struct{}) *device.HypotheticalUsage {
	quota := s.quotaManager.OpenHypothetical(pods...)
	if len(ignore) == 0 || s.podManager == nil {
		return quota
	}
	for _, info := range s.podManager.ListPodsInfo() {
		if info == nil || info.Pod == nil || info.Spec.NodeName == "" || info.Namespace != pods[0].Namespace {
			continue
		}
		if _, victim := ignore[info.UID]; victim {
			quota.Exclude(info.Pod)
		}
	}
	return quota
}

// topologyGangJointFits re-simulates a whole assignment in one quota session
// and carries RemoteGPU consumption across nodes. Independent per-node copies
// would otherwise admit two members onto one remote card, and each member
// would see the live quota instead of the gang's combined request.
func (s *Scheduler) topologyGangJointFits(usages map[string]*NodeUsage, members []topologyGangMember, assigned map[string][]int, ignore map[k8stypes.UID]struct{}) bool {
	if s == nil || len(assigned) == 0 {
		return false
	}
	pods := make([]*corev1.Pod, len(members))
	for i := range members {
		pods[i] = members[i].pod.DeepCopy()
	}
	var quota *device.HypotheticalUsage
	if s.quotaManager != nil {
		quota = s.openGangQuota(pods, ignore)
		defer quota.Close()
	}
	fleet := make(map[string]remoteFleetUse)
	for _, nodeID := range slices.Sorted(maps.Keys(assigned)) {
		usage := usages[nodeID]
		if usage == nil {
			return false
		}
		simulated := usage.copyForScoring()
		applyRemoteFleet(simulated, fleet)
		indexes := slices.Clone(assigned[nodeID])
		slices.Sort(indexes)
		for _, index := range indexes {
			if index < 0 || index >= len(members) {
				return false
			}
			member := &members[index]
			if len(member.resourceReqs) == 0 {
				continue
			}
			result := s.scoreNode(nodeID, simulated, member.resourceReqs, pods[index], member.nodePolicy, member.nodeAffinity, member.weights)
			if result.err != nil || result.score == nil {
				return false
			}
			if quota != nil {
				quota.Add(pods[index], result.score.Devices)
			}
			recordRemoteFleet(fleet, pods[index], result.score.Devices)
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
//
// A gang whose other members are not cached yet returns topologyGangWaitingError
// and leaves the candidate set untouched. Callers must pass that error through
// instead of turning an empty node list into FailedNodes.
func (s *Scheduler) applyTopologyGangFilter(plan *topologyPlan, task *corev1.Pod, resourceReqs device.PodDeviceRequests, nodes *map[string]*NodeUsage, failedNodes map[string]string, recordEvents bool, claimLease bool) error {
	if plan == nil || plan.mode != util.TopologyModeHard || plan.gangSize <= 1 || nodes == nil || len(*nodes) == 0 {
		return nil
	}
	remaining := plan.gangSize - plan.placedMembers
	if remaining <= 0 || (remaining == 1 && plan.highest == unlimitedTier) {
		// No choice is left to check, so an earlier admission no longer counts.
		if claimLease {
			delete(s.topologyGangLeaseAdmitted, task.UID)
		}
		return nil
	}
	tree := plan.view.tree
	if tree == nil {
		return nil
	}
	highest := plan.highest
	if highest == unlimitedTier {
		highest = tree.MaxTier()
	}
	members, err := s.topologyGangMembers(task, resourceReqs, plan.pending, remaining)
	if err != nil {
		if waiting, ok := errors.AsType[*topologyGangWaitingError](err); ok {
			return waiting
		}
		// An unreadable member must fail closed: leaving candidates open would
		// let the current Pod bind without a proven gang.
		rejected := make([]string, 0, len(*nodes))
		for nodeID := range *nodes {
			delete(*nodes, nodeID)
			failedNodes[nodeID] = common.GenReason(map[string]int{common.GangTopologyNotFit: 1}, 1)
			rejected = append(rejected, nodeID)
		}
		if recordEvents {
			s.recordFilteringFailures(task, map[string][]string{common.GangTopologyNotFit: rejected})
		}
		return nil
	}

	if len(plan.view.ignore) > 0 && s.quotaManager != nil {
		// The per-node checks below score each member on its own, so they need
		// the quota the victims give back as well.
		pods := make([]*corev1.Pod, len(members))
		for i := range members {
			pods[i] = members[i].pod.DeepCopy()
			members[i].pod = pods[i]
		}
		quota := s.openGangQuota(pods, plan.view.ignore)
		defer quota.Close()
	}

	anchors := make(map[string]struct{}, len(*nodes))
	for nodeID := range *nodes {
		anchors[nodeID] = struct{}{}
	}
	searchNodes := s.topologyGangSearchNodes(plan, task, *nodes, highest)
	s.useLiveNodes(searchNodes)
	var nodePods map[string][]*corev1.Pod
	if remaining > 1 {
		// kube-scheduler checks the current Pod itself, and only it knows which
		// victims a preemption would remove.
		nodePods = s.topologyGangNodePods(task, plan.placedPods, plan.view.ignore)
	}
	assignments := make(map[string]topologyGangNodeFit, len(searchNodes))
	for nodeID, usage := range searchNodes {
		assignments[nodeID] = s.topologyGangNodeAssignment(nodeID, usage, members, nodePods[nodeID])
	}

	var reserved map[string]int
	if s.topologyDomainLease != nil {
		reserved = s.topologyDomainLease.ReservedByDomain(plan.group)
	}
	_, domainAnchors := topologyGangFeasibleNodes(tree, searchNodes, assignments, plan.placed, highest, remaining, reserved,
		&topologyGangSearchBudget{
			classes: topologyGangMemberClasses(members),
			joint: func(assigned map[string][]int) bool {
				return s.topologyGangJointFits(searchNodes, members, assigned, plan.view.ignore)
			},
		},
		func(nodeID string, assigned []int) bool {
			return s.topologyGangNodeSetFits(nodeID, searchNodes[nodeID], members, assigned, nodePods[nodeID])
		})
	// Keep each domain's own pinned-verified anchors, restricted to the
	// extender-provided set. A domain stays only when at least one of its
	// verified anchors survives that intersection.
	survivingAnchors := make(map[string]map[string]struct{}, len(domainAnchors))
	fittingDomains := make([]string, 0, len(domainAnchors))
	for domain, nodes := range domainAnchors {
		kept := make(map[string]struct{})
		for _, nodeID := range nodes {
			if _, ok := anchors[nodeID]; ok {
				kept[nodeID] = struct{}{}
			}
		}
		if len(kept) == 0 {
			continue
		}
		survivingAnchors[domain] = kept
		fittingDomains = append(fittingDomains, domain)
	}
	fittingDomains = topologyGangLowestTierDomains(fittingDomains)
	allowedAnchors := make(map[string]struct{})
	lowestSurviving := make(map[string]map[string]struct{}, len(fittingDomains))
	for _, domain := range fittingDomains {
		lowestSurviving[domain] = survivingAnchors[domain]
		for nodeID := range survivingAnchors[domain] {
			allowedAnchors[nodeID] = struct{}{}
		}
	}

	rejected := make([]string, 0, len(*nodes))
	for nodeID := range *nodes {
		if _, ok := allowedAnchors[nodeID]; ok {
			continue
		}
		delete(*nodes, nodeID)
		failedNodes[nodeID] = common.GenReason(map[string]int{common.GangTopologyNotFit: 1}, 1)
		rejected = append(rejected, nodeID)
		klog.V(4).InfoS("topology gang rejects node", "pod", klog.KObj(task), "node", nodeID,
			"highestTierAllowed", plan.highest, "gangSize", plan.gangSize, "remaining", remaining)
	}
	if claimLease && len(*nodes) > 0 {
		claimed := s.claimFittingGangDomains(tree, plan.group, remaining, fittingDomains)
		if len(claimed) == 0 {
			// A lost lease race must not return nodes the gang no longer holds.
			for nodeID := range *nodes {
				delete(*nodes, nodeID)
				failedNodes[nodeID] = common.GenReason(map[string]int{common.GangTopologyNotFit: 1}, 1)
				rejected = append(rejected, nodeID)
			}
		} else {
			allowed := lowestSurviving[claimed[0]]
			for nodeID := range *nodes {
				if _, ok := allowed[nodeID]; ok {
					continue
				}
				delete(*nodes, nodeID)
				failedNodes[nodeID] = common.GenReason(map[string]int{common.GangTopologyNotFit: 1}, 1)
				rejected = append(rejected, nodeID)
			}
			if len(*nodes) > 0 && task != nil {
				// Remember this Filter admission so Bind still ProtectBind if
				// the topology view is cleared before Bind runs.
				s.markTopologyGangLeaseAdmitted(task.UID, plan.group)
			}
		}
	}
	if len(rejected) == 0 {
		return nil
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
	return nil
}

// applyTopologyGangHoldView keeps ordinary Pods from taking the last device slots a
// hard gang still needs. Surplus capacity in the claimed domain stays usable.
func (s *Scheduler) applyTopologyGangHoldView(task *corev1.Pod, nodes *map[string]*NodeUsage, failedNodes map[string]string, recordEvents bool, view *topologyView) {
	if s == nil || nodes == nil || len(*nodes) == 0 || s.topologyDomainLease == nil || task == nil {
		return
	}
	need := topologyPodDeviceNums(task)
	if need <= 0 {
		return
	}
	if view == nil || view.tree == nil {
		return
	}
	claims := s.topologyDomainLease.ForeignClaims(topologyGroupKey(task))
	if len(claims) == 0 {
		return
	}
	usage := s.topologyGangHoldUsage(task, *nodes, claims, view.ignore)
	s.useLiveNodes(usage)
	liveDemand := make(map[string]topologyGangHoldDemand, len(claims))
	nodePods := s.topologyGangNodePods(task, nil, view.ignore)
	for _, claim := range claims {
		if _, ok := liveDemand[claim.gangKey]; ok {
			continue
		}
		demand := s.topologyClaimLiveDemand(claim.gangKey)
		demand.nodePods, demand.ignore = nodePods, view.ignore
		liveDemand[claim.gangKey] = demand
	}
	rejected := make([]string, 0)
	for nodeID := range *nodes {
		if s.topologyGangHoldAllows(view.tree, usage, claims, liveDemand, task, nodeID) {
			continue
		}
		delete(*nodes, nodeID)
		failedNodes[nodeID] = common.GenReason(map[string]int{common.GangTopologyNotFit: 1}, 1)
		rejected = append(rejected, nodeID)
	}
	if len(rejected) == 0 {
		return
	}
	klog.InfoS("Topology gang hold rejected nodes", "pod", klog.KObj(task), "rejected", len(rejected), "remaining", len(*nodes))
	if recordEvents && len(*nodes) == 0 {
		s.recordFilteringFailures(task, map[string][]string{common.GangTopologyNotFit: rejected})
	}
}

func (s *Scheduler) topologyGangHoldUsage(task *corev1.Pod, candidates map[string]*NodeUsage, claims []topologyForeignClaim, ignore map[k8stypes.UID]struct{}) map[string]*NodeUsage {
	usage := make(map[string]*NodeUsage, len(candidates))
	maps.Copy(usage, candidates)
	need := make([]string, 0)
	seen := make(map[string]struct{}, len(candidates))
	for nodeID := range candidates {
		seen[nodeID] = struct{}{}
	}
	for _, claim := range claims {
		for _, nodeID := range claim.nodes {
			if _, ok := seen[nodeID]; ok {
				continue
			}
			seen[nodeID] = struct{}{}
			need = append(need, nodeID)
		}
	}
	if len(need) == 0 {
		return usage
	}
	var podsInfo []*device.PodInfo
	if s.podManager != nil {
		podsInfo = append(podsInfo, s.podManager.ListPodsInfo()...)
	}
	if task != nil {
		podsInfo = append(podsInfo, s.nominatedReservations(task)...)
	}
	extra, _, _, err := s.nodesUsageFrom(&need, task, podsInfo, ignore)
	if err != nil || extra == nil {
		return usage
	}
	for nodeID, node := range *extra {
		if node != nil {
			usage[nodeID] = node
		}
	}
	return usage
}

// topologyGangHoldDemand is what a claimed gang still has to place. members
// has one Pod per open slot; a slot whose Pod does not exist yet is stood in
// for by the live member with the largest request.
type topologyGangHoldDemand struct {
	byType  map[string]int
	members []*corev1.Pod
	known   bool
	// nodePods are the Pods on each node, for the members' anti-affinity.
	nodePods map[string][]*corev1.Pod
	// ignore are the victims a Preempt call simulates away.
	ignore map[k8stypes.UID]struct{}
	// trials caches by claimed domain where the members go without the Pod being
	// scheduled, nil when they do not fit. That Pod can only be in their way on
	// a node they take, so the others cost no trial.
	trials map[string]*topologyGangTrial
}

// topologyGangMaxFreshTrials bounds the time one Filter call spends on a large gang.
const topologyGangMaxFreshTrials = 8

// topologyGangTrial is a trial placement on private copies of the nodes.
type topologyGangTrial struct {
	usage map[string]*NodeUsage
	pods  map[string][]*corev1.Pod
	// retries is how many nodes can still get a fresh trial. Each costs a whole
	// placement, and only members that differ can fit in another order.
	retries int
}

func (s *Scheduler) topologyGangHoldAllows(tree *topology.Tree, usage map[string]*NodeUsage, claims []topologyForeignClaim, liveDemand map[string]topologyGangHoldDemand, task *corev1.Pod, nodeID string) bool {
	consumed := topologyPodDeviceDemand(task)
	for _, claim := range claims {
		if !topologyClaimCoversNode(tree, claim, nodeID) {
			continue
		}
		freeByType := map[string]int{}
		free := 0
		for _, domainNode := range claim.nodes {
			for typ, count := range topologyGangFreeExclusiveByType(usage[domainNode]) {
				freeByType[typ] += count
				free += count
			}
		}
		remainingByType := map[string]int{}
		remaining := claim.remaining
		if live, ok := liveDemand[claim.gangKey]; ok && live.known {
			remainingByType = live.byType
			remaining = 0
			for _, count := range remainingByType {
				remaining += count
			}
		}
		if len(remainingByType) == 0 {
			need := 0
			for _, count := range consumed {
				need += count
			}
			if free-need < remaining {
				return false
			}
			continue
		}
		enough := true
		for typ, need := range remainingByType {
			// A Pod that asks for another device type takes nothing of this one.
			if consumed[typ] > 0 {
				enough = enough && freeByType[typ]-consumed[typ] >= need
			}
		}
		// The total says neither whether a member gets its cards on one node nor
		// whether it can use them, and shared cards may still have room.
		live := liveDemand[claim.gangKey]
		trial, checked := live.trials[claim.domain]
		if !checked {
			trial = s.topologyGangTryPlace(claim.nodes, usage, live, nil, nil, "")
			if live.trials != nil {
				live.trials[claim.domain] = trial
			}
		}
		if trial == nil {
			// The gang is stuck with or without this Pod.
			if enough {
				continue
			}
			return false
		}
		if len(trial.pods[nodeID]) == 0 {
			continue
		}
		// Even a Pod on another device type can take a member's CPU or host port.
		// Different members may fit once those on the other nodes move as well.
		if s.topologyGangTryPlace(claim.nodes, usage, live, trial, task, nodeID) == nil {
			if trial.retries == 0 {
				return false
			}
			trial.retries--
			if s.topologyGangTryPlace(claim.nodes, usage, live, nil, task, nodeID) == nil {
				return false
			}
		}
	}
	return true
}

// topologyGangTryPlace puts each remaining gang member on the first claimed node
// that fits it, and returns nil when one does not fit. With a task it starts
// from base, the trial without it: it places task on nodeID the way Filter
// would, and then again only the members base has on that node. Members are
// ordered by request size. A miss can be a false negative.
func (s *Scheduler) topologyGangTryPlace(claimNodes []string, usage map[string]*NodeUsage, demand topologyGangHoldDemand, base *topologyGangTrial, task *corev1.Pod, nodeID string) *topologyGangTrial {
	members := demand.members
	if base != nil {
		members = base.pods[nodeID]
	}
	if len(members) == 0 {
		return nil
	}
	if base != nil {
		// The nodes before this one refused these members in base already.
		claimNodes = claimNodes[slices.Index(claimNodes, nodeID):]
	}
	trial := &topologyGangTrial{usage: make(map[string]*NodeUsage, len(claimNodes)), pods: make(map[string][]*corev1.Pod)}
	var quota *device.HypotheticalUsage
	// place returns the index of the node that takes pod, or -1.
	place := func(pod *corev1.Pod, nodes ...string) int {
		reqs, err := device.Resourcereqs(pod)
		if err != nil {
			return -1
		}
		for typ := range topologyPodDeviceDemand(pod) {
			if !remoteDeviceType(typ) {
				continue
			}
			if pod != task {
				// Remote cards are shared by all nodes, so per-node copies
				// would count one card more than once.
				return -1
			}
			// Filter fits the remote cards of task itself.
			for _, ctr := range reqs {
				delete(ctr, typ)
			}
		}
		weights, err := util.GetDeviceScoringWeightsByPod(pod)
		if err != nil {
			return -1
		}
		for i, id := range nodes {
			node := trial.usage[id]
			if node == nil {
				node = usage[id]
				if base != nil && id != nodeID && base.usage[id] != nil {
					node = base.usage[id]
					trial.pods[id] = slices.Clone(base.pods[id])
				}
				if node == nil {
					continue
				}
				node = node.copyForScoring()
				trial.usage[id] = node
			}
			conflicts := func(other *corev1.Pod) bool { return s.topologyGangAntiAffinityConflicts(pod, other) }
			others := slices.Concat(demand.nodePods[id], trial.pods[id])
			if pod != task && (!topologyGangMemberMatchesNode(pod, node.Node) || slices.ContainsFunc(others, conflicts) ||
				!topologyGangNativeFits(node.Node, topologyGangSumRequests(others), len(others), pod)) {
				continue
			}
			result := s.scoreNode(id, node, reqs, pod, resolveNodeSchedulerPolicy(pod), nil, weights)
			if result.err == nil && result.score != nil {
				trial.pods[id] = append(trial.pods[id], pod)
				if quota != nil {
					quota.Add(pod, result.score.Devices)
				}
				return i
			}
		}
		return -1
	}
	if task != nil && place(task, nodeID) < 0 {
		return nil
	}
	peers := make([]topologyGangMember, len(members))
	for i, member := range members {
		// A stand-in can be the very Pod it conflicts with.
		peers[i].pod = new(*member)
	}
	classes := topologyGangMemberClasses(peers)
	if classes == nil {
		return nil
	}
	if slices.Max(classes) > 0 {
		trial.retries = topologyGangMaxFreshTrials
	}
	// Every member fits the quota in base, which placed them all.
	if base == nil && s.quotaManager != nil {
		pods := make([]*corev1.Pod, len(peers))
		for i := range peers {
			pods[i] = peers[i].pod
		}
		quota = s.openGangQuota(pods, demand.ignore)
		defer quota.Close()
	}
	// The nodes before the one an equal member took refused that member.
	first := make(map[int]int)
	for i, class := range classes {
		start := first[class]
		at := place(peers[i].pod, claimNodes[start:]...)
		if at < 0 {
			// Anti-affinity can still tell members of one class apart by a per-Pod label.
			at, start = place(peers[i].pod, claimNodes[:start]...), 0
		}
		if at < 0 {
			return nil
		}
		first[class] = start + at
	}
	return trial
}

// topologyClaimLiveDeviceDemand is the exclusive device count a half placed
// gang still needs. Domain Lease remaining counts members, so a member that
// asks for more than one device would otherwise leave too few cards. known is
// false when the live gang cannot be inspected; the stored member count is
// then kept as a conservative fallback.
func (s *Scheduler) topologyClaimLiveDeviceDemand(group string) (int, bool) {
	demand := s.topologyClaimLiveDemand(group)
	return topologyGangDemandTotal(demand.byType), demand.known
}

func (s *Scheduler) topologyClaimLiveDemand(group string) topologyGangHoldDemand {
	if s == nil || group == "" || s.podLister == nil {
		return topologyGangHoldDemand{}
	}
	pods, err := s.podLister.List(labels.Everything())
	if err != nil {
		return topologyGangHoldDemand{}
	}
	var sample *corev1.Pod
	for _, pod := range pods {
		if pod == nil || pod.DeletionTimestamp != nil || util.IsPodInTerminatedState(pod) {
			continue
		}
		if topologyGroupKey(pod) == group && topologyGangSize(pod) > 1 {
			sample = pod
			break
		}
	}
	if sample == nil {
		return topologyGangHoldDemand{}
	}
	_, size, hard := topologyHardGangLease(sample)
	if !hard {
		return topologyGangHoldDemand{}
	}
	placed := 0
	unbound := 0
	typical := sample
	var pending []*corev1.Pod
	seen := make(map[k8stypes.UID]struct{})
	devices := func(pod *corev1.Pod) int { return topologyGangDemandTotal(topologyPodDeviceDemand(pod)) }
	for _, pod := range pods {
		if pod == nil || pod.DeletionTimestamp != nil || util.IsPodInTerminatedState(pod) {
			continue
		}
		if !topologyGroupMember(sample, pod, group) {
			continue
		}
		if _, ok := seen[pod.UID]; ok {
			continue
		}
		seen[pod.UID] = struct{}{}
		if devices(pod) > devices(typical) {
			typical = pod
		}
		if pod.Spec.NodeName != "" {
			placed++
			continue
		}
		if s.podManager != nil {
			if info, reserved := s.podManager.GetPod(pod); reserved && info != nil && info.NodeID != "" {
				placed++
				continue
			}
		}
		unbound++
		pending = append(pending, pod)
	}
	if s.podManager != nil {
		for _, info := range s.podManager.ListPodsInfo() {
			if info == nil || info.Pod == nil || info.NodeID == "" {
				continue
			}
			if _, ok := seen[info.UID]; ok {
				continue
			}
			if !topologyGroupMember(sample, info.Pod, group) {
				continue
			}
			seen[info.UID] = struct{}{}
			placed++
			if devices(info.Pod) > devices(typical) {
				typical = info.Pod
			}
		}
	}
	boundOthers, pendingOthers := placed, unbound
	if sample.Spec.NodeName != "" || topologyGangPodReserved(s, sample) {
		boundOthers--
	} else {
		pendingOthers--
	}
	finished := s.topologyGangFinishedCount(sample, group, size, boundOthers, pendingOthers)
	slotsLeft := size - placed - finished
	demand := topologyGangHoldDemand{byType: map[string]int{}, known: true, trials: map[string]*topologyGangTrial{}}
	if slotsLeft <= 0 {
		return demand
	}
	// An unreadable member still holds its slot. A pending member stands in for
	// it before a placed one, which may be a larger leader. With no readable
	// member the claim's own count applies.
	bySize := func(a, b *corev1.Pod) int { return cmp.Or(devices(b)-devices(a), cmp.Compare(a.Name, b.Name)) }
	slices.SortStableFunc(pending, bySize)
	standIn := typical
	if len(pending) > 0 && devices(pending[0]) > 0 {
		standIn = pending[0]
	}
	if !topologyGangRequestReadable(standIn) {
		return topologyGangHoldDemand{}
	}
	for i, pod := range pending {
		pending[i] = topologyGangStandIn(pod, standIn)
	}
	slices.SortStableFunc(pending, bySize)
	demand.members = pending[:min(len(pending), slotsLeft)]
	if missing := slotsLeft - len(demand.members); missing > 0 {
		demand.members = append(slices.Repeat([]*corev1.Pod{typical}, missing), demand.members...)
	}
	for _, member := range demand.members {
		for typ, count := range topologyPodDeviceDemand(member) {
			demand.byType[typ] += count
		}
	}
	return demand
}

func topologyGangPodReserved(s *Scheduler, pod *corev1.Pod) bool {
	if s == nil || s.podManager == nil || pod == nil {
		return false
	}
	info, reserved := s.podManager.GetPod(pod)
	return reserved && info != nil && info.NodeID != ""
}

func topologyGangDemandTotal(demand map[string]int) int {
	total := 0
	for _, count := range demand {
		total += count
	}
	return total
}

func topologyClaimCoversNode(tree *topology.Tree, claim topologyForeignClaim, nodeID string) bool {
	if slices.Contains(claim.nodes, nodeID) {
		return true
	}
	if tree == nil {
		return false
	}
	for _, domain := range tree.Chain(nodeID) {
		if domain != nil && domain.String() == claim.domain {
			return true
		}
	}
	return false
}

func topologyGangFreeExclusiveByType(usage *NodeUsage) map[string]int {
	free := map[string]int{}
	if usage == nil {
		return free
	}
	for _, item := range usage.Devices.DeviceLists {
		if item == nil || item.Device == nil || !item.Device.Health {
			continue
		}
		if topologyGangDeviceFreeExclusive(item.Device) {
			free[topologyGangDeviceKey(item.Device)]++
		}
	}
	return free
}

func topologyPodDeviceNums(pod *corev1.Pod) int {
	return topologyGangDemandTotal(topologyPodDeviceDemand(pod))
}

// topologyPodDeviceDemand is the concurrent device need of a Pod, by type.
func topologyPodDeviceDemand(pod *corev1.Pod) map[string]int {
	demand := map[string]int{}
	if pod == nil {
		return demand
	}
	reqs, err := device.Resourcereqs(pod)
	if err != nil {
		return demand
	}
	// running counts the sidecars started so far, and the app containers after
	// them. An ordinary init container runs beside the earlier sidecars only.
	running := map[string]int{}
	for i, containers := range reqs {
		ordinaryInit := i < len(pod.Spec.InitContainers) && !util.IsSidecarContainer(&pod.Spec.InitContainers[i])
		need := map[string]int{}
		for _, req := range containers {
			need[req.Type] += int(req.Nums)
		}
		for typ, count := range need {
			demand[typ] = max(demand[typ], running[typ]+count)
			if !ordinaryInit {
				running[typ] += count
			}
		}
	}
	return demand
}

// topologyGangDeviceKey is the request/vendor identity used by hold accounting.
// NVIDIA registers the model in Device.Type, while requests carry NVIDIA.
func topologyGangDeviceKey(dev *device.DeviceUsage) string {
	if dev == nil {
		return ""
	}
	if dev.DeviceVendor != "" {
		return dev.DeviceVendor
	}
	return dev.Type
}

func topologyGangDeviceFreeExclusive(dev *device.DeviceUsage) bool {
	return dev != nil && dev.Used == 0 && dev.Usedcores == 0 && dev.Usedmem == 0
}

// topologyGangSearchNodes expands the extender candidate set with other nodes
// that share an allowed topology domain, so siblings can be scored against
// nodes kube-scheduler did not offer as anchors for the current Pod.
// Expanded siblings include the same nominated-device reservations live Filter
// applies to the candidate set, so gang feasibility does not ignore capacity
// held for a higher-priority nominated Pod.
func (s *Scheduler) topologyGangSearchNodes(plan *topologyPlan, task *corev1.Pod, candidates map[string]*NodeUsage, highest int) map[string]*NodeUsage {
	out := make(map[string]*NodeUsage, len(candidates))
	maps.Copy(out, candidates)
	if s == nil || plan == nil || plan.view == nil || plan.view.tree == nil {
		return out
	}
	tree := plan.view.tree
	siblingIDs := make(map[string]struct{})
	for nodeID := range candidates {
		chain := tree.Chain(nodeID)
		limit := min(highest, len(chain)-1)
		for level := 0; level <= limit; level++ {
			domain := chain[level]
			if domain == nil {
				continue
			}
			for _, peer := range domain.Nodes {
				if _, ok := candidates[peer]; ok {
					continue
				}
				siblingIDs[peer] = struct{}{}
			}
		}
	}
	if len(siblingIDs) == 0 {
		return out
	}
	need := slices.Sorted(maps.Keys(siblingIDs))
	var podsInfo []*device.PodInfo
	if s.podManager != nil {
		podsInfo = append(podsInfo, s.podManager.ListPodsInfo()...)
	}
	// Anchor nodes already carry the caller's usage snapshot. Sibling nodes
	// are loaded here, so they must include the same reservations
	// live Filter appends before it scores.
	if task != nil {
		podsInfo = append(podsInfo, s.nominatedReservations(task)...)
		podsInfo = append(podsInfo, s.reservedFrom(task, nil)...)
	}
	extra, _, _, err := s.nodesUsageFrom(&need, task, podsInfo, plan.view.ignore)
	if err != nil || extra == nil {
		klog.V(4).InfoS("topology gang sibling usage unavailable", "err", err, "siblings", len(need))
		return out
	}
	for nodeID, usage := range *extra {
		if usage == nil {
			continue
		}
		out[nodeID] = usage
	}
	return out
}

// claimFittingGangDomains claims exactly one fitting domain for the gang so
// unused peer domains stay free for other gangs. Already-owned domains are
// preferred so a partially bound gang keeps its sticky domain. Related
// ancestor/descendant domains with a foreign claim are skipped. It returns the
// claimed domain so callers can drop anchors outside it.
func (s *Scheduler) claimFittingGangDomains(tree *topology.Tree, gangKey string, remaining int, fittingDomains []string) []string {
	if s == nil || s.topologyDomainLease == nil || remaining <= 0 || len(fittingDomains) == 0 {
		return nil
	}
	index := topologyGangDomainNodeIndex(tree)
	domains := append([]string(nil), fittingDomains...)
	slices.Sort(domains)
	owned := s.topologyDomainLease.OwnedDomains(gangKey)
	if len(owned) > 0 {
		ownedSet := make(map[string]struct{}, len(owned))
		for _, domain := range owned {
			ownedSet[domain] = struct{}{}
		}
		prefer := make([]string, 0, len(domains))
		rest := make([]string, 0, len(domains))
		for _, domain := range domains {
			if _, ok := ownedSet[domain]; ok {
				prefer = append(prefer, domain)
			} else {
				rest = append(rest, domain)
			}
		}
		domains = append(prefer, rest...)
	}
	for _, domain := range domains {
		related := topologyGangRelatedDomainsIndexed(index, domain)
		nodes := append([]string(nil), index[domain]...)
		if !s.topologyDomainLease.TryClaim(domain, gangKey, remaining, related, nodes) {
			klog.V(4).InfoS("Topology domain lease claim lost a race", "domain", domain, "group", gangKey)
			continue
		}
		s.topologyDomainLease.ReleaseExcept(gangKey, domain)
		return []string{domain}
	}
	return nil
}

// topologyGangDomainNodeIndex maps every domain key, including tier-0 node
// domains, to its node set. Built once per topology snapshot.
func topologyGangDomainNodeIndex(tree *topology.Tree) map[string][]string {
	if tree == nil {
		return nil
	}
	out := make(map[string][]string)
	nodes := make(map[string]struct{})
	for _, h := range tree.HyperNodes() {
		if h == nil {
			continue
		}
		copied := append([]string(nil), h.Nodes...)
		out[h.String()] = copied
		for _, nodeID := range h.Nodes {
			nodes[nodeID] = struct{}{}
		}
	}
	for nodeID := range nodes {
		chain := tree.Chain(nodeID)
		if len(chain) > 0 && chain[0] != nil {
			out[chain[0].String()] = []string{nodeID}
		}
	}
	return out
}

// topologyGangSameNodes reports whether two node lists cover the same set.
func topologyGangSameNodes(a, b []string) bool {
	left := append([]string(nil), a...)
	right := append([]string(nil), b...)
	slices.Sort(left)
	left = slices.Compact(left)
	slices.Sort(right)
	right = slices.Compact(right)
	return slices.Equal(left, right)
}

// topologyGangRemapDomain finds a domain key in index that covers the same
// node set a claim previously protected.
func topologyGangRemapDomain(index map[string][]string, nodes []string) string {
	if len(index) == 0 || len(nodes) == 0 {
		return ""
	}
	// Map iteration would pick an arbitrary tier when several domain keys
	// cover the same nodes. Sorted keys make the choice stable.
	for _, key := range slices.Sorted(maps.Keys(index)) {
		if topologyGangSameNodes(nodes, index[key]) {
			return key
		}
	}
	return ""
}

// topologyGangRelatedDomains returns domain and every ancestor/descendant that
// shares nodes with it, so Domain Lease conflicts span related tiers.
func topologyGangRelatedDomains(tree *topology.Tree, domain string) []string {
	return topologyGangRelatedDomainsIndexed(topologyGangDomainNodeIndex(tree), domain)
}

func topologyGangRelatedDomainsIndexed(index map[string][]string, domain string) []string {
	if domain == "" {
		return nil
	}
	nodes := index[domain]
	if len(nodes) == 0 {
		return []string{domain}
	}
	nodeSet := make(map[string]struct{}, len(nodes))
	for _, nodeID := range nodes {
		nodeSet[nodeID] = struct{}{}
	}
	out := []string{domain}
	seen := map[string]struct{}{domain: {}}
	for key, otherNodes := range index {
		if _, ok := seen[key]; ok {
			continue
		}
		for _, nodeID := range otherNodes {
			if _, ok := nodeSet[nodeID]; ok {
				seen[key] = struct{}{}
				out = append(out, key)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// topologyGangLookupDomain finds a HyperNode by its String() key, including
// tier-0 node domains that live on the per-node chain rather than fabric.
func topologyGangLookupDomain(tree *topology.Tree, key string) *topology.HyperNode {
	if tree == nil || key == "" {
		return nil
	}
	for _, h := range tree.HyperNodes() {
		if h != nil && h.String() == key {
			return h
		}
	}
	if !strings.HasPrefix(key, "tier0/") {
		return nil
	}
	nodeID := strings.TrimPrefix(key, "tier0/")
	chain := tree.Chain(nodeID)
	if len(chain) > 0 && chain[0] != nil && chain[0].String() == key {
		return chain[0]
	}
	return nil
}

// topologyGangDomainsOverlap reports whether two domains share any node.
func topologyGangDomainsOverlap(tree *topology.Tree, a, b string) bool {
	return topologyGangDomainsOverlapIndexed(topologyGangDomainNodeIndex(tree), a, b)
}

func topologyGangDomainsOverlapIndexed(index map[string][]string, a, b string) bool {
	if a == b {
		return true
	}
	if len(index) == 0 {
		return false
	}
	left := index[a]
	right := index[b]
	if len(left) == 0 || len(right) == 0 {
		return false
	}
	set := make(map[string]struct{}, len(left))
	for _, nodeID := range left {
		set[nodeID] = struct{}{}
	}
	for _, nodeID := range right {
		if _, ok := set[nodeID]; ok {
			return true
		}
	}
	return false
}

// topologyGangForeignRelatedBlocks is true when a foreign reservation on a
// different but overlapping domain would let another gang take capacity this
// domain still needs. Same-key reservations are handled by capacity subtract.
func topologyGangForeignRelatedBlocks(tree *topology.Tree, domain string, reserved map[string]int) bool {
	return topologyGangForeignRelatedBlocksIndexed(topologyGangDomainNodeIndex(tree), domain, reserved)
}

func topologyGangForeignRelatedBlocksIndexed(index map[string][]string, domain string, reserved map[string]int) bool {
	if len(reserved) == 0 {
		return false
	}
	for claimed, rem := range reserved {
		if rem <= 0 || claimed == domain {
			continue
		}
		if topologyGangDomainsOverlapIndexed(index, domain, claimed) {
			return true
		}
	}
	return false
}

// topologyGangLowestTierDomains keeps only the most specific (lowest tier)
// fitting domains so a gang that fits in a ToR does not also lock the fabric.
func topologyGangLowestTierDomains(domains []string) []string {
	if len(domains) <= 1 {
		return domains
	}
	minTier := int(^uint(0) >> 1)
	tiers := make([]int, len(domains))
	for i, domain := range domains {
		tier := topologyGangDomainTier(domain)
		tiers[i] = tier
		if tier < minTier {
			minTier = tier
		}
	}
	out := make([]string, 0, len(domains))
	for i, domain := range domains {
		if tiers[i] == minTier {
			out = append(out, domain)
		}
	}
	return out
}

func topologyGangDomainTier(domain string) int {
	// Domain keys look like "tier1/switch-1".
	if !strings.HasPrefix(domain, "tier") {
		return 0
	}
	rest := strings.TrimPrefix(domain, "tier")
	end := strings.IndexByte(rest, '/')
	if end <= 0 {
		return 0
	}
	tier, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0
	}
	return tier
}

func topologyGangNodeInDomains(tree *topology.Tree, nodeID string, domains []string) bool {
	if tree == nil || len(domains) == 0 {
		return false
	}
	wanted := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		wanted[domain] = struct{}{}
	}
	for _, domain := range tree.Chain(nodeID) {
		if domain == nil {
			continue
		}
		if _, ok := wanted[domain.String()]; ok {
			return true
		}
	}
	return false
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
func topologyGangFeasibleNodes(tree *topology.Tree, candidates map[string]*NodeUsage, assignments map[string]topologyGangNodeFit, placed []string, highest, remaining int, reserved map[string]int, budget *topologyGangSearchBudget, verifiers ...func(string, []int) bool) (map[string]struct{}, map[string][]string) {
	feasible := make(map[string]struct{})
	domainAnchors := make(map[string][]string)
	if tree == nil || remaining <= 0 {
		return feasible, nil
	}
	// One budget covers the unpinned check and every anchor in this filter
	// call, so a wide domain cannot multiply the fallback search by its nodes.
	if budget == nil {
		budget = &topologyGangSearchBudget{}
	}
	var verify func(string, []int) bool
	if len(verifiers) > 0 {
		verify = topologyGangMemoizedVerifier(verifiers[0], budget)
	}
	index := topologyGangDomainNodeIndex(tree)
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
			domainKey := domain.String()
			// A foreign claim on an ancestor/descendant blocks this domain
			// entirely; same-key reservations still use the capacity subtract.
			if topologyGangForeignRelatedBlocksIndexed(index, domainKey, reserved) {
				continue
			}
			// Use an upper bound (members admitted somewhere in the domain),
			// not the greedy capacity sum. Greedy capacity is a lower bound and
			// would drop domains the verified search can still place.
			admitted := make([]bool, remaining)
			for _, nodeID := range domainNodes {
				for _, member := range assignments[nodeID].admits {
					if member >= 0 && member < remaining {
						admitted[member] = true
					}
				}
			}
			upper := 0
			for _, ok := range admitted {
				if ok {
					upper++
				}
			}
			if upper-reserved[domainKey] < remaining {
				continue
			}
			domainFits := topologyGangBuildDomainFits(assignments, domainNodes, remaining)
			// An unpinned match is a necessary condition: when even the
			// whole domain cannot place every member, no anchor in it can.
			if _, ok := topologyGangDomainCanAssignWithin(domainNodes, domainFits, "", remaining, budget, verify); !ok {
				continue
			}
			var anchors []string
			for _, nodeID := range domainNodes {
				if !domainFits[nodeID].admits[0] {
					continue
				}
				if _, ok := topologyGangDomainCanAssignWithin(domainNodes, domainFits, nodeID, remaining, budget, verify); !ok {
					continue
				}
				feasible[nodeID] = struct{}{}
				anchors = append(anchors, nodeID)
			}
			if len(anchors) > 0 {
				slices.Sort(anchors)
				domainAnchors[domainKey] = anchors
			}
		}
	}
	return feasible, domainAnchors
}

// topologyGangMemoizedVerifier canonicalizes member sets before both caching
// and verification. Device allocation is simulated in member-index order, which
// is the order the scheduler places a gang, so arriving at the same set through
// a different search order must not change the result. Sets that differ only in
// interchangeable members share one entry.
func topologyGangMemoizedVerifier(verify func(string, []int) bool, budget *topologyGangSearchBudget) func(string, []int) bool {
	cache := make(map[string]bool)
	return func(nodeID string, members []int) bool {
		canonical := slices.Clone(members)
		slices.Sort(canonical)
		classes := make([]int, len(canonical))
		for i, member := range canonical {
			classes[i] = budget.classOf(member)
		}
		key := topologyGangMemberSetKey(nodeID, classes)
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
	if matched && topologyGangAssignmentAccepted(assigned, verify, budget.joint) {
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
		return cmp.Or(budget.classOf(a.member)-budget.classOf(b.member), a.member-b.member)
	})

	maxMembers := make(map[string]int, len(nodes))
	for _, nodeID := range nodes {
		maxMembers[nodeID] = topologyGangAdmittedCount(fits[nodeID])
	}

	var search func(index, from int) bool
	search = func(index, from int) bool {
		if index == len(choices) {
			if budget.joint == nil || budget.joint(assigned) {
				return true
			}
			budget.jointRejections++
			return false
		}
		choice := choices[index]
		// An interchangeable predecessor already tried the earlier nodes, and
		// swapping the two would repeat the same assignment.
		if index == 0 || budget.classOf(choices[index-1].member) != budget.classOf(choice.member) {
			from = 0
		}
		for at := from; at < len(choice.nodes); at++ {
			nodeID := choice.nodes[at]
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
			if search(index+1, at) {
				return true
			}
			assigned[nodeID] = previous
		}
		return false
	}
	if !search(0, 0) {
		return nil, false
	}
	return assigned, true
}

// topologyGangSearchBudget bounds the fallback searches of one gang filter
// call. Sharing it keeps a wide domain from multiplying the exponential search
// by its number of anchors. Once exhausted the search fails closed.
type topologyGangSearchBudget struct {
	attempts int
	// joint rechecks a complete assignment for quota and fleet-wide devices.
	// Per-node verification cannot see those, because each node is simulated
	// from its own usage copy.
	joint           func(map[string][]int) bool
	jointRejections int
	// classes gives interchangeable members the same number.
	classes  []int
	deadline time.Time
}

func topologyGangAssignmentAccepted(assigned map[string][]int, verify func(string, []int) bool, joint func(map[string][]int) bool) bool {
	if verify != nil && !topologyGangAssignmentFits(assigned, verify) {
		return false
	}
	return joint == nil || joint(assigned)
}

func (b *topologyGangSearchBudget) spend() bool {
	if b.deadline.IsZero() {
		b.deadline = time.Now().Add(maxTopologyGangSearchTime)
	}
	b.attempts++
	return b.attempts <= maxTopologyGangSearchStates && time.Now().Before(b.deadline) && b.jointRejections < maxTopologyGangJointRejections
}

func (b *topologyGangSearchBudget) classOf(member int) int {
	if b == nil || b.classes == nil {
		return member
	}
	return b.classes[member]
}

// topologyGangPerPodKeys are labels and annotations whose value differs between
// otherwise identical members and does not affect placement.
var topologyGangPerPodKeys = []string{
	"batch.kubernetes.io/job-completion-index",
	"apps.kubernetes.io/pod-index",
	"statefulset.kubernetes.io/pod-name",
	"training.kubeflow.org/replica-index",
	"volcano.sh/task-index",
	util.AssignedNodeAnnotations,
	util.AssignedTimeAnnotations,
	util.AllocationIDAnnotation,
	util.BindTimeAnnotations,
	util.DeviceBindPhase,
	tracing.TraceparentAnnotation,
	nvidia.MigAllocationsAnnotation,
}

// topologyGangMemberClasses numbers the members so that two members share a
// number when everything the simulation reads from them is equal. Without it
// the search tries every permutation of identical members. A field that is
// missing here would merge members that differ, so only the per-Pod parts of
// the metadata and of the containers are left out.
func topologyGangMemberClasses(members []topologyGangMember) []int {
	perPod := slices.Concat(topologyGangPerPodKeys,
		slices.Collect(maps.Values(device.SupportDevices)), slices.Collect(maps.Values(device.InRequestDevices)))
	shared := func(in map[string]string) map[string]string {
		out := maps.Clone(in)
		for _, key := range perPod {
			delete(out, key)
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	containers := func(in []corev1.Container) []corev1.Container {
		out := make([]corev1.Container, len(in))
		for i := range in {
			out[i] = corev1.Container{Name: in[i].Name, Resources: in[i].Resources, Ports: in[i].Ports, RestartPolicy: in[i].RestartPolicy}
		}
		return out
	}
	classes := make([]int, len(members))
	seen := make(map[string]int)
	for i, member := range members {
		spec := member.pod.Spec
		spec.Containers, spec.InitContainers = containers(spec.Containers), containers(spec.InitContainers)
		spec.Volumes, spec.Hostname, spec.Subdomain = nil, "", ""
		key, err := json.Marshal([]any{member.pod.Namespace, shared(member.pod.Labels), shared(member.pod.Annotations), spec})
		if err != nil {
			return nil
		}
		class, ok := seen[string(key)]
		if !ok {
			class = len(seen)
			seen[string(key)] = class
		}
		classes[i] = class
	}
	return classes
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
