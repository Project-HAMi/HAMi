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

package device

import (
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

type Quota struct {
	Used  int64
	Limit int64
	// LimitSet distinguishes an explicitly configured limit (including an
	// explicit 0, which blocks all usage) from an entry auto-created by usage
	// tracking, which carries Limit 0 but means "no limit configured". fitQuotaLocked
	// gates on this rather than Limit != 0 so that a ResourceQuota of "0" is
	// honored as a hard block instead of being read as unlimited.
	LimitSet bool
}

type DeviceQuota map[string]*Quota

type QuotaManager struct {
	Quotas       map[string]*DeviceQuota
	objectLimits map[string]map[string]map[string]int64 // namespace -> quotaName -> resourceName -> limit
	// scoped holds the quotas with scopes, which limit only the pods they
	// match: namespace -> quotaName -> quota.
	scoped map[string]map[string]*scopedQuota
	// podUsages holds each pod's usage, so a scoped quota added later can
	// count the pods it matches: namespace -> pod -> usage.
	podUsages map[string]map[string]*podUsage
	mutex     sync.RWMutex
	// hypothetical maps a simulated Pod to its quota adjustments.
	// hypoN keeps the lookup off the live scheduling path.
	hypothetical sync.Map
	hypoN        atomic.Int32
	// containerSlots maps a Pod being refitted to the container index its
	// candidate devices occupy in allocated, so PodQuotaUsage evaluates
	// CollapseInitContainerUsage at the container's real position rather than
	// appending it as an app container.
	containerSlots sync.Map
	slotN          atomic.Int32
}

// HypotheticalUsage tracks quota changes in one simulation. Only the Pods
// it was opened for see it, so a concurrent admission keeps reading live usage.
type HypotheticalUsage struct {
	quota    *QuotaManager
	pods     []*corev1.Pod
	nsUsed   map[string]map[string]int64
	usages   map[string][]*podUsage
	excluded map[string]map[string]struct{}
}

var localCache QuotaManager

func GetLocalCache() *QuotaManager {
	return &localCache
}

var once sync.Once

func NewQuotaManager() *QuotaManager {
	once.Do(func() {
		localCache = QuotaManager{
			Quotas:       make(map[string]*DeviceQuota),
			objectLimits: make(map[string]map[string]map[string]int64),
		}
	})
	return &localCache
}

// Reset drops every quota and all recorded usage. The manager is shared by
// the whole process, so tests use it to start from, and leave behind, an
// empty manager.
func (q *QuotaManager) Reset() {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.Quotas = make(map[string]*DeviceQuota)
	q.objectLimits = make(map[string]map[string]map[string]int64)
	q.scoped = nil
	q.podUsages = nil
}

// FitPodQuota reports whether the pod still fits the namespace quota of
// devType when the current container gets the tentative devices plus the
// candidates. allocated holds the devices of the pod's earlier containers;
// init container usage is collapsed the same way the scheduler records it.
// Neither allocated nor tentative is modified. Usedcores is summed as a plain
// number, so backends that store a core bitmask in it need their own count.
func FitPodQuota(pod *corev1.Pod, allocated *PodDevices, devType string, tentative ContainerDevices, candidates ...ContainerDevice) bool {
	mem, core := PodQuotaUsage(pod, allocated, devType, tentative, candidates...)
	return GetLocalCache().FitQuotaForPod(pod, mem, core, devType)
}

// WithQuotaContainerSlot associates pod with containerIndex while Fit evaluates
// candidate devices for that container inside an existing PodDevices layout.
// Callers must pass a private *corev1.Pod pointer and invoke the returned
// cleanup function when the fit finishes.
func WithQuotaContainerSlot(pod *corev1.Pod, containerIndex int) func() {
	if pod == nil || containerIndex < 0 {
		return func() {}
	}
	q := GetLocalCache()
	q.slotN.Add(1)
	q.containerSlots.Store(pod, containerIndex)
	var once sync.Once
	return func() {
		once.Do(func() {
			q.containerSlots.Delete(pod)
			q.slotN.Add(-1)
		})
	}
}

func (q *QuotaManager) containerSlotFor(pod *corev1.Pod) (int, bool) {
	if q.slotN.Load() == 0 || pod == nil {
		return 0, false
	}
	value, ok := q.containerSlots.Load(pod)
	if !ok {
		return 0, false
	}
	idx, ok := value.(int)
	return idx, ok
}

// PodQuotaUsage returns the memory and cores of devType that the pod would
// use if the current container got the tentative devices plus the candidates.
// It is the usage FitPodQuota checks, for backends that check only part of it.
// Neither allocated nor tentative is modified.
func PodQuotaUsage(pod *corev1.Pod, allocated *PodDevices, devType string, tentative ContainerDevices, candidates ...ContainerDevice) (mem, core int64) {
	hypo := PodDevices{}
	if allocated != nil {
		for t, podSingle := range *allocated {
			hypo[t] = append(PodSingleDevice{}, podSingle...)
		}
	}
	cur := append(ContainerDevices{}, tentative...)
	cur = append(cur, candidates...)
	if slot, ok := GetLocalCache().containerSlotFor(pod); ok {
		single := hypo[devType]
		if slot >= len(single) {
			padded := make(PodSingleDevice, slot+1)
			copy(padded, single)
			single = padded
		}
		single[slot] = cur
		hypo[devType] = single
	} else {
		hypo[devType] = append(hypo[devType], cur)
	}

	for _, ctrDevs := range CollapseInitContainerUsage(pod, hypo)[devType] {
		for _, val := range ctrDevs {
			mem += val.Usedmem
			core += val.Usedcores
		}
	}
	return mem, core
}

// QuotaExceeded describes the ResourceQuota blocking admission.
type QuotaExceeded struct {
	Name, Resource string
	Used, Limit    int64
}

// BlockingQuotaForPod returns the first failed quota check, or nil if the pod fits.
func (q *QuotaManager) BlockingQuotaForPod(pod *corev1.Pod, memreq, coresreq int64, deviceName string) *QuotaExceeded {
	var blocked QuotaExceeded
	if q.fitQuotaForPod(pod, memreq, coresreq, deviceName, &blocked) {
		return nil
	}
	return &blocked
}

// FitQuotaForPod checks a request of pod against the quotas without scopes of
// its namespace and against the quotas with scopes that match the pod.
func (q *QuotaManager) FitQuotaForPod(pod *corev1.Pod, memreq int64, coresreq int64, deviceName string) bool {
	return q.fitQuotaForPod(pod, memreq, coresreq, deviceName, nil)
}

func (q *QuotaManager) fitQuotaForPod(pod *corev1.Pod, memreq, coresreq int64, deviceName string, blocked *QuotaExceeded) bool {
	devs, ok := GetDevices()[deviceName]
	if !ok {
		return true
	}
	resourceNames := devs.GetResourceNames()
	q.mutex.RLock()
	defer q.mutex.RUnlock()
	return q.fitQuotaLocked(pod, resourceNames.ResourceMemoryName, resourceNames.ResourceCoreName, memreq, coresreq, blocked) &&
		q.fitScopedLocked(pod, resourceNames.ResourceMemoryName, resourceNames.ResourceCoreName, memreq, coresreq, blocked)
}

// The effective namespace limit is the minimum across unscoped objects.
// Resolve its owner only for a webhook denial, breaking ties by name.
func (q *QuotaManager) describeLimitLocked(namespace, resource string, quota *Quota, blocked *QuotaExceeded) {
	*blocked = QuotaExceeded{Resource: resource, Used: quota.Used, Limit: quota.Limit}
	for name, limits := range q.objectLimits[namespace] {
		if limit, ok := limits[resource]; ok && limit == quota.Limit && (blocked.Name == "" || name < blocked.Name) {
			blocked.Name = name
		}
	}
}

// fitQuotaLocked requires q.mutex to be held for reading.
func (q *QuotaManager) fitQuotaLocked(pod *corev1.Pod, memResourceName, coreResourceName string, memreq, coresreq int64, blocked *QuotaExceeded) bool {
	dq := q.Quotas[pod.Namespace]
	if dq == nil {
		return true
	}
	// Usage can already be over the core limit, for example after the limit is
	// lowered. A pod that asks for no cores adds nothing to it. Read this before
	// simulated usage is added below. Memory is always checked, because a request
	// of 0 can stand for a whole card whose size is not known yet.
	wantsCores := coresreq > 0
	hypo := q.hypotheticalFor(pod)
	memreq += hypo.used(pod.Namespace, memResourceName)
	coresreq += hypo.used(pod.Namespace, coreResourceName)
	memQuota, ok := (*dq)[memResourceName]
	if ok {
		klog.V(4).InfoS("resourceMem quota judging", "quota limit", memQuota.Limit, "used", memQuota.Used, "alloc", memreq)
		if memQuota.LimitSet && memQuota.Used+memreq > memQuota.Limit {
			klog.V(4).InfoS("resourceMem quota not fitted", "limit", memQuota.Limit, "used", memQuota.Used, "alloc", memreq)
			if blocked != nil {
				q.describeLimitLocked(pod.Namespace, memResourceName, memQuota, blocked)
			}
			return false
		}
	}
	coreQuota, ok := (*dq)[coreResourceName]
	if ok && wantsCores && coreQuota.LimitSet && coreQuota.Used+coresreq > coreQuota.Limit {
		klog.V(4).InfoS("resourceCores quota not fitted", "limit", coreQuota.Limit, "used", coreQuota.Used, "alloc", coresreq)
		if blocked != nil {
			q.describeLimitLocked(pod.Namespace, coreResourceName, coreQuota, blocked)
		}
		return false
	}
	return true
}

// OpenHypothetical starts a simulation for pods. The Pods are matched by
// pointer, so callers pass private copies and score those same copies.
func (q *QuotaManager) OpenHypothetical(pods ...*corev1.Pod) *HypotheticalUsage {
	h := &HypotheticalUsage{
		quota:  q,
		pods:   pods,
		nsUsed: make(map[string]map[string]int64),
		usages: make(map[string][]*podUsage),
	}
	q.hypoN.Add(1)
	for _, pod := range pods {
		q.hypothetical.Store(pod, h)
	}
	return h
}

// Close ends the simulation and drops its usage.
func (h *HypotheticalUsage) Close() {
	for _, pod := range h.pods {
		h.quota.hypothetical.Delete(pod)
	}
	h.quota.hypoN.Add(-1)
}

// Add books dev as usage of pod in the simulation. Live quota is unchanged.
func (h *HypotheticalUsage) Add(pod *corev1.Pod, dev PodDevices) {
	usage := countPodDevices(CollapseInitContainerUsage(pod, dev))
	if len(usage) == 0 {
		return
	}
	h.record(pod, scopesOf(pod), usage)
}

// Exclude removes a victim's recorded charge once from this simulation.
// Use the scopes and amounts actually charged, not the victim's requests.
func (h *HypotheticalUsage) Exclude(pod *corev1.Pod) {
	key := podKey(pod)
	if _, ok := h.excluded[pod.Namespace][key]; ok {
		return
	}
	h.quota.mutex.RLock()
	defer h.quota.mutex.RUnlock()
	entry := h.quota.podUsages[pod.Namespace][key]
	if entry == nil {
		return
	}
	delta := make(map[string]int64, len(entry.usage))
	for name, used := range entry.usage {
		delta[name] = -used
	}
	if h.excluded == nil {
		h.excluded = make(map[string]map[string]struct{})
	}
	if h.excluded[pod.Namespace] == nil {
		h.excluded[pod.Namespace] = make(map[string]struct{})
	}
	h.excluded[pod.Namespace][key] = struct{}{}
	h.record(pod, entry.scopes, delta)
}

func (h *HypotheticalUsage) record(pod *corev1.Pod, scopes podScopes, usage map[string]int64) {
	if h.nsUsed[pod.Namespace] == nil {
		h.nsUsed[pod.Namespace] = make(map[string]int64, len(usage))
	}
	for name, val := range usage {
		h.nsUsed[pod.Namespace][name] += val
	}
	h.usages[pod.Namespace] = append(h.usages[pod.Namespace], &podUsage{scopes: scopes, usage: usage})
}

func (h *HypotheticalUsage) used(ns, res string) int64 {
	if h == nil {
		return 0
	}
	return h.nsUsed[ns][res]
}

func (h *HypotheticalUsage) scoped(ns string, sq *scopedQuota, res string) int64 {
	if h == nil {
		return 0
	}
	var total int64
	for _, entry := range h.usages[ns] {
		if sq.matches(entry.scopes) {
			total += entry.usage[res]
		}
	}
	return total
}

// hypotheticalFor returns the simulation pod belongs to, or nil.
func (q *QuotaManager) hypotheticalFor(pod *corev1.Pod) *HypotheticalUsage {
	if q.hypoN.Load() == 0 {
		return nil
	}
	value, _ := q.hypothetical.Load(pod)
	h, _ := value.(*HypotheticalUsage)
	return h
}

func countPodDevices(podDev PodDevices) map[string]int64 {
	res := make(map[string]int64)
	for deviceName, podSingle := range podDev {
		devs, ok := GetDevices()[deviceName]
		if !ok {
			continue
		}
		resourceNames := devs.GetResourceNames()
		for _, ctrdevices := range podSingle {
			for _, ctrdevice := range ctrdevices {
				if len(resourceNames.ResourceMemoryName) > 0 {
					res[resourceNames.ResourceMemoryName] += ctrdevice.Usedmem
				}
				if len(resourceNames.ResourceCoreName) > 0 {
					if accounting, ok := devs.(CoreMaskAccounting); ok {
						res[resourceNames.ResourceCoreName] += accounting.CountAllocatedCores(ctrdevice.Usedcores)
					} else {
						res[resourceNames.ResourceCoreName] += ctrdevice.Usedcores
					}
				}
			}
		}
	}
	return res
}

func (q *QuotaManager) AddUsage(pod *corev1.Pod, podDev PodDevices) {
	usage := countPodDevices(podDev)
	if len(usage) == 0 {
		return
	}
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.addUsageLocked(pod.Namespace, usage)
	q.trackPodUsageLocked(pod, nil, usage)
	if klog.V(4).Enabled() {
		for _, val := range q.Quotas {
			for idx, val1 := range *val {
				klog.V(4).Infoln("add usage val=", idx, ":", val1)
			}
		}
	}
}

func (q *QuotaManager) addUsageLocked(namespace string, usage map[string]int64) {
	if q.Quotas[namespace] == nil {
		q.Quotas[namespace] = &DeviceQuota{}
	}
	dp := q.Quotas[namespace]
	for idx, val := range usage {
		if _, ok := (*dp)[idx]; !ok {
			(*dp)[idx] = &Quota{
				Used:  0,
				Limit: 0,
			}
		}
		(*dp)[idx].Used += val
	}
}

func (q *QuotaManager) RmUsage(pod *corev1.Pod, podDev PodDevices) {
	usage := countPodDevices(podDev)
	if len(usage) == 0 {
		return
	}
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.rmUsageLocked(pod.Namespace, usage)
	q.trackPodUsageLocked(pod, usage, nil)
	if klog.V(4).Enabled() {
		for _, val := range q.Quotas {
			for idx, val1 := range *val {
				klog.V(4).Infoln("after val=", idx, ":", val1)
			}
		}
	}
}

func (q *QuotaManager) rmUsageLocked(namespace string, usage map[string]int64) {
	dp, ok := q.Quotas[namespace]
	if !ok {
		return
	}
	for idx, val := range usage {
		if qInfo, ok := (*dp)[idx]; ok && qInfo != nil {
			qInfo.Used -= val
			if qInfo.Used < 0 {
				klog.V(4).InfoS("RmUsage: clamping negative Used to zero", "quota", idx, "val", val)
				qInfo.Used = 0
			}
		}
		q.pruneLocked(namespace, idx)
	}
}

// pruneLocked drops the entry of resourceName in namespace once nothing uses
// it and no ResourceQuota limits it, and the namespace once it has no entries
// left. fitQuotaLocked reads a missing entry the same way, but every namespace
// that ever ran a device pod gets one, so keeping them would grow Quotas and
// the quota metrics until the scheduler restarts. It requires q.mutex to be
// held.
func (q *QuotaManager) pruneLocked(namespace, resourceName string) {
	dp := q.Quotas[namespace]
	if dp == nil {
		return
	}
	if quotaInfo, ok := (*dp)[resourceName]; ok && (quotaInfo == nil || (quotaInfo.Used == 0 && !quotaInfo.LimitSet)) {
		delete(*dp, resourceName)
	}
	if len(*dp) == 0 {
		delete(q.Quotas, namespace)
	}
}

func (q *QuotaManager) ReplaceUsage(pod *corev1.Pod, oldDevices, newDevices PodDevices) {
	oldUsage := countPodDevices(oldDevices)
	newUsage := countPodDevices(newDevices)
	if len(oldUsage) == 0 && len(newUsage) == 0 {
		return
	}
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.rmUsageLocked(pod.Namespace, oldUsage)
	q.addUsageLocked(pod.Namespace, newUsage)
	q.trackPodUsageLocked(pod, oldUsage, newUsage)
}

func IsManagedQuota(quotaName string) bool {
	for _, val := range GetDevices() {
		names := val.GetResourceNames()
		if len(names.ResourceMemoryName) > 0 && names.ResourceMemoryName == quotaName {
			return true
		}
		if len(names.ResourceCoreName) > 0 && names.ResourceCoreName == quotaName {
			return true
		}
	}
	return false
}

type memoryQuotaConverter interface {
	MemoryQuotaMiB(quantity resource.Quantity) (int64, bool)
}

// scaledQuotaLimit converts a ResourceQuota limit into the unit Used is
// recorded in. Opted-in backends interpret quantities as their pod path does.
// It reports false when the scaled limit overflows int64.
func scaledQuotaLimit(resourceName string, limit int64, quantity resource.Quantity) (int64, bool) {
	for _, val := range GetDevices() {
		names := val.GetResourceNames()
		if names.ResourceMemoryName != resourceName || names.MemoryFactor <= 1 {
			continue
		}
		if converter, ok := val.(memoryQuotaConverter); ok {
			return converter.MemoryQuotaMiB(quantity)
		}
		if limit > math.MaxInt64/names.MemoryFactor {
			return 0, false
		}
		return limit * names.MemoryFactor, true
	}
	return limit, true
}

func (q *QuotaManager) AddQuota(quota *corev1.ResourceQuota) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.addQuotaLocked(quota, true)
	q.logQuotasLocked()
}

func (q *QuotaManager) DelQuota(quota *corev1.ResourceQuota) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.delQuotaLocked(quota)
	q.logQuotasLocked()
}

// UpdateQuota swaps oldQuota's limits for newQuota's without releasing the lock
// in between. Doing it as DelQuota followed by AddQuota would leave the limits
// zeroed for the gap between the two, and FitQuotaForPod reads a zero limit as no
// limit, so a check landing in that gap is waved through. The kube quota
// controller rewrites status.used on every pod event, so updates arrive
// constantly while pods are being scheduled.
func (q *QuotaManager) UpdateQuota(oldQuota, newQuota *corev1.ResourceQuota) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	if oldQuota != nil {
		q.delQuotaLocked(oldQuota)
	}
	if newQuota != nil {
		// Warnings are repeated only when the limits themselves change.
		hardChanged := oldQuota == nil || !equality.Semantic.DeepEqual(oldQuota.Spec.Hard, newQuota.Spec.Hard)
		q.addQuotaLocked(newQuota, hardChanged)
	}
	q.logQuotasLocked()
}

// recalcLimitLocked recalculates the effective limit for a namespace and resource
// by taking the minimum limit across all ResourceQuota objects in that namespace.
// It requires q.mutex to be held.
func (q *QuotaManager) recalcLimitLocked(namespace, resourceName string) {
	var minLimit int64
	var found bool

	if nsObjs, ok := q.objectLimits[namespace]; ok {
		for _, objLimits := range nsObjs {
			if limit, ok := objLimits[resourceName]; ok {
				if !found || limit < minLimit {
					minLimit = limit
					found = true
				}
			}
		}
	}

	if q.Quotas[namespace] == nil {
		if !found {
			return
		}
		q.Quotas[namespace] = &DeviceQuota{}
	}
	dp := q.Quotas[namespace]
	quotaInfo, ok := (*dp)[resourceName]
	if !ok {
		if !found {
			return
		}
		quotaInfo = &Quota{}
		(*dp)[resourceName] = quotaInfo
	}

	if found {
		quotaInfo.Limit = minLimit
		quotaInfo.LimitSet = true
	} else {
		quotaInfo.Limit = 0
		quotaInfo.LimitSet = false
		q.pruneLocked(namespace, resourceName)
	}
}

// isScopedQuota returns true if the ResourceQuota defines scopes or non-empty scope selectors.
// Such a quota limits only the pods its scopes match, so it is kept apart from
// the namespace limits and checked by FitQuotaForPod.
func isScopedQuota(quota *corev1.ResourceQuota) bool {
	if quota == nil {
		return false
	}
	hasScopeSelector := quota.Spec.ScopeSelector != nil && len(quota.Spec.ScopeSelector.MatchExpressions) > 0
	return len(quota.Spec.Scopes) > 0 || hasScopeSelector
}

// managedLimits returns the limits of the quota on resources HAMi manages,
// in the unit usage is recorded in.
func managedLimits(quota *corev1.ResourceQuota, logOverflow bool) map[string]int64 {
	limits := make(map[string]int64)
	for idx, val := range quota.Spec.Hard {
		value, ok := val.AsInt64()
		if ok {
			dn, ok := managedQuotaName(idx)
			if !ok {
				continue
			}
			scaled, ok := scaledQuotaLimit(dn, value, val)
			if !ok {
				if logOverflow {
					klog.ErrorS(nil, "quota limit overflows int64 after applying memory factor",
						"namespace", quota.Namespace, "quotaName", quota.Name, "resource", idx, "raw", value)
				}
				continue
			}
			if previous, found := limits[dn]; !found || scaled < previous {
				limits[dn] = scaled
			}
			klog.V(4).InfoS("quota set:", "quotaName", quota.Name, "idx=", idx, "val", value)
		}
	}
	return limits
}

// addQuotaLocked requires q.mutex to be held.
func (q *QuotaManager) addQuotaLocked(quota *corev1.ResourceQuota, logOverflow bool) {
	if quota == nil {
		return
	}
	newObjLimits := managedLimits(quota, logOverflow)
	if isScopedQuota(quota) {
		q.addScopedQuotaLocked(quota, newObjLimits)
		return
	}
	if q.objectLimits == nil {
		q.objectLimits = make(map[string]map[string]map[string]int64)
	}

	affectedResources := make(map[string]struct{})
	for dn := range newObjLimits {
		affectedResources[dn] = struct{}{}
	}

	// If this quota object previously existed in state, track any resources it no longer specifies
	if nsObjs, ok := q.objectLimits[quota.Namespace]; ok {
		if oldLimits, ok := nsObjs[quota.Name]; ok {
			for res := range oldLimits {
				affectedResources[res] = struct{}{}
			}
		}
	}

	if len(newObjLimits) > 0 {
		if q.objectLimits[quota.Namespace] == nil {
			q.objectLimits[quota.Namespace] = make(map[string]map[string]int64)
		}
		q.objectLimits[quota.Namespace][quota.Name] = newObjLimits
	} else {
		if nsObjs, ok := q.objectLimits[quota.Namespace]; ok {
			delete(nsObjs, quota.Name)
			if len(nsObjs) == 0 {
				delete(q.objectLimits, quota.Namespace)
			}
		}
	}

	for res := range affectedResources {
		q.recalcLimitLocked(quota.Namespace, res)
	}
}

// delQuotaLocked requires q.mutex to be held.
func (q *QuotaManager) delQuotaLocked(quota *corev1.ResourceQuota) {
	if quota == nil {
		return
	}
	q.delScopedQuotaLocked(quota)
	if q.objectLimits == nil {
		return
	}

	affectedResources := make(map[string]struct{})

	if nsObjs, ok := q.objectLimits[quota.Namespace]; ok {
		if objLimits, ok := nsObjs[quota.Name]; ok {
			for res := range objLimits {
				affectedResources[res] = struct{}{}
			}
			delete(nsObjs, quota.Name)
			if len(nsObjs) == 0 {
				delete(q.objectLimits, quota.Namespace)
			}
		}
	}

	if !isScopedQuota(quota) {
		for idx := range quota.Spec.Hard {
			if dn, ok := managedQuotaName(idx); ok {
				affectedResources[dn] = struct{}{}
			}
		}
	}

	for res := range affectedResources {
		q.recalcLimitLocked(quota.Namespace, res)
		klog.V(4).InfoS("quota remove:", "quotaName", quota.Name, "res", res)
	}
}

// managedQuotaName maps a ResourceQuota key to the device resource it limits,
// reporting false for keys this manager does not track.
func managedQuotaName(idx corev1.ResourceName) (string, bool) {
	dn, ok := strings.CutPrefix(idx.String(), "limits.")
	if !ok {
		dn, ok = strings.CutPrefix(idx.String(), "requests.")
		if !ok {
			return "", false
		}
	}
	if !IsManagedQuota(dn) {
		return "", false
	}
	return dn, true
}

// UnenforcedLimit is a "limits." key of a ResourceQuota that limits nothing.
type UnenforcedLimit struct {
	// Resource is the key without its "limits." prefix.
	Resource string
	// Count is set for the device count resource of a backend, which Kubernetes
	// enforces under the "requests." prefix.
	Count bool
}

// UnenforcedLimits returns the "limits." keys of quota, sorted by name, that
// share a domain such as nvidia.com with a device backend but that HAMi does
// not enforce. Kubernetes counts extended resources only under "requests.", so
// it does not enforce them either.
func UnenforcedLimits(quota *corev1.ResourceQuota) []UnenforcedLimit {
	var unenforced []UnenforcedLimit
	for key := range quota.Spec.Hard {
		name, ok := strings.CutPrefix(key.String(), "limits.")
		if !ok || IsManagedQuota(name) {
			continue
		}
		domain, _, ok := strings.Cut(name, "/")
		if !ok {
			continue
		}
		known, count := false, false
		for _, dev := range GetDevices() {
			names := dev.GetResourceNames()
			for _, res := range []string{names.ResourceCountName, names.ResourceMemoryName, names.ResourceCoreName} {
				known = known || strings.HasPrefix(res, domain+"/")
			}
			count = count || names.ResourceCountName == name
		}
		if known {
			unenforced = append(unenforced, UnenforcedLimit{Resource: name, Count: count})
		}
	}
	slices.SortFunc(unenforced, func(a, b UnenforcedLimit) int { return strings.Compare(a.Resource, b.Resource) })
	return unenforced
}

// logQuotasLocked requires q.mutex to be held.
func (q *QuotaManager) logQuotasLocked() {
	if !klog.V(4).Enabled() {
		return
	}
	for _, val := range q.Quotas {
		for idx, val1 := range *val {
			klog.V(4).Infoln("after val=", idx, ":", val1)
		}
	}
}

func (q *QuotaManager) GetResourceQuota() map[string]*DeviceQuota {
	quotasCopy := make(map[string]*DeviceQuota)
	q.mutex.RLock()
	defer q.mutex.RUnlock()
	for ns, dq := range q.Quotas {
		curDQ := &DeviceQuota{}
		for name, quota := range *dq {
			(*curDQ)[name] = &Quota{
				Used:     quota.Used,
				Limit:    quota.Limit,
				LimitSet: quota.LimitSet,
			}
		}
		quotasCopy[ns] = curDQ
	}
	return quotasCopy
}
