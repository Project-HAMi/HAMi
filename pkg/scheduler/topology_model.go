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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/topology"
)

// topologyView is one immutable snapshot of the cluster interconnect hierarchy
// built from node labels. Soft scoring, hard filtering, and gang admission
// consume this view. domainNodes indexes every domain key once per rebuild.
type topologyView struct {
	tree        *topology.Tree
	tiers       []topology.Tier
	domainNodes map[string][]string
	// ignore holds the victims a Preempt call simulates away. It is set only on
	// the private copy of that call, so concurrent simulations never see it.
	ignore map[k8stypes.UID]struct{}
}

// rebuildTopology replaces the cached hierarchy with one built from nodes. It
// is called from register, which already holds the scheduler lock and has
// already listed the nodes, so a relabeled fabric is picked up on the next
// register tick without any additional watch.
func (s *Scheduler) rebuildTopology(nodes []*corev1.Node) {
	tiers, err := topology.ParseTiers(config.TopologyTierLabels)
	if err != nil {
		klog.ErrorS(err, "Ignoring invalid topology tier labels", "tierLabels", config.TopologyTierLabels)
		s.topology.Store(nil)
		return
	}
	if len(tiers) == 0 {
		s.topology.Store(nil)
		return
	}
	tree := topology.Build(nodes, tiers)
	s.topology.Store(&topologyView{
		tree:        tree,
		tiers:       tiers,
		domainNodes: topologyGangDomainNodeIndex(tree),
	})
	if s.topologyDomainLease != nil {
		s.topologyDomainLease.Reconcile(tree)
	}
}

// topologySnapshot returns the cached hierarchy, nil when the feature is off.
func (s *Scheduler) topologySnapshot() *topologyView {
	return s.topology.Load()
}

// notifyIfTopologyChanged asks register to rebuild the hierarchy when a node's
// configured tier labels change. Other node updates still wait for the ticker.
//
// The configured tiers are consulted even before the first topology view is
// published, so a label update that races the first register still triggers a
// refresh instead of waiting for the next ticker.
func (s *Scheduler) notifyIfTopologyChanged(oldNode, newNode *corev1.Node) {
	tiers := s.configuredTopologyTiers()
	if len(tiers) == 0 {
		return
	}
	for _, tier := range tiers {
		if tier.Value(oldNode) == tier.Value(newNode) {
			continue
		}
		klog.InfoS("Node topology labels changed, refreshing the hierarchy",
			"node", newNode.Name, "tier", tier.String(),
			"from", tier.Value(oldNode), "to", tier.Value(newNode))
		s.doNodeNotify()
		return
	}
}

// configuredTopologyTiers returns the tiers named by --topology-tier-labels,
// preferring the cached view when it is already built. An empty or invalid
// configuration disables notifications.
func (s *Scheduler) configuredTopologyTiers() []topology.Tier {
	if view := s.topologySnapshot(); view != nil {
		return view.tiers
	}
	tiers, err := topology.ParseTiers(config.TopologyTierLabels)
	if err != nil || len(tiers) == 0 {
		return nil
	}
	return tiers
}

// nodeHasTopologyLabels reports whether node carries at least one configured
// tier label. Autoscaler templates often have none, so simulation skips hard
// topology only for those nodes.
func (s *Scheduler) nodeHasTopologyLabels(node *corev1.Node) bool {
	if node == nil {
		return false
	}
	for _, tier := range s.configuredTopologyTiers() {
		if tier.Value(node) != "" {
			return true
		}
	}
	return false
}

// takeUnlabeledSimulationNodes removes nodes without topology labels from the
// candidate set and returns them. Simulation scores those nodes on device fit
// alone, while labeled nodes still go through the hard topology checks.
func (s *Scheduler) takeUnlabeledSimulationNodes(nodes *map[string]*NodeUsage) map[string]*NodeUsage {
	unlabeled := make(map[string]*NodeUsage)
	if nodes == nil {
		return unlabeled
	}
	for nodeID, usage := range *nodes {
		var node *corev1.Node
		if usage != nil {
			node = usage.Node
		}
		if s.nodeHasTopologyLabels(node) {
			continue
		}
		unlabeled[nodeID] = usage
		delete(*nodes, nodeID)
	}
	return unlabeled
}

// simulationTopologyView builds a hierarchy from the live nodes plus the
// simulation request. Labeled template nodes that are not in the live snapshot
// still need a chain so hard topology can accept or reject them by rack.
func (s *Scheduler) simulationTopologyView(request *corev1.NodeList) *topologyView {
	view := s.topologySnapshot()
	if view == nil {
		return nil
	}
	byName := make(map[string]*corev1.Node)
	if s.nodeLister != nil {
		listed, err := s.nodeLister.List(labels.Everything())
		if err != nil {
			klog.ErrorS(err, "Failed to list nodes for simulation topology")
		}
		for _, node := range listed {
			if node != nil {
				byName[node.Name] = node
			}
		}
	}
	if request != nil {
		for i := range request.Items {
			node := request.Items[i].DeepCopy()
			byName[node.Name] = node
		}
	}
	nodes := make([]*corev1.Node, 0, len(byName))
	for _, node := range byName {
		nodes = append(nodes, node)
	}
	tree := topology.Build(nodes, view.tiers)
	return &topologyView{
		tree:        tree,
		tiers:       view.tiers,
		domainNodes: topologyGangDomainNodeIndex(tree),
	}
}
