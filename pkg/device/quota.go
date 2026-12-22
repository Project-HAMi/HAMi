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
	"runtime"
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
	// hypoMu guards hypothetical gang-simulation usage. hypoN is non-zero
	// only while some goroutine has a session open, so Fit skips the
	// goroutine lookup on the live scheduling path.
	hypoMu    sync.Mutex
	hypoN     atomic.Int32
	hypoByGID map[int64]*hypotheticalSession
}

// hypotheticalSession is one goroutine's gang-simulation quota. Other
// goroutines keep reading live usage, so a simulation cannot make a
// concurrent admission fail a quota check it would otherwise pass.
type hypotheticalSession struct {
	nsUsed map[string]map[string]int64
	pods   map[string]map[string]*podUsage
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
	hypo[devType] = append(hypo[devType], cur)

	for _, ctrDevs := range CollapseInitContainerUsage(pod, hypo)[devType] {
		for _, val := range ctrDevs {
			mem += val.Usedmem
			core += val.Usedcores
		}
	}
	return mem, core
}

// FitQuotaForPod checks a request of pod against the quotas without scopes of
// its namespace and against the quotas with scopes that match the pod.
func (q *QuotaManager) FitQuotaForPod(pod *corev1.Pod, memreq int64, coresreq int64, deviceName string) bool {
	devs, ok := GetDevices()[deviceName]
	if !ok {
		return true
	}
	resourceNames := devs.GetResourceNames()
	q.mutex.RLock()
	defer q.mutex.RUnlock()
	return q.fitQuotaLocked(pod.Namespace, resourceNames.ResourceMemoryName, resourceNames.ResourceCoreName, memreq, coresreq) &&
		q.fitScopedLocked(pod, resourceNames.ResourceMemoryName, resourceNames.ResourceCoreName, memreq, coresreq)
}

// fitQuotaLocked requires q.mutex to be held for reading.
func (q *QuotaManager) fitQuotaLocked(ns, memResourceName, coreResourceName string, memreq, coresreq int64) bool {
	extraMem := q.hypotheticalUsage(ns, memResourceName)
	extraCore := q.hypotheticalUsage(ns, coreResourceName)
	dq := q.Quotas[ns]
	if dq == nil {
		return true
	}
	memQuota, ok := (*dq)[memResourceName]
	if ok {
		klog.V(4).InfoS("resourceMem quota judging", "quota limit", memQuota.Limit, "used", memQuota.Used, "alloc", memreq)
		if memQuota.LimitSet && memQuota.Used+extraMem+memreq > memQuota.Limit {
			klog.V(4).InfoS("resourceMem quota not fitted", "limit", memQuota.Limit, "used", memQuota.Used, "alloc", memreq)
			return false
		}
	}
	coreQuota, ok := (*dq)[coreResourceName]
	if ok && coreQuota.LimitSet && coreQuota.Used+extraCore+coresreq > coreQuota.Limit {
		klog.V(4).InfoS("resourceCores quota not fitted", "limit", coreQuota.Limit, "used", coreQuota.Used, "alloc", coresreq)
		return false
	}
	return true
}

// OpenHypothetical starts an isolated quota session for this goroutine.
// Gang simulation adds hypothetical member usage here so the next member is
// checked against the whole assignment, without publishing that usage.
func (q *QuotaManager) OpenHypothetical() {
	if q == nil {
		return
	}
	q.hypoMu.Lock()
	defer q.hypoMu.Unlock()
	if q.hypoByGID == nil {
		q.hypoByGID = make(map[int64]*hypotheticalSession)
	}
	gid := currentGID()
	if _, exists := q.hypoByGID[gid]; !exists {
		q.hypoN.Add(1)
	}
	q.hypoByGID[gid] = &hypotheticalSession{
		nsUsed: make(map[string]map[string]int64),
		pods:   make(map[string]map[string]*podUsage),
	}
}

// CloseHypothetical drops this goroutine's simulation session.
func (q *QuotaManager) CloseHypothetical() {
	if q == nil {
		return
	}
	q.hypoMu.Lock()
	defer q.hypoMu.Unlock()
	gid := currentGID()
	if _, ok := q.hypoByGID[gid]; !ok {
		return
	}
	delete(q.hypoByGID, gid)
	q.hypoN.Add(-1)
}

// AddHypothetical records dev as usage of pod inside the open simulation
// session. Live quota is unchanged. A call with no open session does nothing.
func (q *QuotaManager) AddHypothetical(pod *corev1.Pod, dev PodDevices) {
	if q == nil || pod == nil || q.hypoN.Load() == 0 {
		return
	}
	usage := countPodDevices(CollapseInitContainerUsage(pod, dev))
	if len(usage) == 0 {
		return
	}
	q.hypoMu.Lock()
	defer q.hypoMu.Unlock()
	session := q.hypoByGID[currentGID()]
	if session == nil {
		return
	}
	nsUsed := session.nsUsed[pod.Namespace]
	if nsUsed == nil {
		nsUsed = make(map[string]int64, len(usage))
		session.nsUsed[pod.Namespace] = nsUsed
	}
	for name, val := range usage {
		nsUsed[name] += val
	}
	nsPods := session.pods[pod.Namespace]
	if nsPods == nil {
		nsPods = make(map[string]*podUsage)
		session.pods[pod.Namespace] = nsPods
	}
	key := podKey(pod)
	entry := nsPods[key]
	if entry == nil {
		entry = &podUsage{scopes: scopesOf(pod), usage: make(map[string]int64, len(usage))}
		nsPods[key] = entry
	}
	for name, val := range usage {
		entry.usage[name] += val
	}
}

func (q *QuotaManager) hypotheticalUsage(ns, res string) int64 {
	if q == nil || res == "" || q.hypoN.Load() == 0 {
		return 0
	}
	q.hypoMu.Lock()
	defer q.hypoMu.Unlock()
	session := q.hypoByGID[currentGID()]
	if session == nil {
		return 0
	}
	return session.nsUsed[ns][res]
}

func (q *QuotaManager) hypotheticalScoped(ns string, sq *scopedQuota, res string) int64 {
	if q == nil || sq == nil || res == "" || q.hypoN.Load() == 0 {
		return 0
	}
	q.hypoMu.Lock()
	defer q.hypoMu.Unlock()
	session := q.hypoByGID[currentGID()]
	if session == nil {
		return 0
	}
	var total int64
	for _, entry := range session.pods[ns] {
		if entry != nil && sq.matches(entry.scopes) {
			total += entry.usage[res]
		}
	}
	return total
}

func currentGID() int64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	line := buf[:n]
	const prefix = "goroutine "
	if len(line) < len(prefix) || string(line[:len(prefix)]) != prefix {
		return 0
	}
	var id int64
	for _, c := range line[len(prefix):] {
		if c < '0' || c > '9' {
			break
		}
		id = id*10 + int64(c-'0')
	}
	return id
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
