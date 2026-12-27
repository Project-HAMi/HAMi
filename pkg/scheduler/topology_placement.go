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
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

const (
	// unlimitedTier is the highest tier a pod can ask for when it wants
	// topology-aware ranking without a hard cap. Hard filtering is skipped for
	// this state; soft locality scoring still applies.
	unlimitedTier = -1
)

// topologyGroupLabels identify the distributed job a pod belongs to. PodGroup
// and JobSet come first so jobs that share one gang are not split by a per-Job
// job-name. Kubeflow and most job controllers set job-name, and Volcano sets
// volcano.sh/job-name.
var topologyGroupLabels = []string{
	util.PodGroupLabel,
	"jobset.sigs.k8s.io/jobset-name",
	"volcano.sh/job-name",
	"training.kubeflow.org/job-name",
	"job-name",
}

// topologyPlan is what one Filter call needs to apply the topology rules to one
// pod: the hierarchy, the group the pod belongs to, and where that group is.
type topologyPlan struct {
	view    *topologyView
	group   string
	placed  []string
	mode    string
	highest int
	// gangSize is the number of Pods that must be placed together. It is 1
	// unless the Pod opts in with the gang size annotation, in which case the
	// hard filter proves that one allowed domain can hold the whole gang.
	gangSize int
	// placedMembers counts the members of the group already bound, reserved
	// by this scheduler, or finished while a sibling was recreated. A count rather than a node count matters when a node
	// hosts more than one member of the group.
	placedMembers int
	// pending holds the group members that still wait for a node, in name
	// order. The gang filter scores each of them with its own device request,
	// so that a heterogeneous gang is not measured with the request of the Pod
	// being scheduled first.
	pending []*corev1.Pod
	// placedPods are the bound or reserved group members, used by the gang
	// filter to apply hostname anti-affinity against siblings already on a node.
	placedPods []*corev1.Pod
}

// topologyRequirement reads the per-pod topology requirement. The feature is
// opt-in per pod: a pod that carries neither annotation keeps the placement
// behavior it had before, so enabling the tier labels flag on a shared cluster
// does not change how unrelated workloads are scheduled.
func topologyRequirement(pod *corev1.Pod) (highest int, mode string, ok bool) {
	if pod == nil {
		return 0, "", false
	}

	rawMode := strings.ToLower(strings.TrimSpace(pod.Annotations[util.TopologyModeAnnotationKey]))
	mode = rawMode
	if mode != "" && mode != util.TopologyModeHard && mode != util.TopologyModeSoft {
		klog.ErrorS(nil, "Ignoring invalid topology mode", "pod", klog.KObj(pod), "mode", mode)
		mode = ""
	}

	raw := strings.TrimSpace(pod.Annotations[util.TopologyHighestTierAnnotationKey])
	if raw == "" {
		// A mode without a tier asks for ranking only: nothing is rejected.
		// An unrecognized mode still opted in, it only falls back to the
		// configured default, so it must not turn the feature off.
		if rawMode != "" {
			return unlimitedTier, mode, true
		}
		return 0, "", false
	}

	tier, err := strconv.Atoi(raw)
	if err != nil || tier < 0 {
		// Hard mode must not fail open: keep the pod constrained to the
		// tightest valid cap (the node itself) instead of dropping topology.
		// Resolve the configured default when the Pod omitted the mode.
		effectiveMode := mode
		if effectiveMode == "" {
			effectiveMode = config.TopologyMode
		}
		if effectiveMode == util.TopologyModeHard {
			klog.ErrorS(nil, "Invalid topology highest tier; falling back to node-only hard topology",
				"pod", klog.KObj(pod), "tier", raw)
			return 0, util.TopologyModeHard, true
		}
		klog.ErrorS(nil, "Ignoring invalid topology highest tier", "pod", klog.KObj(pod), "tier", raw)
		return 0, "", false
	}
	return tier, mode, true
}

// topologyGroupKey identifies the group of pods that has to stay close to each
// other. It is empty for a pod that belongs to no group, which is a pod nothing
// needs to be co-located with.
func topologyGroupKey(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	if name := strings.TrimSpace(pod.Annotations[util.TopologyGroupAnnotationKey]); name != "" {
		return pod.Namespace + "/" + name
	}
	if sg := pod.Spec.SchedulingGroup; sg != nil && sg.PodGroupName != nil {
		if name := strings.TrimSpace(*sg.PodGroupName); name != "" {
			return pod.Namespace + "/" + util.PodGroupLabel + "/" + name
		}
	}
	for _, label := range topologyGroupLabels {
		if name := strings.TrimSpace(pod.Labels[label]); name != "" {
			return pod.Namespace + "/" + label + "/" + name
		}
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Controller != nil && *owner.Controller {
			return pod.Namespace + "/" + owner.Kind + "/" + string(owner.UID)
		}
	}
	return ""
}

// topologyGroupPlacement collects the nodes and the number of Pods the other
// members of group already occupy. Reservations made by this scheduler count
// too: a Pod of a gang placed in this same scheduling round has to constrain
// its siblings before the API server has observed it as bound. UIDs deduplicate
// the informer and the reservation cache.
func (s *Scheduler) topologyGroupPlacement(task *corev1.Pod, group string) ([]string, int, []*corev1.Pod, []*corev1.Pod) {
	placed := make(map[string]struct{})
	active := make(map[types.UID]*corev1.Pod)
	activeNode := make(map[types.UID]string)
	pending := make(map[types.UID]*corev1.Pod)
	if s.podLister != nil {
		pods, err := s.podLister.Pods(task.Namespace).List(labels.Everything())
		if err != nil {
			klog.ErrorS(err, "Failed to list pods for topology grouping", "namespace", task.Namespace)
		}
		for _, pod := range pods {
			if pod.UID == task.UID || pod.DeletionTimestamp != nil {
				continue
			}
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			if !topologyGroupMember(task, pod, group) {
				continue
			}
			if pod.Spec.NodeName == "" {
				pending[pod.UID] = pod
				continue
			}
			active[pod.UID] = pod
			activeNode[pod.UID] = pod.Spec.NodeName
			placed[pod.Spec.NodeName] = struct{}{}
		}
	}
	for _, info := range s.podManager.ListPodsInfo() {
		if info.Pod == nil || info.UID == task.UID || info.Namespace != task.Namespace {
			continue
		}
		if info.DeletionTimestamp != nil {
			continue
		}
		if info.Status.Phase == corev1.PodSucceeded || info.Status.Phase == corev1.PodFailed {
			continue
		}
		if !topologyGroupMember(task, info.Pod, group) {
			continue
		}
		if info.NodeID == "" {
			if _, ok := active[info.UID]; !ok {
				pending[info.UID] = info.Pod
			}
			continue
		}
		delete(pending, info.UID)
		active[info.UID] = info.Pod
		activeNode[info.UID] = info.NodeID
		placed[info.NodeID] = struct{}{}
	}
	pendingPods := make([]*corev1.Pod, 0, len(pending))
	for _, pod := range pending {
		pendingPods = append(pendingPods, pod)
	}
	slices.SortFunc(pendingPods, func(a, b *corev1.Pod) int {
		return strings.Compare(a.Name, b.Name)
	})
	placedPods := make([]*corev1.Pod, 0, len(active))
	for uid, pod := range active {
		p := pod.DeepCopy()
		if p.Spec.NodeName == "" {
			p.Spec.NodeName = activeNode[uid]
		}
		placedPods = append(placedPods, p)
	}
	slices.SortFunc(placedPods, func(a, b *corev1.Pod) int {
		return strings.Compare(a.Name, b.Name)
	})
	if len(placed) == 0 {
		return nil, len(active), pendingPods, placedPods
	}
	return slices.Sorted(maps.Keys(placed)), len(active), pendingPods, placedPods
}

// topologyGroupMember reports whether pod shares task's group. A Pod without a
// gang size, such as a CPU launcher with the same job label, is no gang member.
// Incremental hard groups ignore peers that never opted into topology, so a
// launcher on an unlabeled node cannot pin the workers there.
func topologyGroupMember(task, pod *corev1.Pod, group string) bool {
	if topologyGroupKey(pod) != group {
		return false
	}
	if topologyGangSize(task) > 1 {
		return topologyGangSize(pod) > 1
	}
	_, _, ok := topologyRequirement(pod)
	return ok
}

// topologyFinishedMembers returns how many of the gang's missing members already
// succeeded, given the number of its other live members. A Pod recreated after a
// failure must not wait for siblings that will never run again. Without a live
// sibling only Pods of the same controller, or Pods started after this one was
// created, count: leftovers of an earlier run must not stand in for new members.
func (s *Scheduler) topologyFinishedMembers(task *corev1.Pod, group string, size, bound, pending int) int {
	missing := size - 1 - bound - pending
	if missing <= 0 || s.podLister == nil {
		return 0
	}
	pods, err := s.podLister.Pods(task.Namespace).List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list pods for finished topology gang members", "namespace", task.Namespace)
		return 0
	}
	owner := metav1.GetControllerOf(task)
	finished := 0
	for _, pod := range pods {
		if pod.UID == task.UID || pod.Status.Phase != corev1.PodSucceeded || !topologyGroupMember(task, pod, group) {
			continue
		}
		startedSince := pod.Status.StartTime != nil && !pod.Status.StartTime.Before(&task.CreationTimestamp)
		if bound > 0 || startedSince || (owner != nil && metav1.IsControlledBy(pod, &metav1.ObjectMeta{UID: owner.UID})) {
			finished++
		}
	}
	// More finished Pods than free places belong to an earlier run, or to an
	// earlier wave of a Job, and say nothing about the members still missing.
	if finished > missing {
		return 0
	}
	return finished
}

// topologyGangSize reads the optional gang size. A missing or malformed value,
// including one above maxTopologyGangSize, keeps the previous incremental
// behavior instead of turning a typo into a cluster-wide scheduling outage or
// an unbounded capacity simulation.
func topologyGangSize(task *corev1.Pod) int {
	if task == nil {
		return 1
	}
	raw := strings.TrimSpace(task.Annotations[util.TopologyGangSizeAnnotationKey])
	if raw == "" {
		return 1
	}
	size, err := strconv.Atoi(raw)
	if err != nil || size < 1 || size > maxTopologyGangSize {
		klog.ErrorS(nil, "Ignoring invalid topology gang size", "pod", klog.KObj(task), "gangSize", raw)
		return 1
	}
	return size
}

// topologyHardGangLease reports whether pod is a hard-mode topology gang that
// can take Domain Lease protection. Soft mode is ranking-only. Bind callers
// must also consult topologyHardGangNeedsLease so ProtectBind runs only for
// Filter admissions that actually claimed (or still own) a lease.
func topologyHardGangLease(pod *corev1.Pod) (group string, size int, ok bool) {
	if pod == nil {
		return "", 0, false
	}
	size = topologyGangSize(pod)
	if size <= 1 {
		return "", size, false
	}
	group = topologyGroupKey(pod)
	if group == "" {
		return "", size, false
	}
	_, mode, reqOK := topologyRequirement(pod)
	if !reqOK {
		return group, size, false
	}
	if mode == "" {
		mode = config.TopologyMode
	}
	return group, size, mode == util.TopologyModeHard
}

// topologyHardGangNeedsLease is true when Bind must ProtectBind for pod.
// Bind requires a lease only when this replica already holds a claim for the group or Filter marked
// this Pod as admitted. A live topology view alone is not enough: a
// Pod filtered before a restart has no claim here and must still bind. Previously marked admissions keep the check even when the
// topology view is later cleared (for example leadership loss).
func (s *Scheduler) topologyHardGangNeedsLease(pod *corev1.Pod) (group string, size int, ok bool) {
	group, size, ok = topologyHardGangLease(pod)
	if !ok || s == nil {
		return group, size, false
	}
	if s.topologyDomainLease != nil && s.topologyDomainLease.Owns(group) {
		return group, size, true
	}
	s.allocLock.Lock()
	admitted := s.topologyGangLeaseAdmitted[pod.UID] == group
	s.allocLock.Unlock()
	return group, size, admitted
}

// topologyPlanFor resolves the placement rules that apply to task, or nil when
// the feature is off, the pod did not opt in, or the pod is part of no group.
func (s *Scheduler) topologyPlanFor(task *corev1.Pod) *topologyPlan {
	return s.topologyPlanForView(task, s.topologySnapshot())
}

// topologyPlanForView is topologyPlanFor against an explicit hierarchy. Simulation
// uses a view that also contains labeled request nodes the live snapshot may miss.
func (s *Scheduler) topologyPlanForView(task *corev1.Pod, view *topologyView) *topologyPlan {
	if view == nil {
		return nil
	}

	highest, mode, ok := topologyRequirement(task)
	if !ok {
		return nil
	}
	if mode == "" {
		mode = config.TopologyMode
	}

	group := topologyGroupKey(task)
	if group == "" {
		return nil
	}
	placed, placedMembers, pending, placedPods := s.topologyGroupPlacement(task, group)
	gangSize := topologyGangSize(task)
	placedMembers += s.topologyFinishedMembers(task, group, gangSize, placedMembers, len(pending))
	return &topologyPlan{
		view:          view,
		group:         group,
		placed:        placed,
		mode:          mode,
		highest:       highest,
		gangSize:      gangSize,
		placedMembers: placedMembers,
		pending:       pending,
		placedPods:    placedPods,
	}
}

// applyTopologyFilter drops the candidate nodes that would place this pod
// beyond the tier its group allows, recording the reason on each of them. The
// first pod of a hard group must still land inside the described fabric; with
// siblings placed, candidates are checked against those nodes. An omitted tier
// (unlimitedTier) is ranking-only and rejects nothing.
func (s *Scheduler) applyTopologyFilter(plan *topologyPlan, task *corev1.Pod, nodes *map[string]*NodeUsage, failedNodes map[string]string, recordEvents bool) {
	if plan == nil || plan.mode != util.TopologyModeHard || nodes == nil {
		return
	}
	if plan.highest == unlimitedTier {
		return
	}

	rejected := make([]string, 0, len(*nodes))
	for nodeID := range *nodes {
		if len(plan.placed) == 0 {
			if plan.view.tree.InModel(nodeID) {
				continue
			}
			delete(*nodes, nodeID)
			failedNodes[nodeID] = common.GenReason(map[string]int{common.HyperNodeTierNotFit: 1}, 1)
			rejected = append(rejected, nodeID)
			klog.V(4).InfoS("Topology rejects node outside the described fabric",
				"pod", klog.KObj(task), "node", nodeID)
			continue
		}
		violation := plan.view.tree.CheckCandidate(nodeID, plan.placed, plan.highest)
		if violation == nil {
			continue
		}
		delete(*nodes, nodeID)
		failedNodes[nodeID] = common.GenReason(map[string]int{common.HyperNodeTierNotFit: 1}, 1)
		rejected = append(rejected, nodeID)
		klog.V(4).InfoS("Topology rejects node", "pod", klog.KObj(task), "node", nodeID,
			"highestTierAllowed", plan.highest, "detail", violation.String())
	}
	if len(rejected) == 0 {
		return
	}

	klog.InfoS("Topology constraint rejected nodes", "pod", klog.KObj(task), "group", plan.group,
		"highestTierAllowed", plan.highest, "rejected", len(rejected), "remaining", len(*nodes))
	// Only a rejection that leaves nothing to schedule is worth an event: a
	// partial one is reported through the failed node reasons and the log, and
	// the pod is scheduled anyway.
	if recordEvents && len(*nodes) == 0 {
		s.recordFilteringFailures(task, map[string][]string{common.HyperNodeTierNotFit: rejected})
	}
}

// applyTopologyScore ranks the fitting nodes by how close they are to the nodes
// the group already occupies, so that a job stays inside the smallest domain
// that has room for it. The bonus follows the node policy's direction: binpack
// picks the highest score and spread the lowest, and both have to prefer the
// closer node for the group to stay together.
func (s *Scheduler) applyTopologyScore(plan *topologyPlan, task *corev1.Pod, nodeScores *policy.NodeScoreList) {
	if plan == nil || nodeScores == nil || len(plan.placed) == 0 {
		return
	}

	for _, nodeScore := range nodeScores.NodeList {
		locality := plan.view.tree.Locality(nodeScore.NodeID, plan.placed)
		if locality == 0 {
			continue
		}
		bonus := config.TopologyScoreWeight * float32(locality)
		if policy.NodePolicyUsesSpread(nodeScores.Policy) {
			bonus = -bonus
		}
		nodeScore.Score += bonus
		nodeScore.Breakdown.Topology += bonus
		klog.V(4).InfoS("Topology score", "pod", klog.KObj(task), "node", nodeScore.NodeID,
			"group", plan.group, "locality", locality, "bonus", bonus)
	}
}
