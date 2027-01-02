/*
Copyright 2024 The HAMi Authors.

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
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
)

type NodeUsage struct {
	Node     *corev1.Node
	NodeInfo *device.NodeInfo
	Devices  policy.DeviceUsageList
}

func (n *NodeUsage) DeepCopy() *NodeUsage {
	if n == nil {
		return nil
	}
	var nodeInfoCopy *device.NodeInfo
	if n.NodeInfo != nil {
		nodeInfoCopy = &device.NodeInfo{
			ID:      n.NodeInfo.ID,
			Devices: make(map[string][]device.DeviceInfo, len(n.NodeInfo.Devices)),
		}
		if n.NodeInfo.Node != nil {
			nodeInfoCopy.Node = n.NodeInfo.Node.DeepCopy()
		}
		for vendor, devices := range n.NodeInfo.Devices {
			nodeInfoCopy.Devices[vendor] = device.DeepCopyDeviceInfos(devices)
		}
	}
	return &NodeUsage{
		Node:     n.Node.DeepCopy(),
		NodeInfo: nodeInfoCopy,
		Devices:  n.Devices.DeepCopy(),
	}
}

// copyForScoring copies only the device usage, which scoring writes. Node and
// NodeInfo are shared with n: fitInDevices and device Fit only read them.
func (n *NodeUsage) copyForScoring() *NodeUsage {
	if n == nil {
		return nil
	}
	return &NodeUsage{
		Node:     n.Node,
		NodeInfo: n.NodeInfo,
		Devices:  n.Devices.DeepCopy(),
	}
}

type nodeManager struct {
	nodes map[string]*device.NodeInfo
	mutex sync.RWMutex
}

func newNodeManager() *nodeManager {
	return &nodeManager{
		nodes: make(map[string]*device.NodeInfo),
	}
}

// addNode copies what it is given. RegisterFromNodeAnnotations builds nodeInfo
// around a *corev1.Node taken from nodeLister.List, which belongs to the shared
// informer, and a backend such as cambricon writes to that same object when it
// releases a node lock. Storing the pointer would leave GetNode and ListNodes
// deep-copying it while that write happens.
func (m *nodeManager) addNode(nodeID string, nodeInfo *device.NodeInfo) {
	if nodeInfo == nil || len(nodeInfo.Devices) == 0 {
		return
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	_, ok := m.nodes[nodeID]
	if ok {
		for vendor := range nodeInfo.Devices {
			m.nodes[nodeID].Devices[vendor] = device.DeepCopyDeviceInfos(nodeInfo.Devices[vendor])
		}
		if nodeInfo.Node != nil {
			m.nodes[nodeID].Node = nodeInfo.Node.DeepCopy()
		} else {
			m.nodes[nodeID].Node = nil
		}
	} else {
		stored := &device.NodeInfo{
			ID:      nodeInfo.ID,
			Devices: make(map[string][]device.DeviceInfo, len(nodeInfo.Devices)),
		}
		if nodeInfo.Node != nil {
			stored.Node = nodeInfo.Node.DeepCopy()
		}
		for vendor, devices := range nodeInfo.Devices {
			stored.Devices[vendor] = device.DeepCopyDeviceInfos(devices)
		}
		m.nodes[nodeID] = stored
	}
}

// refreshNodeAnnotation copies one annotation from the live Node onto the
// cached one for an already-registered node, leaving every other field -
// including the rest of Annotations - exactly as the vendor's own
// CheckHealth-driven refresh last set them. It never replaces the whole
// cached Node: the Ascend and MetaX backends read other annotations directly
// off it, so swapping in the live object would surface those other,
// unrelated annotation changes to them ahead of the vendor's own refresh
// cycle. register calls this when a vendor's CheckHealth reports
// needUpdate=false but a live annotation CheckHealth does not look at (such
// as hami.io/device-cordon) has changed, so that change still reaches Fit()
// without waiting for a vendor-triggered cache refresh.
func (m *nodeManager) refreshNodeAnnotation(nodeID, key string, node *corev1.Node) {
	if node == nil {
		return
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	existing, ok := m.nodes[nodeID]
	if !ok || existing.Node == nil {
		return
	}
	value, present := node.Annotations[key]
	if !present {
		delete(existing.Node.Annotations, key)
		return
	}
	if existing.Node.Annotations == nil {
		existing.Node.Annotations = make(map[string]string)
	}
	existing.Node.Annotations[key] = value
}

func (m *nodeManager) rmNodeDevices(nodeID string, deviceVendor string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	nodeInfo := m.nodes[nodeID]
	if nodeInfo == nil {
		return
	}
	delete(m.nodes[nodeID].Devices, deviceVendor)
	if len(m.nodes[nodeID].Devices) == 0 {
		delete(m.nodes, nodeID)
	}
	klog.InfoS("Removing device from node", "nodeName", nodeID, "deviceVendor", deviceVendor)
}

func (m *nodeManager) rmNode(nodeID string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if _, ok := m.nodes[nodeID]; ok {
		delete(m.nodes, nodeID)
		klog.InfoS("Removing node from nodeManager", "nodeName", nodeID)
	}
}

func (m *nodeManager) GetNode(nodeID string) (*device.NodeInfo, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	n, ok := m.nodes[nodeID]
	if !ok {
		return &device.NodeInfo{}, fmt.Errorf("node %v not found", nodeID)
	}
	nodeInfoCopy := &device.NodeInfo{
		ID:      n.ID,
		Devices: make(map[string][]device.DeviceInfo, len(n.Devices)),
	}
	if n.Node != nil {
		nodeInfoCopy.Node = n.Node.DeepCopy()
	}
	for k, v := range n.Devices {
		nodeInfoCopy.Devices[k] = device.DeepCopyDeviceInfos(v)
	}
	return nodeInfoCopy, nil
}

// hasVendor reports whether the cached node has devices of a vendor, without
// the full copy that GetNode makes.
func (m *nodeManager) hasVendor(nodeID, deviceVendor string) bool {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	nodeInfo := m.nodes[nodeID]
	if nodeInfo == nil {
		return false
	}
	_, ok := nodeInfo.Devices[deviceVendor]
	return ok
}

// cachedAnnotation returns one annotation of the cached node, without the full
// copy that GetNode makes. It returns false if the node is not cached.
func (m *nodeManager) cachedAnnotation(nodeID, key string) (string, bool) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	nodeInfo := m.nodes[nodeID]
	if nodeInfo == nil || nodeInfo.Node == nil {
		return "", false
	}
	return nodeInfo.Node.Annotations[key], true
}

// GetNodes returns a point-in-time, deep-copied snapshot of the requested
// cache entries. Unlike ListNodes, it does not copy entries that the caller
// did not request. An entry with a nil NodeInfo or NodeInfo.Node is retained
// so callers can distinguish it from an unregistered node.
func (m *nodeManager) GetNodes(nodeIDs []string) map[string]*device.NodeInfo {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	nodesCopy := make(map[string]*device.NodeInfo, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		nodeInfo, ok := m.nodes[nodeID]
		if !ok {
			continue
		}
		if nodeInfo == nil {
			nodesCopy[nodeID] = nil
			continue
		}
		nodeInfoCopy := &device.NodeInfo{
			ID:      nodeInfo.ID,
			Devices: make(map[string][]device.DeviceInfo, len(nodeInfo.Devices)),
		}
		if nodeInfo.Node != nil {
			nodeInfoCopy.Node = nodeInfo.Node.DeepCopy()
		}
		for vendor, devices := range nodeInfo.Devices {
			nodeInfoCopy.Devices[vendor] = device.DeepCopyDeviceInfos(devices)
		}
		nodesCopy[nodeID] = nodeInfoCopy
	}
	return nodesCopy
}

func (m *nodeManager) ListNodes() (map[string]*device.NodeInfo, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	nodesCopy := make(map[string]*device.NodeInfo, len(m.nodes))
	for nodeID, nodeInfo := range m.nodes {
		if nodeInfo == nil || nodeInfo.Node == nil {
			klog.Warningf("ListNodes nodes copy step skip node(%s) because of nil NodeInfo or NodeInfo.Node", nodeID)
			continue
		}
		nodeInfoCopy := &device.NodeInfo{
			ID:      nodeInfo.ID,
			Node:    nodeInfo.Node.DeepCopy(),
			Devices: make(map[string][]device.DeviceInfo),
		}
		for k, v := range nodeInfo.Devices {
			nodeInfoCopy.Devices[k] = device.DeepCopyDeviceInfos(v)
		}
		nodesCopy[nodeID] = nodeInfoCopy
	}
	return nodesCopy, nil
}
