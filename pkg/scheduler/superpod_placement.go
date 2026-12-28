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
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	schedulerpolicy "github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

var errSuperpodPlacementInconclusive = errors.New("superpod placement is inconclusive")

func superpodPlacementBudgetError(group string, budget *topologyGangSearchBudget) error {
	if budget.attempts > maxTopologyGangSearchStates || budget.jointRejections >= maxTopologyGangJointRejections ||
		!budget.deadline.IsZero() && !time.Now().Before(budget.deadline) {
		return fmt.Errorf("%w: superpod %s placement search exhausted its budget", errSuperpodPlacementInconclusive, group)
	}
	return nil
}

// verifiedSuperpodAnchors keeps only witnessed placements, including those
// found before an incomplete search.
func verifiedSuperpodAnchors(anchors []string, result map[string]struct{}, check func(string) (bool, error)) (bool, error) {
	found := false
	for _, anchor := range slices.Sorted(slices.Values(anchors)) {
		ok, err := check(anchor)
		if ok {
			result[anchor] = struct{}{}
			found = true
		}
		if err != nil {
			return found, err
		}
	}
	return found, nil
}

// mixedSuperpodNodes checks a concrete assignment after the arithmetic estimate
// has ranked the SuperPods. A reservation is represented by the existing
// outstanding count, with the incoming request as its stand-in, as in the
// existing capacity calculation.
func (s *Scheduler) mixedSuperpodNodes(ctx *superpodContext, task *corev1.Pod, requests device.PodDeviceRequests, candidates map[string]*NodeUsage) (map[string]struct{}, error) {
	podsInfo := s.podManager.ListPodsInfo()
	entries, owners := s.expectReservationOwners(task, requests, podsInfo)
	_, overall, _, err := s.nodesUsageFrom(nil, task, append(entries, podsInfo...), nil)
	if err != nil {
		return nil, err
	}
	s.useLiveNodes(*overall)
	spids := make(map[string]struct{})
	anchors := make(map[string][]string)
	for nodeID, node := range candidates {
		if node == nil || node.Node == nil {
			continue
		}
		spid := s.currentNode(nodeID, node.Node).Labels[util.SuperPodIDLabel]
		if spid == "" {
			continue
		}
		if ctx.TaskAnchored {
			if _, ok := ctx.Superpods[spid]; !ok {
				continue
			}
		}
		spids[spid] = struct{}{}
		anchors[spid] = append(anchors[spid], nodeID)
	}
	reservations, err := s.collectAnchoredTaskReservations(spids, *overall, task)
	if err != nil {
		return nil, err
	}
	waiting, own, err := s.waitingSuperpodSiblings(task)
	if err != nil {
		return nil, err
	}
	nodePods := s.topologyGangNodePods(task, nil, nil)
	ownerBySP := make(map[string]int64)
	ownerKeys := make(map[string]map[string]int64)
	for _, owner := range owners {
		if owner == nil || owner.Pod == nil {
			continue
		}
		usage := (*overall)[owner.NodeID]
		if usage == nil || usage.Node == nil {
			continue
		}
		spid := usage.Node.Labels[util.SuperPodIDLabel]
		if sameSuperpodTask(owner.Pod, task) {
			ownerBySP[spid]++
			if ownerKeys[spid] == nil {
				ownerKeys[spid] = make(map[string]int64)
			}
			key, _ := siblingKey(owner.Pod)
			ownerKeys[spid][key]++
		}
		found := false
		for _, existing := range nodePods[owner.NodeID] {
			if existing.UID == owner.UID && owner.UID != "" {
				found = true
				break
			}
		}
		if !found {
			nodePods[owner.NodeID] = append(nodePods[owner.NodeID], owner.Pod)
		}
	}
	type ranked struct {
		id       string
		capacity int64
	}
	var accepted, rejected []ranked
	for id := range spids {
		r := ranked{id: id, capacity: ctx.superpodCapacities[id]}
		if r.capacity >= ctx.demandPods {
			accepted = append(accepted, r)
		} else {
			rejected = append(rejected, r)
		}
	}
	sortRank := func(list []ranked, reverse bool) {
		slices.SortFunc(list, func(a, b ranked) int {
			if a.capacity != b.capacity {
				if (a.capacity < b.capacity) != reverse {
					return -1
				}
				return 1
			}
			if a.id < b.id {
				return -1
			}
			if a.id > b.id {
				return 1
			}
			return 0
		})
	}
	spread := ctx.TaskAnchored || schedulerpolicy.NodePolicyUsesSpread(resolveNodeSchedulerPolicy(task))
	sortRank(accepted, spread)
	sortRank(rejected, true)
	result := make(map[string]struct{})
	check := func(group ranked) (bool, error) {
		realCount := max(ctx.demandPods-ownerBySP[group.id], 1)
		count := saturatingAdd(realCount, reservations[group.id])
		if count <= 0 {
			return false, nil
		}
		if count > maxTopologyGangSize {
			return false, fmt.Errorf("%w: superpod %s placement requires %d members, maximum is %d", errSuperpodPlacementInconclusive, group.id, count, maxTopologyGangSize)
		}
		weights, err := util.GetDeviceScoringWeightsByPod(task)
		if err != nil {
			return false, err
		}
		var members []topologyGangMember
		add := func(p *corev1.Pod, req device.PodDeviceRequests, n, limit int64) error {
			w, err := util.GetDeviceScoringWeightsByPod(p)
			if err != nil {
				return err
			}
			for i := int64(0); i < n && int64(len(members)) < limit; i++ {
				copy := p.DeepCopy()
				if len(members) > 0 {
					copy.Name = fmt.Sprintf("%s-sim-%d", p.Name, len(members))
					copy.UID = types.UID(fmt.Sprintf("simulation-%d", len(members)))
				}
				members = append(members, topologyGangMember{pod: copy, resourceReqs: req, nodePolicy: resolveNodeSchedulerPolicy(p), nodeAffinity: resolvePreferredNodeAffinity(p), weights: w})
			}
			return nil
		}
		// Member zero is always the current task, pinned to the candidate.
		members = append(members, topologyGangMember{pod: task.DeepCopy(), resourceReqs: requests, nodePolicy: resolveNodeSchedulerPolicy(task), nodeAffinity: resolvePreferredNodeAffinity(task), weights: weights})
		keys := maps.Clone(ownerKeys[group.id])
		ownRemaining := max(own.count-1-keys[own.key], 0)
		if err := add(task, requests, ownRemaining, realCount); err != nil {
			return false, err
		}
		for _, choice := range waiting {
			n := max(choice.count-keys[choice.key], 0)
			if err := add(choice.pod, choice.requests, n, realCount); err != nil {
				return false, err
			}
		}
		if err := add(task, requests, realCount-int64(len(members)), realCount); err != nil {
			return false, err
		}
		if err := add(task, requests, reservations[group.id], count); err != nil {
			return false, err
		}
		usages := make(map[string]*NodeUsage)
		for nodeID, usage := range *overall {
			if usage == nil || usage.Node == nil || usage.Node.Spec.Unschedulable || usage.Node.Labels[util.SuperPodIDLabel] != group.id {
				continue
			}
			usages[nodeID] = usage
		}
		ids := slices.Sorted(maps.Keys(usages))
		assignments := make(map[string]topologyGangNodeFit, len(ids))
		for _, id := range ids {
			assignments[id] = s.topologyGangNodeAssignment(id, usages[id], members, nodePods[id])
		}
		fits := topologyGangBuildDomainFits(assignments, ids, len(members))
		classes := topologyGangMemberClasses(members)
		for i := int(realCount); i < len(classes); i++ {
			classes[i] += len(members)
		}
		budget := &topologyGangSearchBudget{classes: classes, joint: func(assignment map[string][]int) bool {
			return s.mixedSuperpodJointFits(usages, members, assignment, int(realCount))
		}}
		verify := topologyGangMemoizedVerifier(func(nodeID string, assigned []int) bool {
			return s.topologyGangNodeSetFits(nodeID, usages[nodeID], members, assigned, nodePods[nodeID])
		}, budget)
		return verifiedSuperpodAnchors(anchors[group.id], result, func(anchor string) (bool, error) {
			assigned, ok := topologyGangDomainCanAssignWithin(ids, fits, anchor, len(members), budget, verify)
			// The matcher's single-member fallback can return without a joint check.
			if ok && s.mixedSuperpodJointFits(usages, members, assigned, int(realCount)) {
				return true, nil
			}
			if !ok {
				return false, superpodPlacementBudgetError(group.id, budget)
			}
			return false, nil
		})
	}
	found := false
	var best int64
	var incomplete error
	for _, groups := range [][]ranked{accepted, rejected} {
		for _, group := range groups {
			if found && !spread && group.capacity != best {
				break
			}
			ok, err := check(group)
			if err != nil {
				if !errors.Is(err, errSuperpodPlacementInconclusive) {
					return nil, err
				}
				if incomplete == nil {
					incomplete = err
				}
			}
			if ok {
				found, best = true, group.capacity
			}
		}
		if found {
			break
		}
	}
	if incomplete != nil {
		if !found {
			return nil, incomplete
		}
		klog.Warningf("Superpod search incomplete for pod %s/%s; using validated nodes: %v", task.Namespace, task.Name, incomplete)
	}
	return result, nil
}

// mixedSuperpodJointFits charges quota only for this task's members. Extra
// simulated members represent other tasks' reservation counts, not additional
// requests against the incoming task's namespace quota.
func (s *Scheduler) mixedSuperpodJointFits(usages map[string]*NodeUsage, members []topologyGangMember, assigned map[string][]int, realCount int) bool {
	pods := make([]*corev1.Pod, len(members))
	for i := range members {
		pods[i] = members[i].pod.DeepCopy()
	}
	var quota *device.HypotheticalUsage
	if s.quotaManager != nil {
		quota = s.openGangQuota(pods[:realCount], nil)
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
			result := s.scoreNode(nodeID, simulated, member.resourceReqs, pods[index], member.nodePolicy, member.nodeAffinity, member.weights)
			if result.err != nil || result.score == nil {
				return false
			}
			if quota != nil && index < realCount {
				quota.Add(pods[index], result.score.Devices)
			}
			// Subsequent Fits also inspect the pods already using a device (for
			// example MPS GPU-set compatibility), not just numeric usage.
			info := &device.PodInfo{Pod: pods[index], NodeID: nodeID, Devices: device.CollapseInitContainerUsage(pods[index], result.score.Devices), RawDevices: result.score.Devices}
			used := make(map[deviceKey]struct{})
			for typ, rows := range info.Devices {
				for _, row := range rows {
					for _, allocation := range row {
						used[deviceKey{vendor: typ, id: allocation.UUID}] = struct{}{}
					}
				}
			}
			for _, entry := range simulated.Devices.DeviceLists {
				if entry != nil && entry.Device != nil {
					for key := range used {
						if matchesDevice(entry.Device, key.vendor, key.id) {
							entry.Device.PodInfos = append(entry.Device.PodInfos, info)
							break
						}
					}
				}
			}
			recordRemoteFleet(fleet, result.score.Devices)
		}
	}
	return true
}
