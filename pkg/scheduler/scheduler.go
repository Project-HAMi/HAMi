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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	appslisters "k8s.io/client-go/listers/apps/v1"
	batchlisters "k8s.io/client-go/listers/batch/v1"
	coordinationv1 "k8s.io/client-go/listers/coordination/v1"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	policylisters "k8s.io/client-go/listers/policy/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/googletpu"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	metrics "github.com/Project-HAMi/HAMi/pkg/metrics"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/tracing"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/leaderelection"
	nodelockutil "github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

const (
	defaultResync                  = 1 * time.Hour
	syncedPollPeriod               = 100 * time.Millisecond
	superpodInformerSyncTimeout    = 30 * time.Second
	superpodInformerSyncPollPeriod = 100 * time.Millisecond

	// sessionReconcileTimeout caps how long the Lupine server and session stub
	// reconcile may hold the scheduler lock it runs under.
	sessionReconcileTimeout = 30 * time.Second
)

type Scheduler struct {
	*nodeManager
	podManager    *device.PodManager
	quotaManager  *device.QuotaManager
	leaderManager leaderelection.LeaderManager

	stopCh       chan struct{}
	stopOnce     sync.Once
	nodeNotify   chan struct{}
	leaderNotify chan struct{}

	kubeClient              kubernetes.Interface
	informerFactory         informers.SharedInformerFactory
	podLister               listerscorev1.PodLister
	nodeLister              listerscorev1.NodeLister
	namespaceLister         listerscorev1.NamespaceLister
	namespaceSynced         cache.InformerSynced
	quotaLister             listerscorev1.ResourceQuotaLister
	leaseLister             coordinationv1.LeaseLister
	replicaSetLister        appslisters.ReplicaSetLister
	statefulSetLister       appslisters.StatefulSetLister
	jobLister               batchlisters.JobLister
	superpodInformerMu      sync.Mutex
	superpodInformersSynced bool
	superpodInformerTimeout time.Duration
	// topology caches the interconnect hierarchy rebuilt from node labels.
	topology atomic.Pointer[topologyView]
	// topologyDomainLease keeps Domain Lease claims so two topology gangs
	// cannot both pass a read-only capacity check and then strand each other.
	topologyDomainLease *topologyDomainLeaseStore
	// topologyGangBound records hard-gang members that Bound successfully on
	// this replica before the informer reflects Spec.NodeName. Guarded by
	// allocLock. Values are topology group keys.
	topologyGangBound map[k8stypes.UID]string
	// topologyGangLeaseAdmitted records hard-gang Pods whose live Filter
	// created a Domain Lease claim. Bind uses this when the topology view is
	// cleared (for example after leadership loss) so ProtectBind is not
	// skipped for an expired admission. Guarded by allocLock.
	topologyGangLeaseAdmitted map[k8stypes.UID]string
	// topologyClaimsRestored is false until this replica rebuilt the claims of
	// half placed gangs after it started or became leader.
	topologyClaimsRestored atomic.Bool
	// Preempt reads PodDisruptionBudgets, and looks up pods by UID.
	pdbLister  policylisters.PodDisruptionBudgetLister
	pdbSynced  cache.InformerSynced
	podIndexer cache.Indexer
	// GPUReservations, nil unless config.GPUReservations is set.
	reservationLister cache.GenericLister
	dynamicClient     dynamic.Interface
	// deletedOwners records when pods were deleted while reservations are
	// on, so a reservation for a pod UID that is gone is released.
	deletedOwners deletedOwners
	//Node Overview
	overviewstatus map[string]*NodeUsage
	// printedLog records the nodes whose devices have already been logged at
	// info level, so a re-registration logs at V(5) instead. It is pruned when
	// a node is deleted, both to keep it bounded under node churn and so a node
	// that returns under the same name is logged as newly added again.
	printedLog    map[string]bool
	eventRecorder record.EventRecorder
	started       uint32 // 0 = false, 1 = true

	lock   sync.RWMutex
	synced atomic.Bool

	lastSyncSuccessTime atomic.Int64

	// allocLock serializes reservation mutations between Filter, the NUMA
	// refit (RefitNumaAllocation), and pod adds/updates/removals, so these
	// paths cannot observe or produce half-applied accounting.
	allocLock sync.Mutex

	// refitWrites keeps the last NUMA refit this replica made for each pod,
	// until the informer shows a newer state. Guarded by allocLock.
	refitWrites map[k8stypes.UID]refitWrite

	// filterWrites keeps the allocation the last Filter on this replica wrote
	// to each pod, until the informer shows it. Guarded by allocLock.
	filterWrites map[k8stypes.UID]filterWrite

	// preemptionPlans keeps the devices Preempt planned for each pod, see
	// nominatedReservations. Guarded by allocLock.
	preemptionPlans map[k8stypes.UID]*preemptionPlan

	// releasedReservations keeps, for each unbound pod whose reservation was
	// released after a failed scheduling cycle, the allocation released, so
	// informer events do not add it back (#3484). Guarded by releasedMu.
	releasedReservations map[k8stypes.UID]releasedReservation
	releasedMu           sync.Mutex

	// allocationCleanups tracks the patches that clear released allocations
	// from their pods.
	allocationCleanups sync.WaitGroup
	// allocationCleanupBackoff is the first wait before such a patch is tried
	// again; zero means releasedAllocationRetryInitial.
	allocationCleanupBackoff time.Duration

	// timedOutPods keeps the bind-time of each pod counted as an allocate
	// timeout, so a bind is counted once. Guarded by timeoutLock.
	timeoutLock  sync.Mutex
	timedOutPods map[k8stypes.UID]string

	// filterFailures keeps, for each pending pod, the last failed Filter
	// recorded as a span, so the same failure again is counted instead of
	// recorded. Guarded by filterFailureLock.
	filterFailureLock sync.Mutex
	filterFailures    map[k8stypes.UID]filterFailure

	allocationMetrics     *metrics.SchedulerOutcomeMetrics
	allocationMetricsOnce sync.Once
}

// NewScheduler initializes the scheduler's managers and outcome metrics.
func NewScheduler() *Scheduler {
	klog.InfoS("Initializing HAMi scheduler")
	s := &Scheduler{
		stopCh:                  make(chan struct{}),
		overviewstatus:          make(map[string]*NodeUsage),
		printedLog:              make(map[string]bool),
		nodeNotify:              make(chan struct{}, 1),
		leaderNotify:            make(chan struct{}, 1),
		started:                 0,
		superpodInformerTimeout: superpodInformerSyncTimeout,
		allocationMetrics:       metrics.NewSchedulerOutcomeMetrics(),
	}
	s.nodeManager = newNodeManager()
	s.podManager = device.NewPodManager()
	s.topologyDomainLease = newTopologyDomainLeaseStore(defaultTopologyDomainLeaseTTL)
	s.topologyGangBound = make(map[k8stypes.UID]string)
	s.topologyGangLeaseAdmitted = make(map[k8stypes.UID]string)
	s.quotaManager = device.NewQuotaManager()
	s.leaderManager = leaderelection.NewDummyLeaderManager(true)
	if config.LeaderElect {
		callbacks := leaderelection.LeaderCallbacks{
			OnStartedLeading: func() {
				select {
				case s.leaderNotify <- struct{}{}:
				default:
				}
			},
			OnStoppedLeading: s.onStoppedLeading,
		}
		s.leaderManager = leaderelection.NewLeaderManager(config.HostName, config.LeaderElectResourceNamespace, config.LeaderElectResourceName, callbacks)
	}
	klog.V(2).InfoS("Scheduler initialized successfully")
	return s
}

func (s *Scheduler) onStoppedLeading() {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.overviewstatus = make(map[string]*NodeUsage)
	s.topology.Store(nil)
	s.topologyClaimsRestored.Store(false)
	s.synced.Store(false)
}

func (s *Scheduler) GetQuotaManager() *device.QuotaManager {
	return s.quotaManager
}

func (s *Scheduler) GetPodManager() *device.PodManager {
	return s.podManager
}

func (s *Scheduler) GetLeaderManager() leaderelection.LeaderManager {
	return s.leaderManager
}

// GetAllocationMetrics returns the scheduler's bounded-cardinality outcome metrics.
func (s *Scheduler) GetAllocationMetrics() *metrics.SchedulerOutcomeMetrics {
	s.allocationMetricsOnce.Do(func() {
		if s.allocationMetrics == nil {
			s.allocationMetrics = metrics.NewSchedulerOutcomeMetrics()
		}
	})
	return s.allocationMetrics
}

// deviceTypeForRequests returns the single requested device type, or a bounded
// fallback when the request contains zero or multiple device types.
func requestsDevice(requests device.PodDeviceRequests, deviceType string) bool {
	for _, container := range requests {
		if _, ok := container[deviceType]; ok {
			return true
		}
	}
	return false
}

func deviceTypeForRequests(requests device.PodDeviceRequests) string {
	types := make(map[string]struct{})
	for _, container := range requests {
		for deviceType := range container {
			types[deviceType] = struct{}{}
		}
	}
	if len(types) == 0 {
		return "unknown"
	}
	if len(types) > 1 {
		return "mixed"
	}
	for deviceType := range types {
		return deviceType
	}
	return "unknown"
}

// deviceTypeForPodDevices returns the single allocated device type, or a
// bounded fallback when the allocation contains zero or multiple types.
// Types with only empty rows are Filter padding and are skipped.
func deviceTypeForPodDevices(devices device.PodDevices) string {
	types := make(map[string]struct{})
	for deviceType, rows := range devices {
		if !slices.ContainsFunc(rows, func(row device.ContainerDevices) bool { return len(row) > 0 }) {
			continue
		}
		types[deviceType] = struct{}{}
	}
	if len(types) == 0 {
		return "unknown"
	}
	if len(types) > 1 {
		return "mixed"
	}
	for deviceType := range types {
		return deviceType
	}
	return "unknown"
}

// podAllocationType returns the device type recorded for a cached pod.
func (s *Scheduler) podAllocationType(pod *corev1.Pod) string {
	if s.podManager == nil {
		return "unknown"
	}
	if pi, ok := s.podManager.GetPod(pod); ok {
		return deviceTypeForPodDevices(pi.Devices)
	}
	return "unknown"
}

// bindFailureReason maps internal bind errors to the bounded metric vocabulary.
func bindFailureReason(err error) metrics.SchedulerFailureReason {
	if errors.Is(err, nodelockutil.ErrNodeLockContention) {
		return metrics.FailureReasonLock
	}
	if errors.Is(err, errBindAnnotationPatch) {
		return metrics.FailureReasonAnnotationPatch
	}
	return metrics.FailureReasonBind
}

// errBindAnnotationPatch marks annotation patch failures during binding.
var errBindAnnotationPatch = errors.New("bind annotation patch")

func (s *Scheduler) doNodeNotify() {
	select {
	case s.nodeNotify <- struct{}{}:
	default:
	}
}

func (s *Scheduler) onAddPod(obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		klog.ErrorS(fmt.Errorf("invalid pod object"), "Failed to process pod addition")
		return
	}
	klog.V(5).InfoS("Pod added", "pod", pod.Name, "namespace", pod.Namespace)
	if util.IsPodInTerminatedState(pod) {
		// Terminal objects can omit annotations; remove any cached usage first.
		s.removePodAllocation(pod)
		return
	}
	assignedNodeName, ok := pod.Annotations[util.AssignedNodeAnnotations]
	if !ok {
		return
	}
	// Unrelated Pods must not wait for allocation or NUMA refit operations.
	s.allocLock.Lock()
	defer s.allocLock.Unlock()
	s.onAddPodLocked(pod, assignedNodeName)
}

// onAddPodLocked restores an assigned pod's accounting with allocLock held.
func (s *Scheduler) onAddPodLocked(pod *corev1.Pod, assignedNodeName string) {
	if util.IsPodTerminating(pod) {
		// A terminating pod still holds its devices. When it is already
		// cached, refresh the object; when it is not (the informer's initial
		// sync after a scheduler restart replays it as an add), fall through
		// so its usage is accounted instead of silently dropped.
		if _, cached := s.podManager.GetPod(pod); cached {
			klog.V(5).InfoS("Pod is terminating but holding locks, preserving cache", "pod", pod.Name)
			s.podManager.UpdatePod(pod)
			s.quotaManager.RefreshPodScopes(pod)
			return
		}
	}

	if s.reservationReleased(pod) {
		// A failed scheduling cycle released this allocation (#3484); the
		// pod keeps its annotations until they are cleared or a new Filter
		// rewrites them.
		klog.V(5).InfoS("Skipping a released reservation", "pod", klog.KObj(pod))
		return
	}
	if pod.Spec.NodeName != "" {
		s.forgetReleasedReservation(pod.UID)
	}

	rawDevices, err := device.DecodePodDevices(device.SupportDevices, pod.Annotations)
	if err != nil {
		if pod.Spec.NodeName != "" {
			s.recordAllocationDecodeFailureEvent(pod, pod.Spec.NodeName, err)
		}
		klog.ErrorS(err, "failed to decode pod devices", "pod", klog.KObj(pod), "assignedNode", assignedNodeName, "nodeName", pod.Spec.NodeName)
		return
	}
	device.AlignLegacyInitSlots(pod, rawDevices)

	effectiveDevices := device.CollapseInitContainerUsage(pod, rawDevices)

	if s.podManager.AddPodWithRawDevices(pod, assignedNodeName, effectiveDevices, rawDevices) {
		s.quotaManager.AddUsage(pod, effectiveDevices)
	}
}

func (s *Scheduler) onUpdatePod(oldObj, newObj any) {
	newPod, ok := newObj.(*corev1.Pod)
	if !ok {
		return
	}
	oldPod, _ := oldObj.(*corev1.Pod)
	// A relist can report a delete and same-name recreation as one update.
	if oldPod != nil && oldPod.UID != newPod.UID {
		s.clearAllocateTimeout(oldPod)
		s.clearFilterFailure(oldPod)
		s.forgetReleasedReservation(oldPod.UID)
		if config.GPUReservations {
			s.deletedOwners.add(oldPod.UID, time.Now())
		}

		node, assigned := newPod.Annotations[util.AssignedNodeAnnotations]
		terminal := util.IsPodInTerminatedState(newPod)
		if terminal {
			s.forgetReleasedReservation(newPod.UID)
		}
		// Ordinary replacements need neither allocation nor gang accounting.
		if !assigned {
			_, oldTracked := s.podManager.GetPod(oldPod)
			_, newTracked := s.podManager.GetPod(newPod)
			_, _, oldGang := topologyHardGangLease(oldPod)
			_, _, newGang := topologyHardGangLease(newPod)
			if !oldTracked && !newTracked && !oldGang && !newGang {
				return
			}
		}

		// Filter and refits must see the replacement as one accounting change.
		s.allocLock.Lock()
		defer s.allocLock.Unlock()
		removed := s.removePodAllocationLocked(oldPod)
		if terminal {
			s.reconcileTopologyGangLease(s.removePodAllocationLocked(newPod))
		} else if assigned {
			s.updatePodLocked(oldPod, newPod, node)
		}
		// The replacement may itself hold a reservation in the same gang.
		s.reconcileTopologyGangLease(removed)
		return
	}
	if oldPod != nil {
		s.observeAllocateResult(oldPod, newPod)
	}

	klog.V(5).InfoS("Pod updated", "pod", klog.KObj(newPod))

	if util.IsPodInTerminatedState(newPod) {
		// Terminated update objects can omit annotations, but cached usage must
		// still be removed to avoid leaving completed Pod allocations accounted.
		s.removePodAllocation(newPod)
		return
	}

	assignedNodeName, ok := newPod.Annotations[util.AssignedNodeAnnotations]
	if !ok {
		// Another replica released this reservation after a failed Bind.
		if oldPod != nil && oldPod.Annotations[util.AssignedNodeAnnotations] != "" && newPod.Spec.NodeName == "" {
			s.allocLock.Lock()
			defer s.allocLock.Unlock()
			if pi, held := s.podManager.GetPod(newPod); held && reservationKey(pi.Pod) == reservationKey(oldPod) {
				s.reconcileTopologyGangLease(s.removePodAllocationLocked(newPod))
			}
		}
		return
	}

	// RefitNumaAllocation reads devices and quota as one accounting snapshot.
	// Serialize pod updates with refits so a refit cannot observe or commit
	// from a stale snapshot.
	s.allocLock.Lock()
	defer s.allocLock.Unlock()
	s.updatePodLocked(oldPod, newPod, assignedNodeName)
}

func (s *Scheduler) updatePodLocked(oldPod, newPod *corev1.Pod, assignedNodeName string) {
	if util.IsPodTerminating(newPod) {
		// A deleting pod still holds its devices and may have changed scope.
		if _, cached := s.podManager.GetPod(newPod); !cached {
			s.onAddPodLocked(newPod, assignedNodeName)
			return
		}
		s.podManager.UpdatePod(newPod)
		s.quotaManager.RefreshPodScopes(newPod)
		return
	}

	// kube-scheduler gave up this cycle after HAMi's Filter reserved
	// devices, for example at a gang's Permit timeout. The extender API has
	// no Unreserve, so release the reservation here (#3484).
	if s.releaseOnSchedulingFailureLocked(oldPod, newPod) {
		return
	}

	pi, exists := s.podManager.GetPod(newPod)
	if !exists {
		s.onAddPodLocked(newPod, assignedNodeName)
		return
	}

	// Scope fields such as activeDeadlineSeconds can change on a running pod.
	s.quotaManager.RefreshPodScopes(newPod)
	if s.syncNodeLocked(newPod, pi, assignedNodeName) {
		return
	}
	s.podManager.UpdatePod(newPod)

	// A recreated pod has no previous informer object of its own, but a
	// local Filter may already have reserved devices for this UID.
	if oldPod == nil || oldPod.UID != newPod.UID {
		oldPod = pi.Pod
	}
	s.syncAllocationLocked(oldPod, newPod)
}

// filterWriteSettle is how long the replica that ran a Filter skips updates
// that do not show its patch yet.
const filterWriteSettle = time.Minute

// filterWrite is what a Filter on this replica wrote to a pod: the node, the
// time and the devices, and when.
type filterWrite struct {
	annotations map[string]string
	scheduled   *corev1.PodCondition
	at          time.Time
}

// shownBy reports whether pod carries the write.
func (w filterWrite) shownBy(pod *corev1.Pod) bool {
	for key, value := range w.annotations {
		if pod.Annotations[key] != value {
			return false
		}
	}
	return true
}

// recordFilterWrite remembers what a Filter wrote until the informer shows
// it. See syncNodeLocked. Callers hold allocLock.
func (s *Scheduler) recordFilterWrite(pod *corev1.Pod, patch map[string]string) {
	written := map[string]string{
		util.AssignedNodeAnnotations: patch[util.AssignedNodeAnnotations],
		util.AssignedTimeAnnotations: patch[util.AssignedTimeAnnotations],
		util.AllocationIDAnnotation:  patch[util.AllocationIDAnnotation],
	}
	for _, key := range device.SupportDevices {
		if value, ok := patch[key]; ok {
			written[key] = value
		}
	}
	if s.filterWrites == nil {
		s.filterWrites = make(map[k8stypes.UID]filterWrite)
	}
	s.filterWrites[pod.UID] = filterWrite{
		annotations: written,
		scheduled:   podScheduledCondition(pod).DeepCopy(),
		at:          time.Now(),
	}
}

// syncNodeLocked follows a pod that a Filter moved to another node after a
// failed bind (#3435). A replica that did not run the Filter, like a standby,
// drops the old allocation and adds the pod again from its annotations, as a
// restart does. The replica that ran the Filter has already updated its
// cache, so it skips older updates until its patch shows up, for up to a
// minute.
//
// It reports whether the update is fully handled. Callers hold allocLock.
func (s *Scheduler) syncNodeLocked(pod *corev1.Pod, pi *device.PodInfo, nodeName string) bool {
	moved := pi.NodeID != nodeName
	if write, pending := s.filterWrites[pod.UID]; pending {
		shown := write.shownBy(pod)
		if !shown && time.Since(write.at) < filterWriteSettle {
			return true
		}
		delete(s.filterWrites, pod.UID)
		// A minute without the patch means another replica wrote the pod
		// since, so follow the pod.
		moved = moved || !shown
	}
	if !moved {
		return false
	}
	if old, ok := s.podManager.TakeAndDeletePod(pod); ok {
		s.quotaManager.RmUsage(pod, old.Devices)
	}
	delete(s.refitWrites, pod.UID)
	klog.InfoS("Pod allocation moved, adding the pod again from annotations",
		"pod", klog.KObj(pod), "oldNode", pi.NodeID, "newNode", nodeName)
	s.onAddPodLocked(pod, nodeName)
	return true
}

// allocationRewritten reports whether an update changed a pod's device
// allocation on the same node, as a NUMA refit does. The first assignment
// and a removed allocation don't count.
func allocationRewritten(oldPod, newPod *corev1.Pod) bool {
	if oldPod.Annotations[util.AssignedNodeAnnotations] != newPod.Annotations[util.AssignedNodeAnnotations] {
		return false
	}
	for _, key := range device.SupportDevices {
		before, after := oldPod.Annotations[key], newPod.Annotations[key]
		if before != "" && after != "" && before != after {
			return true
		}
	}
	return false
}

// syncAllocationLocked updates a tracked pod's devices and quota when an
// update changes its allocation, for example after a NUMA refit on another
// replica (#3366).
//
// The replica that did the refit has already updated its cache. Updates that
// still show the old devices are older than the refit, so for up to a minute
// they are skipped. Callers hold allocLock.
func (s *Scheduler) syncAllocationLocked(oldObj any, newPod *corev1.Pod) {
	oldPod, _ := oldObj.(*corev1.Pod)
	rewritten := oldPod != nil && allocationRewritten(oldPod, newPod)
	write, pending := s.refitWrites[newPod.UID]
	if !rewritten && !pending {
		return
	}

	rawDevices, err := device.DecodePodDevices(device.SupportDevices, newPod.Annotations)
	if err != nil {
		// Report it only on the update that changed the allocation.
		if rewritten {
			if newPod.Spec.NodeName != "" {
				s.recordAllocationDecodeFailureEvent(newPod, newPod.Spec.NodeName, err)
			}
			klog.ErrorS(err, "failed to decode updated pod devices, keeping the cached allocation", "pod", klog.KObj(newPod))
		}
		return
	}
	if pending {
		if write.predates(rawDevices) {
			// The refit's own update arrives within seconds. An update that
			// still shows the old devices after a minute means another
			// replica moved the container back, so follow it.
			if time.Since(write.at) < refitWriteSettle {
				return
			}
			rewritten = true
		}
		delete(s.refitWrites, newPod.UID)
	}
	// A refit records positions in the annotation as written, so align only
	// after comparing with it.
	device.AlignLegacyInitSlots(newPod, rawDevices)
	if !rewritten {
		return
	}

	effective := device.CollapseInitContainerUsage(newPod, rawDevices)
	if oldDevices, ok := s.podManager.ReplacePodDevices(newPod, effective, rawDevices); ok {
		s.quotaManager.ReplaceUsage(newPod, oldDevices, effective)
		klog.InfoS("Pod allocation rewritten, rebuilt devices from annotations",
			"pod", klog.KObj(newPod),
			"oldDevices", oldDevices,
			"newDevices", effective,
		)
	}
}

// observeAllocateResult counts the device plugin result once, when bind-phase leaves allocating.
func (s *Scheduler) observeAllocateResult(oldPod, newPod *corev1.Pod) {
	if oldPod.UID != newPod.UID {
		s.clearAllocateTimeout(oldPod)
		return
	}
	if oldPod.Annotations[util.DeviceBindPhase] != util.DeviceBindAllocating ||
		newPod.Annotations[util.DeviceBindPhase] == util.DeviceBindAllocating {
		return
	}
	if !s.leaderManager.IsLeader() {
		return
	}
	if s.clearAllocateTimeout(newPod) {
		klog.InfoS("Allocate result after timeout was not counted", "pod", klog.KObj(newPod), "bindPhase", newPod.Annotations[util.DeviceBindPhase])
		return
	}
	switch newPod.Annotations[util.DeviceBindPhase] {
	case util.DeviceBindSuccess:
		deviceType := s.podAllocationType(newPod)
		s.GetAllocationMetrics().ObserveAllocation("allocate", deviceType)
		if d, ok := allocationDuration(newPod, time.Now()); ok {
			s.GetAllocationMetrics().ObserveAllocationDuration(deviceType, d)
		}
	case util.DeviceBindFailed:
		s.GetAllocationMetrics().ObserveAllocationFailure("allocate", s.podAllocationType(newPod), metrics.FailureReasonDevicePlugin)
	}
}

// allocationDuration returns the seconds from the pod's bind-time to now.
// It reports false when bind-time is missing, malformed, or in the future.
func allocationDuration(pod *corev1.Pod, now time.Time) (float64, bool) {
	bindTime, err := strconv.ParseInt(pod.Annotations[util.BindTimeAnnotations], 10, 64)
	if err != nil {
		return 0, false
	}
	d := now.Sub(time.Unix(bindTime, 0)).Seconds()
	if d < 0 {
		return 0, false
	}
	return d, true
}

// waitingForAllocate reports whether the pod is bound to a node and still
// waits for the device plugin.
func waitingForAllocate(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodPending &&
		pod.Spec.NodeName != "" &&
		pod.Status.StartTime == nil &&
		pod.Annotations[util.DeviceBindPhase] == util.DeviceBindAllocating
}

// markAllocateTimeout records the pod's current bind as timed out. It reports
// false when this bind was already counted or no longer waits for the device plugin.
func (s *Scheduler) markAllocateTimeout(pod *corev1.Pod) bool {
	bindTime := pod.Annotations[util.BindTimeAnnotations]
	s.timeoutLock.Lock()
	defer s.timeoutLock.Unlock()
	if s.timedOutPods[pod.UID] == bindTime {
		return false
	}
	cur, err := s.podLister.Pods(pod.Namespace).Get(pod.Name)
	if err != nil || cur.UID != pod.UID || !waitingForAllocate(cur) ||
		cur.Annotations[util.BindTimeAnnotations] != bindTime {
		return false
	}
	if s.timedOutPods == nil {
		s.timedOutPods = make(map[k8stypes.UID]string)
	}
	s.timedOutPods[pod.UID] = bindTime
	return true
}

// clearAllocateTimeout forgets the pod's timed-out bind. It reports true when
// the pod's current bind was already counted as a timeout.
func (s *Scheduler) clearAllocateTimeout(pod *corev1.Pod) bool {
	s.timeoutLock.Lock()
	defer s.timeoutLock.Unlock()
	bindTime, ok := s.timedOutPods[pod.UID]
	if !ok {
		return false
	}
	delete(s.timedOutPods, pod.UID)
	return bindTime == pod.Annotations[util.BindTimeAnnotations]
}

// observeAllocateTimeouts counts pods that wait for the device plugin longer
// than the node lock timeout. Each bind is counted once.
func (s *Scheduler) observeAllocateTimeouts(now time.Time) {
	if !s.leaderManager.IsLeader() {
		return
	}
	pods, err := s.podLister.List(labels.NewSelector())
	if err != nil {
		klog.ErrorS(err, "Failed to list pods for allocate timeouts")
		return
	}
	for _, pod := range pods {
		if !waitingForAllocate(pod) {
			continue
		}
		d, ok := allocationDuration(pod, now)
		if !ok || d <= nodelockutil.NodeLockTimeout.Seconds() {
			continue
		}
		if s.markAllocateTimeout(pod) {
			s.GetAllocationMetrics().ObserveAllocationFailure("allocate", s.podAllocationType(pod), metrics.FailureReasonTimeout)
		}
	}
}

func (s *Scheduler) onDelPod(obj any) {
	var pod *corev1.Pod
	var ok bool

	switch t := obj.(type) {
	case *corev1.Pod:
		pod = t
		klog.V(4).InfoS("Pod deleted, cleaning up cache", "pod", pod.Namespace+"/"+pod.Name)
	case cache.DeletedFinalStateUnknown:
		if pod, ok = t.Obj.(*corev1.Pod); ok {
			klog.V(4).InfoS("Pod tombstone deleted, cleaning up cache", "pod", t.Key)
		} else {
			klog.V(4).InfoS("Received tombstone for non-pod object on pod delete", "type", fmt.Sprintf("%T", t.Obj))
			return
		}
	default:
		klog.Errorf("Received unknown object type on pod delete")
		return
	}

	// Delete notifications can contain incomplete Pod objects. The cached
	// allocation, keyed by the immutable UID, is the cleanup source of truth.
	s.clearAllocateTimeout(pod)
	s.clearFilterFailure(pod)
	// The flag, not the lister: pod events start before the reservation
	// informer, and a deletion in between must not be lost.
	if config.GPUReservations {
		s.deletedOwners.add(pod.UID, time.Now())
	}
	// A pending gang sibling may never have entered podManager. Reconcile
	// that case before taking allocLock, and skip the lock entirely when the
	// deleted Pod is not a hard gang. Still drop the reservation-release
	// marker: removePodAllocation is the usual place, but that path is
	// skipped for untracked pods.
	if _, tracked := s.podManager.GetPod(pod); !tracked {
		s.forgetReleasedReservation(pod.UID)
		if _, _, hard := topologyHardGangLease(pod); hard {
			s.allocLock.Lock()
			s.reconcileTopologyGangLease(pod)
			s.allocLock.Unlock()
		}
		return
	}
	s.removePodAllocation(pod)
}

// removePodAllocation drops a pod's cached allocation and its quota usage.
// It takes allocLock because a NUMA refit releases the pod's quota usage and
// adds it back under that lock; a removal in between would subtract the usage
// twice and eat into other pods' usage in the namespace (#3027). Pods the
// scheduler does not track return without waiting for the lock.
func (s *Scheduler) removePodAllocation(pod *corev1.Pod) {
	s.forgetReleasedReservation(pod.UID)
	if _, tracked := s.podManager.GetPod(pod); !tracked {
		return
	}
	s.allocLock.Lock()
	defer s.allocLock.Unlock()
	s.reconcileTopologyGangLease(s.removePodAllocationLocked(pod))
}

// removePodAllocationLocked returns the pod to use for gang reconciliation
// once all changes to the allocation snapshot are complete.
func (s *Scheduler) removePodAllocationLocked(pod *corev1.Pod) *corev1.Pod {
	if pi, ok := s.podManager.TakeAndDeletePod(pod); ok {
		s.quotaManager.RmUsage(pod, pi.Devices)
		delete(s.refitWrites, pod.UID)
		delete(s.filterWrites, pod.UID)
		delete(s.topologyGangBound, pod.UID)
		delete(s.topologyGangLeaseAdmitted, pod.UID)
		// Removal watch objects can omit annotations; use the cached admission
		// Pod so hard-gang lease cleanup still sees the group metadata.
		if pi.Pod != nil {
			return pi.Pod
		}
	}
	return pod
}

// rollbackTopologyGangAdmission drops the Domain Lease admission recorded for
// pod when Filter fails after claiming, for example when the annotation patch
// fails. The podManager reservation is removed by the caller first. A shared
// unconfirmed claim stays while another admitted sibling still has to bind,
// and a sticky claim from an earlier bind is left in place.
// Caller must hold allocLock.
func (s *Scheduler) rollbackTopologyGangAdmission(pod *corev1.Pod) {
	if s == nil || pod == nil || s.topologyDomainLease == nil {
		return
	}
	group, _, hard := topologyHardGangLease(pod)
	if !hard || s.topologyGangLeaseAdmitted[pod.UID] != group {
		return
	}
	delete(s.topologyGangLeaseAdmitted, pod.UID)
	if s.topologyGangHasOutstandingAdmission(pod, group) {
		return
	}
	bound, reserved, _ := s.topologyGangMemberCounts(pod, group)
	if bound > 0 || reserved > 0 {
		return
	}
	s.topologyDomainLease.ReleaseUnconfirmed(group)
}

// reconcileTopologyGangLease drops Domain Lease claims when a gang can no
// longer complete. Filter reservations are not treated as successful binds:
// while any admitted sibling can still Bind, the claim is retained.
func (s *Scheduler) reconcileTopologyGangLease(pod *corev1.Pod) {
	if s == nil || s.topologyDomainLease == nil || pod == nil {
		return
	}
	group, size, hard := topologyHardGangLease(pod)
	if !hard {
		return
	}
	bound, reserved, pending := s.topologyGangMemberCounts(pod, group)
	if reserved > 0 {
		return
	}
	finished := s.topologyGangFinishedCount(pod, group, size, bound, pending)
	if bound == 0 {
		s.topologyDomainLease.Release(group)
		s.clearTopologyGangBound(group)
		s.clearTopologyGangLeaseAdmitted(group)
		return
	}
	if bound+finished < size {
		// A deleted waiter or a dead member of a complete gang still leaves
		// bound siblings. Keep the domain for the replacement instead of
		// treating the gang as abandoned. A succeeded member already filled
		// its slot, so it does not keep a replacement claim.
		s.holdTopologyGangClaim(pod, group, size-bound-finished)
		return
	}
	s.topologyDomainLease.Release(group)
	s.clearTopologyGangBound(group)
	s.clearTopologyGangLeaseAdmitted(group)
}

// holdTopologyGangClaim refreshes or recreates the Domain Lease of a half
// placed gang so a replacement member can still land in the same domain.
// Caller must hold allocLock.
func (s *Scheduler) holdTopologyGangClaim(pod *corev1.Pod, group string, remaining int) {
	if s == nil || s.topologyDomainLease == nil || pod == nil || group == "" || remaining <= 0 {
		return
	}
	view := s.topologySnapshot()
	if view == nil || view.tree == nil {
		return
	}
	index := topologyGangDomainNodeIndex(view.tree)
	if owned := s.topologyDomainLease.OwnedDomains(group); len(owned) > 0 {
		domain := owned[0]
		s.topologyDomainLease.TryClaim(domain, group, remaining, topologyGangRelatedDomainsIndexed(index, domain), index[domain])
		s.topologyDomainLease.Confirm(group)
		return
	}
	placed, _, _, _ := s.topologyGroupPlacement(pod, group)
	if pod.Spec.NodeName != "" && !slices.Contains(placed, pod.Spec.NodeName) {
		placed = append(placed, pod.Spec.NodeName)
	}
	if len(placed) == 0 {
		return
	}
	highest, _, ok := topologyRequirement(pod)
	if !ok {
		return
	}
	if highest == unlimitedTier {
		highest = view.tree.MaxTier()
	}
	chain := view.tree.Chain(placed[0])
	if highest >= len(chain) {
		highest = len(chain) - 1
	}
	if highest < 0 || chain[highest] == nil {
		return
	}
	domain := chain[highest].String()
	if s.topologyDomainLease.TryClaim(domain, group, remaining, topologyGangRelatedDomainsIndexed(index, domain), index[domain]) {
		s.topologyDomainLease.Confirm(group)
	}
}

// restoreTopologyGangClaims claims a domain for every half placed gang before
// this replica answers its first Filter. Claims live in memory, so after a
// restart or a leader change another gang could take the missing places first.
// Caller must hold allocLock.
func (s *Scheduler) restoreTopologyGangClaims() {
	if s.topologySnapshot() == nil || s.podLister == nil || !s.topologyClaimsRestored.CompareAndSwap(false, true) {
		return
	}
	// Claims of an earlier leadership may belong to gangs finished elsewhere.
	s.topologyDomainLease.Clear()
	clear(s.topologyGangLeaseAdmitted)
	pods, err := s.podLister.List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Failed to list pods to restore topology gang claims")
		return
	}
	placed := make(map[string]bool)
	bound := make(map[string]bool)
	pending := make(map[string]*corev1.Pod)
	placedPods := make(map[string]*corev1.Pod)
	readable := make(map[string]*corev1.Pod)
	readablePlaced := make(map[string]*corev1.Pod)
	for _, pod := range pods {
		group, _, hard := topologyHardGangLease(pod)
		if !hard || pod.DeletionTimestamp != nil || util.IsPodInTerminatedState(pod) {
			continue
		}
		_, reserved := s.podManager.GetPod(pod)
		reserved = reserved || pod.Spec.NodeName != ""
		// A placed leader may ask for more than the pending workers do.
		stand := readable
		if reserved {
			stand = readablePlaced
		}
		if other := stand[group]; (other == nil || pod.Name < other.Name) && topologyGangRequestReadable(pod) {
			stand[group] = pod
		}
		if reserved {
			placed[group] = true
			bound[group] = bound[group] || pod.Spec.NodeName != ""
			if other := placedPods[group]; other == nil || pod.Name < other.Name {
				placedPods[group] = pod
			}
		} else if other := pending[group]; len(pod.Spec.SchedulingGates) == 0 && (other == nil || pod.Name < other.Name) {
			pending[group] = pod
		}
	}
	nodes, err := s.ListNodes()
	if err != nil {
		klog.ErrorS(err, "Failed to list nodes to restore topology gang claims")
		return
	}
	names := slices.Sorted(maps.Keys(nodes))
	restoreGroups := slices.Sorted(maps.Keys(pending))
	for _, group := range slices.Sorted(maps.Keys(placedPods)) {
		if _, ok := pending[group]; !ok {
			restoreGroups = append(restoreGroups, group)
		}
	}
	slices.Sort(restoreGroups)
	restoreGroups = slices.Compact(restoreGroups)
	for _, group := range restoreGroups {
		if !placed[group] {
			continue
		}
		member := cmp.Or(readable[group], readablePlaced[group], placedPods[group])
		if pending[group] == nil {
			pod := member
			if pod == nil {
				continue
			}
			_, size, _ := topologyHardGangLease(pod)
			boundCount, _, _ := s.topologyGangMemberCounts(pod, group)
			finished := s.topologyGangFinishedCount(pod, group, size, boundCount, 0)
			if pod.Spec.NodeName != "" {
				boundCount++
			}
			if boundCount > 0 && boundCount+finished < size {
				s.holdTopologyGangClaim(pod, group, size-boundCount-finished)
			}
			continue
		}
		if member == nil {
			continue
		}
		pod := topologyGangStandIn(pending[group], member)
		requests, err := device.Resourcereqs(pod)
		if err != nil {
			continue
		}
		held := append(s.nominatedReservations(pod), s.reservedFrom(pod, nil)...)
		usage, _, failed, err := s.nodesUsageFrom(&names, pod, append(s.podManager.ListPodsInfo(), held...), nil)
		if err != nil {
			continue
		}
		plan := s.topologyPlanFor(pod)
		if plan == nil {
			continue
		}
		for i, sibling := range plan.pending {
			plan.pending[i] = topologyGangStandIn(sibling, member)
		}
		s.applyTopologyFilter(plan, pod, usage, failed, false)
		if err := s.applyTopologyGangFilter(plan, pod, requests, usage, failed, false, true); err != nil {
			continue
		}
		// The Pod itself still has to pass Filter before it may bind.
		delete(s.topologyGangLeaseAdmitted, pod.UID)
		// The Bind of a member that only holds a reservation can still fail.
		if bound[group] {
			s.topologyDomainLease.Confirm(group)
		}
	}
}

// recordTopologyGangBound remembers a successful Bind before the informer
// shows Spec.NodeName. Caller must hold allocLock.
func (s *Scheduler) recordTopologyGangBound(uid k8stypes.UID, group string) {
	if s == nil || uid == "" || group == "" {
		return
	}
	if s.topologyGangBound == nil {
		s.topologyGangBound = make(map[k8stypes.UID]string)
	}
	s.topologyGangBound[uid] = group
}

// markTopologyGangLeaseAdmitted records that Filter claimed a Domain Lease for
// this Pod. Caller must hold allocLock.
func (s *Scheduler) markTopologyGangLeaseAdmitted(uid k8stypes.UID, group string) {
	if s == nil || uid == "" || group == "" {
		return
	}
	if s.topologyGangLeaseAdmitted == nil {
		s.topologyGangLeaseAdmitted = make(map[k8stypes.UID]string)
	}
	s.topologyGangLeaseAdmitted[uid] = group
}

// clearTopologyGangBound drops every recorded Bind for group. Caller must hold
// allocLock.
func (s *Scheduler) clearTopologyGangBound(group string) {
	if s == nil || group == "" || len(s.topologyGangBound) == 0 {
		return
	}
	for uid, g := range s.topologyGangBound {
		if g == group {
			delete(s.topologyGangBound, uid)
		}
	}
}

// clearTopologyGangLeaseAdmitted drops Filter admission markers for group.
// Caller must hold allocLock.
func (s *Scheduler) clearTopologyGangLeaseAdmitted(group string) {
	if s == nil || group == "" || len(s.topologyGangLeaseAdmitted) == 0 {
		return
	}
	for uid, g := range s.topologyGangLeaseAdmitted {
		if g == group {
			delete(s.topologyGangLeaseAdmitted, uid)
		}
	}
}

// completeTopologyGangBind records a successful Bind toward Domain Lease
// completion. Caller must hold allocLock. Returns false when the admission is
// no longer tracked, so a Bind/delete race cannot inflate gang completion.
func (s *Scheduler) completeTopologyGangBind(pod *corev1.Pod, group string, gangSize int) bool {
	if s == nil || pod == nil || group == "" || gangSize <= 1 {
		return false
	}
	if _, tracked := s.podManager.GetPod(pod); !tracked {
		return false
	}
	s.recordTopologyGangBound(pod.UID, group)
	bound, reserved, pending := s.topologyGangMemberCounts(pod, group)
	if bound+1+s.topologyFinishedMembers(pod, group, gangSize, bound, reserved+pending) >= gangSize {
		s.topologyDomainLease.Release(group)
		s.clearTopologyGangBound(group)
		s.clearTopologyGangLeaseAdmitted(group)
	} else {
		s.topologyDomainLease.Confirm(group)
	}
	return true
}

// topologyGangHasOutstandingAdmission reports whether another gang member
// still holds a Filter reservation or an in-flight Bind that has not yet made
// the claim sticky. Shared unconfirmed claims must stay until every such
// admission binds (Confirm) or fails.
func (s *Scheduler) topologyGangHasOutstandingAdmission(task *corev1.Pod, group string) bool {
	if s == nil || s.podManager == nil || task == nil || group == "" {
		return false
	}
	for _, info := range s.podManager.ListPodsInfo() {
		if info == nil || info.Pod == nil || info.UID == task.UID {
			continue
		}
		if info.Namespace != task.Namespace || info.DeletionTimestamp != nil {
			continue
		}
		if info.Status.Phase == corev1.PodSucceeded || info.Status.Phase == corev1.PodFailed {
			continue
		}
		if !topologyGroupMember(task, info.Pod, group) {
			continue
		}
		// Any podManager reservation (NodeID set) means this sibling still
		// depends on the shared claim: either Filter-admitted and unbound, or
		// Bind succeeded and Confirm has not yet run under allocLock.
		if info.NodeID != "" {
			return true
		}
	}
	return false
}

// topologyGangMemberCounts separates successful binds from Filter reservations
// and still-pending siblings for lease completion and abandon cleanup.
// Caller must hold allocLock when mutating topologyGangBound via this path.
func (s *Scheduler) topologyGangMemberCounts(task *corev1.Pod, group string) (bound, reserved, pending int) {
	if s == nil || task == nil || group == "" {
		return 0, 0, 0
	}
	boundUIDs := make(map[k8stypes.UID]struct{})
	reservedUIDs := make(map[k8stypes.UID]struct{})
	pendingUIDs := make(map[k8stypes.UID]struct{})
	if s.podLister != nil {
		pods, err := s.podLister.Pods(task.Namespace).List(labels.Everything())
		if err != nil {
			klog.ErrorS(err, "Failed to list pods for topology gang counts", "namespace", task.Namespace)
		}
		for _, pod := range pods {
			if pod == nil || pod.UID == task.UID || pod.DeletionTimestamp != nil {
				continue
			}
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
				continue
			}
			if !topologyGroupMember(task, pod, group) {
				continue
			}
			if pod.Spec.NodeName != "" {
				boundUIDs[pod.UID] = struct{}{}
				delete(s.topologyGangBound, pod.UID)
				continue
			}
			pendingUIDs[pod.UID] = struct{}{}
		}
	}
	for uid, g := range s.topologyGangBound {
		if g != group || uid == task.UID {
			continue
		}
		boundUIDs[uid] = struct{}{}
		delete(pendingUIDs, uid)
		delete(reservedUIDs, uid)
	}
	if s.podManager != nil {
		for _, info := range s.podManager.ListPodsInfo() {
			if info == nil || info.Pod == nil || info.UID == task.UID || info.Namespace != task.Namespace {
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
			if info.Spec.NodeName != "" {
				boundUIDs[info.UID] = struct{}{}
				delete(pendingUIDs, info.UID)
				delete(reservedUIDs, info.UID)
				delete(s.topologyGangBound, info.UID)
				continue
			}
			if _, alreadyBound := boundUIDs[info.UID]; alreadyBound {
				// Lister (or a recorded Bind) already counted this sibling as
				// bound; do not also treat a lagging PodManager NodeID as a
				// live Filter reservation.
				delete(pendingUIDs, info.UID)
				continue
			}
			if info.NodeID != "" {
				reservedUIDs[info.UID] = struct{}{}
				delete(pendingUIDs, info.UID)
				continue
			}
			if _, ok := boundUIDs[info.UID]; !ok {
				pendingUIDs[info.UID] = struct{}{}
			}
		}
	}
	return len(boundUIDs), len(reservedUIDs), len(pendingUIDs)
}

// topologyGangFinishedCount is how many gang slots are already filled by
// succeeded members. topologyFinishedMembers skips the task itself, so a
// succeeded task still has to be counted when its allocation is removed.
// The cached Pod passed from removePodAllocation can still show the phase
// from before the success update, so the current lister object is checked
// as well. A live sample with no other bound sibling also misses succeeded
// members unless they share a controller or a StartTime, which lease cleanup
// cannot require.
func (s *Scheduler) topologyGangFinishedCount(pod *corev1.Pod, group string, size, bound, pending int) int {
	if s == nil || pod == nil {
		return 0
	}
	finished := s.topologyFinishedMembers(pod, group, size, bound, pending)
	if s.topologyGangPodSucceeded(pod) {
		finished++
	} else if finished == 0 {
		missing := size - 1 - bound - pending
		if missing > 0 {
			finished = s.topologyGangSucceededSiblings(pod, group)
			if finished > missing {
				finished = 0
			}
		}
	}
	if finished > size-bound {
		return size - bound
	}
	if finished < 0 {
		return 0
	}
	return finished
}

func (s *Scheduler) topologyGangPodSucceeded(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.Status.Phase == corev1.PodSucceeded {
		return true
	}
	if s == nil || s.podLister == nil || pod.Namespace == "" || pod.Name == "" {
		return false
	}
	live, err := s.podLister.Pods(pod.Namespace).Get(pod.Name)
	return err == nil && live != nil && live.UID == pod.UID && live.Status.Phase == corev1.PodSucceeded
}

func (s *Scheduler) topologyGangSucceededSiblings(task *corev1.Pod, group string) int {
	if s == nil || s.podLister == nil || task == nil || group == "" {
		return 0
	}
	pods, err := s.podLister.Pods(task.Namespace).List(labels.Everything())
	if err != nil {
		return 0
	}
	finished := 0
	for _, pod := range pods {
		if pod == nil || pod.UID == task.UID || pod.Status.Phase != corev1.PodSucceeded {
			continue
		}
		if topologyGroupMember(task, pod, group) {
			finished++
		}
	}
	return finished
}

// onDelNode handles node delete events. It removes any in-memory per-node
// lock bookkeeping and per-device health bookkeeping to avoid unbounded growth
// when nodes are removed by autoscalers or administratively.
func (s *Scheduler) onDelNode(obj any) {
	// Ensure downstream consumers are notified regardless of decoding success
	defer s.doNodeNotify()

	var nodeName string
	switch t := obj.(type) {
	case *corev1.Node:
		nodeName = t.Name
		klog.V(4).InfoS("Node deleted, cleaning up nodelock", "node", nodeName)
	case cache.DeletedFinalStateUnknown:
		if n, ok := t.Obj.(*corev1.Node); ok {
			nodeName = n.Name
			klog.V(4).InfoS("Node tombstone deleted, cleaning up nodelock", "node", nodeName)
		} else {
			klog.V(5).InfoS("Received tombstone for non-node object on delete")
			return
		}
	default:
		klog.V(5).InfoS("Received unknown object type on node delete")
		return
	}

	nodelockutil.CleanupNodeLock(nodeName)
	s.rmNode(nodeName)
	s.cleanupNodeUsage(nodeName)
	forgetNodeDevices(nodeName)
}

// forgetNodeDevices makes the backends read the node's devices again if it comes back.
func forgetNodeDevices(nodeName string) {
	for devType, devInstance := range device.GetDevices() {
		device.ForgetRegisteredDevices(devType, nodeName)
		if nd, ok := devInstance.(*nvidia.NvidiaGPUDevices); ok {
			nd.NodeDeleted(nodeName)
		}
		if rd, ok := devInstance.(*remotegpu.RemoteGPUDevices); ok {
			_ = rd.NodeCleanUp(nodeName)
		}
	}
}

// onUpdateNode notifies register promptly when the hami.io/device-cordon
// annotation or a configured topology tier label changes, instead of waiting
// up to 15s for RegisterFromNodeAnnotations' ticker. It ignores every other
// node change; those still reach register on the ticker, same as before.
func (s *Scheduler) onUpdateNode(oldObj, newObj any) {
	oldNode, ok := oldObj.(*corev1.Node)
	if !ok {
		return
	}
	newNode, ok := newObj.(*corev1.Node)
	if !ok {
		return
	}
	if oldNode.Annotations[common.DeviceCordonAnnotation] != newNode.Annotations[common.DeviceCordonAnnotation] {
		s.doNodeNotify()
		return
	}
	s.notifyIfTopologyChanged(oldNode, newNode)
}

// cleanupNodeUsage removes the node from the overviewstatus and printedLog maps
// to ensure metrics no longer report data for deleted nodes, and that a node
// recreated under the same name is logged as newly added rather than updated.
func (s *Scheduler) cleanupNodeUsage(nodeID string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if _, ok := s.overviewstatus[nodeID]; ok {
		delete(s.overviewstatus, nodeID)
		klog.V(4).InfoS("Removed node from overviewstatus", "node", nodeID)
	}
	delete(s.printedLog, nodeID)
}

func (s *Scheduler) onAddQuota(obj any) {
	quota, ok := obj.(*corev1.ResourceQuota)
	if !ok {
		klog.Errorf("unknown add object type")
		return
	}
	s.quotaManager.AddQuota(quota)
	s.recordUnenforcedQuotaEvents(quota)
}

// onUpdateQuota applies both halves of the change under a single lock. Doing
// this as a delete followed by an add leaves the limits zeroed in between, and
// FitQuotaForPod reads a zero limit as no limit, so quota goes unenforced for the gap.
func (s *Scheduler) onUpdateQuota(oldObj, newObj any) {
	oldQuota, ok := asResourceQuota(oldObj)
	if !ok {
		return
	}
	newQuota, ok := asResourceQuota(newObj)
	if !ok {
		return
	}
	s.quotaManager.UpdateQuota(oldQuota, newQuota)
	// Status updates and resyncs leave spec.hard as it is, do not warn again.
	// A relist can deliver a recreated quota as an update with a new UID.
	if oldQuota.UID != newQuota.UID || !equality.Semantic.DeepEqual(oldQuota.Spec.Hard, newQuota.Spec.Hard) {
		s.recordUnenforcedQuotaEvents(newQuota)
	}
}

func (s *Scheduler) onDelQuota(obj any) {
	quota, ok := asResourceQuota(obj)
	if !ok {
		return
	}
	s.quotaManager.DelQuota(quota)
}

// asResourceQuota unwraps an informer object, including the tombstone a delete
// carries when the watch missed the event.
func asResourceQuota(obj any) (*corev1.ResourceQuota, bool) {
	switch t := obj.(type) {
	case *corev1.ResourceQuota:
		return t, true
	case cache.DeletedFinalStateUnknown:
		quota, ok := t.Obj.(*corev1.ResourceQuota)
		if !ok {
			klog.Errorf("resource quota tombstone contained object of type %T", t.Obj)
			return nil, false
		}
		return quota, true
	default:
		klog.Errorf("unknown resource quota object type %T", obj)
		return nil, false
	}
}

func (s *Scheduler) Start() error {
	klog.InfoS("Starting HAMi scheduler components")
	s.kubeClient = client.GetClient()
	informerFactory := informers.NewSharedInformerFactoryWithOptions(s.kubeClient, defaultResync)
	s.informerFactory = informerFactory
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	s.quotaLister = informerFactory.Core().V1().ResourceQuotas().Lister()

	// Preempt looks up the victims of a request by UID.
	podInformer := informerFactory.Core().V1().Pods().Informer()
	if remote, ok := device.GetDevices()[remotegpu.RemoteGPUCommonWord].(*remotegpu.RemoteGPUDevices); ok {
		remote.SetPodLister(s.podLister, podInformer.HasSynced)
	}
	if err := podInformer.AddIndexers(cache.Indexers{podUIDIndex: indexPodByUID}); err != nil {
		return fmt.Errorf("failed to index pods by UID: %w", err)
	}
	s.podIndexer = podInformer.GetIndexer()

	podEventHandlerRegistration, err := informerFactory.Core().V1().Pods().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    s.onAddPod,
		UpdateFunc: s.onUpdatePod,
		DeleteFunc: s.onDelPod,
	})
	if err != nil {
		return fmt.Errorf("failed to register pod event handler: %w", err)
	}
	nodeEventHandlerRegistration, err := informerFactory.Core().V1().Nodes().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(_ any) { s.doNodeNotify() },
		UpdateFunc: s.onUpdateNode,
		DeleteFunc: s.onDelNode,
	})
	if err != nil {
		return fmt.Errorf("failed to register node event handler: %w", err)
	}
	resourceQuotaEventHandlerRegistration, err := informerFactory.Core().V1().ResourceQuotas().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    s.onAddQuota,
		UpdateFunc: s.onUpdateQuota,
		DeleteFunc: s.onDelQuota,
	})
	if err != nil {
		return fmt.Errorf("failed to register resource quota event handler: %w", err)
	}

	s.addAllEventHandlers()
	informerFactory.Start(s.stopCh)
	informerFactory.WaitForCacheSync(s.stopCh)
	cache.WaitForCacheSync(s.stopCh, podEventHandlerRegistration.HasSynced, nodeEventHandlerRegistration.HasSynced, resourceQuotaEventHandlerRegistration.HasSynced)

	// Namespace labels are needed only for gang anti-affinity selectors. Do not
	// delay scheduler startup if an older installation lacks namespace RBAC.
	if config.TopologyTierLabels != "" {
		namespaces := informerFactory.Core().V1().Namespaces()
		s.namespaceLister = namespaces.Lister()
		s.namespaceSynced = namespaces.Informer().HasSynced
		informerFactory.Start(s.stopCh)
	}

	// Only Preempt reads PodDisruptionBudgets. Their informer starts here and
	// is not waited for: without the RBAC rule it never syncs, and then only
	// preemption fails, not the start of the scheduler.
	pdbInformer := informerFactory.Policy().V1().PodDisruptionBudgets()
	s.pdbLister = pdbInformer.Lister()
	s.pdbSynced = pdbInformer.Informer().HasSynced
	informerFactory.Start(s.stopCh)

	if config.GPUReservations {
		restConfig, err := client.LoadKubeConfig()
		if err != nil {
			return fmt.Errorf("failed to start GPU reservations: %w", err)
		}
		dynamicClient, err := dynamic.NewForConfig(restConfig)
		if err != nil {
			return fmt.Errorf("failed to start GPU reservations: %w", err)
		}
		if err := s.startReservations(dynamicClient); err != nil {
			return fmt.Errorf("failed to start GPU reservations: %w", err)
		}
	}

	if config.LeaderElect {
		leaseInformerFactory := informers.NewSharedInformerFactoryWithOptions(s.kubeClient, defaultResync, informers.WithNamespace(config.LeaderElectResourceNamespace))
		s.leaseLister = leaseInformerFactory.Coordination().V1().Leases().Lister()

		leaseEventHandlerRegistration, err := leaseInformerFactory.Coordination().V1().Leases().Informer().AddEventHandler(s.leaderManager)
		if err != nil {
			return fmt.Errorf("failed to register lease event handler: %w", err)
		}
		leaseInformerFactory.Start(s.stopCh)
		leaseInformerFactory.WaitForCacheSync(s.stopCh)
		cache.WaitForCacheSync(s.stopCh, leaseEventHandlerRegistration.HasSynced)
	}

	atomic.StoreUint32(&s.started, 1)
	return nil
}

func (s *Scheduler) ensureSuperpodInformers() error {
	s.superpodInformerMu.Lock()
	defer s.superpodInformerMu.Unlock()

	if s.superpodInformersSynced {
		return nil
	}
	if s.informerFactory == nil {
		return fmt.Errorf("shared informer factory is unavailable")
	}

	replicaSetInformer := s.informerFactory.Apps().V1().ReplicaSets().Informer()
	statefulSetInformer := s.informerFactory.Apps().V1().StatefulSets().Informer()
	jobInformer := s.informerFactory.Batch().V1().Jobs().Informer()
	s.replicaSetLister = s.informerFactory.Apps().V1().ReplicaSets().Lister()
	s.statefulSetLister = s.informerFactory.Apps().V1().StatefulSets().Lister()
	s.jobLister = s.informerFactory.Batch().V1().Jobs().Lister()

	s.informerFactory.Start(s.stopCh)
	timeout := s.superpodInformerTimeout
	if timeout <= 0 {
		timeout = superpodInformerSyncTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := wait.PollUntilContextTimeout(ctx, superpodInformerSyncPollPeriod, timeout, true,
		func(context.Context) (bool, error) {
			if s.stopCh != nil {
				select {
				case <-s.stopCh:
					return false, context.Canceled
				default:
				}
			}
			return replicaSetInformer.HasSynced() &&
				statefulSetInformer.HasSynced() &&
				jobInformer.HasSynced(), nil
		})
	if err != nil {
		return fmt.Errorf("failed to sync SuperPod controller informer caches within %s: %w", timeout, err)
	}
	s.superpodInformersSynced = true
	return nil
}

// Stop stops the scheduler's informers and background loops. It is safe to
// call more than once.
func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
}

func (s *Scheduler) RegisterFromNodeAnnotations() {
	klog.InfoS("Entering RegisterFromNodeAnnotations")
	defer klog.InfoS("Exiting RegisterFromNodeAnnotations")

	labelSelector := labels.Set(config.NodeLabelSelector).AsSelector()
	klog.InfoS("Using label selector for list nodes", "selector", labelSelector.String())

	ticker := time.NewTicker(time.Second * 15)
	defer ticker.Stop()
	for {
		select {
		case <-s.nodeNotify:
			klog.V(5).InfoS("Received node notification")
		case <-s.leaderNotify:
			klog.V(5).InfoS("Received leaderElection notification. We are just elected to leader")
		case <-ticker.C:
			klog.V(5).InfoS("Ticker triggered")
		case <-s.stopCh:
			klog.InfoS("Received stop signal, exiting RegisterFromNodeAnnotations")
			return
		}
		if atomic.LoadUint32(&s.started) == 0 {
			klog.V(5).InfoS("Scheduler not started yet, skipping ...")
			continue
		}
		s.register(labelSelector)
	}
}

// allocateTimeoutInterval is how often the leader checks for allocate timeouts.
var allocateTimeoutInterval = 15 * time.Second

// WatchAllocateTimeouts checks for allocate timeouts every allocateTimeoutInterval until Stop.
func (s *Scheduler) WatchAllocateTimeouts() {
	ticker := time.NewTicker(allocateTimeoutInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-s.stopCh:
			return
		}
		if atomic.LoadUint32(&s.started) == 0 {
			continue
		}
		s.observeAllocateTimeouts(time.Now())
	}
}

func (s *Scheduler) register(labelSelector labels.Selector) {
	// Lock here to avoid setting s.synced to false, when we lost leadership, while doing register.
	// 1. lost leadership before register: synced will set to false in callbacks, and register will be skipped because IsLeader() returns false
	// 2. lost leadership during or after register: synced will set to true after finishing register, and callback will set it to false again after lock is acquired by callback
	s.lock.Lock()
	defer s.lock.Unlock()

	// Only do registration when we are leader.
	isLeader := s.leaderManager.IsLeader()
	if isLeader {
		s.updateSchedulerLabel()
	} else {
		klog.V(5).InfoS("Scheduler is not leader yet, skipping ...")
		return
	}

	rawNodes, err := s.nodeLister.List(labelSelector)
	if err != nil {
		klog.ErrorS(err, "Failed to list nodes with selector", "selector", labelSelector.String())
		return
	}
	klog.V(5).InfoS("Listed nodes", "nodeCount", len(rawNodes))
	for _, val := range rawNodes {
		klog.V(5).InfoS("Processing node", "nodeName", val.Name)
		s.refreshCordonAnnotation(val)

		for devhandsk, devInstance := range device.GetDevices() {
			klog.V(5).InfoS("Checking device health", "nodeName", val.Name, "deviceVendor", devhandsk)

			nodedevices, err := devInstance.GetNodeDevices(*val)
			if err != nil {
				klog.V(5).InfoS("Failed to get node devices", "nodeName", val.Name, "deviceVendor", devhandsk, "error", err)
			}

			health, needUpdate := devInstance.CheckHealth(devhandsk, val)
			klog.V(5).InfoS("Device health check result", "nodeName", val.Name, "deviceVendor", devhandsk, "health", health, "needUpdate", needUpdate)

			if !health {
				existingNode, getNodeErr := s.GetNode(val.Name)
				if getNodeErr != nil {
					klog.V(5).InfoS("Skipping device cleanup for node not present in scheduler cache", "nodeName", val.Name, "deviceVendor", devhandsk)
					continue
				}
				if _, ok := existingNode.Devices[devhandsk]; !ok {
					klog.V(5).InfoS("Skipping device cleanup for vendor not present in scheduler cache", "nodeName", val.Name, "deviceVendor", devhandsk)
					continue
				}

				klog.ErrorS(nil, "Device is unhealthy, cleaning up node", "nodeName", val.Name, "deviceVendor", devhandsk)
				err := devInstance.NodeCleanUp(val.Name)
				if err != nil {
					klog.ErrorS(err, "Node cleanup failed", "nodeName", val.Name, "deviceVendor", devhandsk)
				}

				s.rmNodeDevices(val.Name, devhandsk)
				continue
			}
			if err != nil {
				device.ForgetRegisteredDevices(devhandsk, val.Name)
				continue
			}

			if len(nodedevices) == 0 {
				if existingNode, getNodeErr := s.GetNode(val.Name); getNodeErr == nil {
					if _, ok := existingNode.Devices[devhandsk]; ok {
						klog.InfoS("Vendor reports zero devices, removing stale cache entry", "nodeName", val.Name, "deviceVendor", devhandsk)
						s.rmNodeDevices(val.Name, devhandsk)
					}
				}
				continue
			}
			s.GetAllocationMetrics().InitDeviceType(devhandsk)
			if !needUpdate {
				klog.V(5).InfoS("No update needed for device", "nodeName", val.Name, "deviceVendor", devhandsk)
				continue
			}
			nodeInfo := &device.NodeInfo{}
			nodeInfo.ID = val.Name
			nodeInfo.Node = val
			klog.V(5).InfoS("Fetching node devices", "nodeName", val.Name, "deviceVendor", devhandsk)
			nodeInfo.Devices = make(map[string][]device.DeviceInfo, 0)
			for _, deviceinfo := range nodedevices {
				nodeInfo.Devices[deviceinfo.DeviceVendor] = append(nodeInfo.Devices[deviceinfo.DeviceVendor], *deviceinfo)
			}
			s.addNode(val.Name, nodeInfo)
			// Log the locally built nodeInfo; reading it back from s.nodes raced with onDelNode->rmNode.
			if len(nodeInfo.Devices) > 0 {
				if s.printedLog[val.Name] {
					klog.V(5).InfoS("Node device updated", "nodeName", val.Name, "deviceVendor", devhandsk, "nodeInfo", nodeInfo)
				} else {
					klog.InfoS("Node device added", "nodeName", val.Name, "deviceVendor", devhandsk, "nodeInfo", nodeInfo)
					s.printedLog[val.Name] = true
				}
			}
		}
	}
	// A node that stops matching the selector would keep taking pods from the cache.
	cached, err := s.ListNodes()
	if err != nil {
		klog.ErrorS(err, "Failed to list cached nodes")
		return
	}
	for _, n := range rawNodes {
		delete(cached, n.Name)
	}
	for name := range cached {
		s.rmNode(name)
		forgetNodeDevices(name)
	}
	_, overallnodeMap, _, err := s.getNodesUsage(nil, nil)
	if err != nil {
		klog.ErrorS(err, "Failed to get node usage")
		return
	}
	s.overviewstatus = *overallnodeMap

	if dev, ok := device.GetDevices()[remotegpu.RemoteGPUDevice].(*remotegpu.RemoteGPUDevices); ok {
		ctx, cancel := context.WithTimeout(context.Background(), sessionReconcileTimeout)
		dev.ReconcileServers(ctx)
		dev.ReconcileSessionStubs(ctx)
		cancel()
	}

	s.rebuildTopology(rawNodes)

	s.lastSyncSuccessTime.Store(time.Now().Unix())
	s.synced.Store(true)
}

// refreshCordonAnnotation keeps the scheduler's cached Node in step with the
// hami.io/device-cordon annotation on the live, listed Node, independent of
// each vendor's CheckHealth/needUpdate signal in the loop above. Without this,
// a cordon or uncordon written to an otherwise-steady node (same GPU count,
// same register annotation) is silently ignored, because no vendor ever
// reports needUpdate for a cordon-only change.
func (s *Scheduler) refreshCordonAnnotation(node *corev1.Node) {
	cached, err := s.GetNode(node.Name)
	if err != nil || cached.Node == nil {
		// Not yet in the cache (or a cache miss); the addNode path below, on
		// first registration, will set the cordon value, so there is nothing
		// to refresh yet.
		return
	}
	liveCordon := node.Annotations[common.DeviceCordonAnnotation]
	cachedCordon := cached.Node.Annotations[common.DeviceCordonAnnotation]
	if liveCordon == cachedCordon {
		return
	}
	klog.InfoS("Refreshing cached node for device-cordon annotation change",
		"nodeName", node.Name, "from", cachedCordon, "to", liveCordon)
	s.refreshNodeAnnotation(node.Name, common.DeviceCordonAnnotation, node)
}

func (s *Scheduler) updateSchedulerLabel() {
	namespace, podName := os.Getenv("POD_NAMESPACE"), os.Getenv("POD_NAME")
	if namespace == "" || podName == "" {
		return
	}
	pods := s.podLister.Pods(namespace)
	self, err := pods.Get(podName)
	if err != nil {
		klog.V(4).InfoS("Scheduler pod not available in cache", "pod", klog.KRef(namespace, podName), "err", err)
		return
	}
	// A pod that is shutting down keeps running during its preStop sleep.
	// Without leader election it still sees itself as leader, so it must not
	// take the label back from its replacement.
	if util.IsPodTerminating(self) {
		return
	}
	const instanceLabel = "app.kubernetes.io/instance"
	schedulerSelector := labels.Set{util.HAMiComponentLabel: util.HAMiComponentScheduler}.AsSelector()
	instance := self.Labels[instanceLabel]
	schedulerPods, err := pods.List(schedulerSelector)
	if err != nil {
		klog.ErrorS(err, "Failed to list hami scheduler pods from lister",
			"namespace", os.Getenv("POD_NAMESPACE"),
			"selector", schedulerSelector.String(),
		)
		return
	}

	// The scheduler Service sends webhook calls to the pod labeled leader.
	// Label this pod first and only then demote the others, so the old leader
	// keeps getting traffic until this one can take it. If the patch fails,
	// leave the others alone and try again on the next round.
	if self.Labels[util.HAMiRoleLabel] != util.HAMiRoleLabelValueLeader {
		err := util.PatchPodLabels(
			namespace,
			podName,
			map[string]string{util.HAMiRoleLabel: util.HAMiRoleLabelValueLeader},
		)
		if err != nil {
			klog.ErrorS(err, "Failed to patch the leader label to hami scheduler pod",
				"namespace", namespace,
				"pod", podName,
			)
			return
		}
		klog.V(4).InfoS("Successfully patched leader label to hami scheduler pod",
			"namespace", namespace,
			"pod", podName,
		)
	}

	// The Service only sends traffic to ready pods. Until this pod is ready,
	// keep the old leader labeled so the webhook still has an endpoint.
	if !isPodReady(self) {
		klog.V(4).InfoS("Scheduler pod is not ready yet, keeping the other pods labeled",
			"namespace", namespace,
			"pod", podName,
		)
		return
	}

	for idx := range schedulerPods {
		pod := schedulerPods[idx]
		if pod.Name == podName || pod.Labels[instanceLabel] != instance {
			continue
		}
		if pod.Labels[util.HAMiRoleLabel] == util.HAMiRoleLabelValueFollower {
			continue
		}
		err := util.PatchPodLabels(
			pod.Namespace,
			pod.Name,
			map[string]string{util.HAMiRoleLabel: util.HAMiRoleLabelValueFollower},
		)
		if err != nil {
			klog.ErrorS(err, "Failed to patch leader label from pod",
				"namespace", pod.Namespace,
				"pod", pod.Name,
			)
		} else {
			klog.V(4).InfoS("Successfully patched follower label to hami scheduler pod",
				"namespace", pod.Namespace,
				"pod", pod.Name,
			)
		}
	}
}

func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// IsSynced returns true when the scheduler's internal node/device cache has
// completed at least one successful sync cycle and is ready to serve requests.
// It uses atomic lock-free reads and is safe to call from Prometheus Collect callbacks
// without contending on the scheduler's write lock during cache refreshes.
func (s *Scheduler) IsSynced() bool {
	if s.leaderManager != nil && !s.leaderManager.IsLeader() {
		return false
	}
	return s.synced.Load()
}

func (s *Scheduler) LastSyncSuccessTime() int64 {
	return s.lastSyncSuccessTime.Load()
}

func (s *Scheduler) WaitForCacheSync(ctx context.Context) bool {
	err := wait.PollUntilContextCancel(ctx, syncedPollPeriod, true, func(context.Context) (done bool, err error) {
		return s.IsSynced(), nil
	})
	if err != nil {
		klog.ErrorS(err, "failed to poll until context cancel")
		return false
	}

	return true
}

// InspectAllNodesUsage is used by metrics monitor.
func (s *Scheduler) InspectAllNodesUsage() *map[string]*NodeUsage {
	s.lock.RLock()
	defer s.lock.RUnlock()

	if s.leaderManager != nil && !s.leaderManager.IsLeader() {
		empty := make(map[string]*NodeUsage)
		return &empty
	}

	snapshot := make(map[string]*NodeUsage, len(s.overviewstatus))
	for nodeID, usage := range s.overviewstatus {
		snapshot[nodeID] = usage.DeepCopy()
	}
	return &snapshot
}

// numaBindingRequested reports whether the pod requests numa-bind affinity.
func numaBindingRequested(task *corev1.Pod) bool {
	if task == nil {
		return false
	}
	for _, key := range []string{nvidia.NumaBind, amd.AMDNumaBind} {
		if enforce, err := strconv.ParseBool(task.Annotations[key]); err == nil && enforce {
			return true
		}
	}
	return false
}

// buildNodeUsage creates the mutable device-usage view used while scoring a task
// against node. The source NodeInfo is treated as an immutable cache snapshot.
func buildNodeUsage(node *device.NodeInfo, task *corev1.Pod) *NodeUsage {
	userGPUPolicy := util.GetGPUSchedulerPolicyByPod(device.GPUSchedulerPolicy, task)
	nodeUsage := &NodeUsage{
		Node:     node.Node,
		NodeInfo: node,
		Devices: policy.DeviceUsageList{
			Policy:      userGPUPolicy,
			NumaBind:    numaBindingRequested(task),
			DeviceLists: make([]*policy.DeviceListsScore, 0),
		},
	}
	for vendor, vendorDevices := range node.Devices {
		for _, d := range vendorDevices {
			deviceVendor := d.DeviceVendor
			if deviceVendor == "" {
				deviceVendor = vendor
			}
			nodeUsage.Devices.DeviceLists = append(nodeUsage.Devices.DeviceLists, &policy.DeviceListsScore{
				Score: 0,
				Device: &device.DeviceUsage{
					ID:           d.ID,
					Index:        d.Index,
					Used:         0,
					Count:        d.Count,
					Usedmem:      0,
					Totalmem:     d.Devmem,
					Totalcore:    d.Devcore,
					Usedcores:    0,
					MigProfiles:  d.MIGProfiles,
					Mode:         d.Mode,
					Type:         d.Type,
					DeviceVendor: deviceVendor,
					Numa:         d.Numa,
					Health:       d.Health,
					// PodInfos is left nil: every consumer ranges over it or
					// appends to it, and this runs once per device per node on
					// every Filter call.
					CustomInfo: maps.Clone(d.CustomInfo),
				},
			})
		}
	}
	return nodeUsage
}

func buildTransientNodeInfo(node *corev1.Node) (*device.NodeInfo, error) {
	nodeInfo := &device.NodeInfo{
		ID:      node.Name,
		Node:    node.DeepCopy(),
		Devices: make(map[string][]device.DeviceInfo),
	}
	for _, devInstance := range device.GetDevices() {
		nodedevices, err := devInstance.GetNodeDevices(*node)
		if err != nil || len(nodedevices) == 0 {
			continue
		}
		for _, deviceInfo := range nodedevices {
			nodeInfo.Devices[deviceInfo.DeviceVendor] = append(nodeInfo.Devices[deviceInfo.DeviceVendor], *deviceInfo)
		}
	}
	if len(nodeInfo.Devices) == 0 {
		return nil, errors.New(common.GenReason(map[string]int{common.NodeUnregistered: 1}, 1))
	}
	return nodeInfo, nil
}

func nodeListLen(nodes *corev1.NodeList) int {
	if nodes == nil {
		return 0
	}
	return len(nodes.Items)
}

func migAllocationUsage(allocation nvidia.MigAllocation) device.MigAllocation {
	usage := device.MigAllocation{
		Profile: allocation.Profile, Placement: allocation.Placement,
		MigUUID:      allocation.MigUUID,
		RuntimeReady: allocation.MigUUID != "" && allocation.GPUInstanceID != nil && allocation.ComputeInstanceID != nil,
	}
	if allocation.GPUInstanceID != nil {
		usage.GPUInstanceID = *allocation.GPUInstanceID
	}
	if allocation.ComputeInstanceID != nil {
		usage.ComputeInstanceID = *allocation.ComputeInstanceID
	}
	return usage
}

// getNodesUsage builds device-usage snapshots for the requested candidate nodes.
// With nil candidates it builds a full snapshot of the scheduler's registered
// node cache for the metrics overview.
func (s *Scheduler) getNodesUsage(nodes *[]string, task *corev1.Pod) (*map[string]*NodeUsage, *map[string]*NodeUsage, map[string]string, error) {
	return s.nodesUsageFrom(nodes, task, s.podManager.ListPodsInfoForNodes(nodes), nil)
}

// nodesUsageFrom builds the snapshot of getNodesUsage from podsInfo, as if
// the pods in without held no devices. Usage is rebuilt, not subtracted,
// because a core mask or a MIG placement cannot be subtracted.
func (s *Scheduler) nodesUsageFrom(nodes *[]string, task *corev1.Pod, podsInfo []*device.PodInfo, without map[k8stypes.UID]struct{}) (*map[string]*NodeUsage, *map[string]*NodeUsage, map[string]string, error) {
	overallnodeMap := make(map[string]*NodeUsage)
	cachenodeMap := make(map[string]*NodeUsage)
	failedNodes := make(map[string]string)

	// Snapshot only the nodes the caller asked about. Filter and the NUMA
	// refit handler pass a candidate list and discard the second return value,
	// so building and deep-copying the rest of the registered-node cache is
	// wasted work. The register loop passes nil so the metrics overview remains
	// complete for the full registered-node cache.
	if nodes == nil {
		allNodes, err := s.ListNodes()
		if err != nil {
			return &overallnodeMap, &overallnodeMap, failedNodes, err
		}
		for _, node := range allNodes {
			overallnodeMap[node.ID] = buildNodeUsage(node, task)
		}
	} else {
		candidateNodes := s.GetNodes(*nodes)
		for _, nodeID := range *nodes {
			node, ok := candidateNodes[nodeID]
			if !ok {
				// The identified node does not have a gpu device, so the log here has no practical meaning,increase log priority.
				klog.V(5).InfoS("node unregistered", "node", nodeID)
				failedNodes[nodeID] = common.GenReason(map[string]int{common.NodeUnregistered: 1}, 1)
				continue
			}
			// ListNodes drops entries whose Node is nil, but GetNodes retains
			// them so the caller can report the candidate accurately. Building
			// usage from one leaves a NodeUsage with a nil Node that the scoring
			// path dereferences, so apply the same filter here.
			if node == nil || node.Node == nil {
				klog.V(5).InfoS("node usage not found in snapshot", "node", nodeID)
				failedNodes[nodeID] = common.GenReason(map[string]int{common.NodeUsageUnavailable: 1}, 1)
				continue
			}
			usage := buildNodeUsage(node, task)
			overallnodeMap[node.ID] = usage
			cachenodeMap[node.ID] = usage
		}
	}

	for _, p := range podsInfo {
		if _, gone := without[p.UID]; gone {
			continue
		}
		node, ok := overallnodeMap[p.NodeID]
		if !ok {
			// With a candidate list most Pods sit on nodes that were
			// deliberately not snapshotted, so only report this when every
			// node was built and a miss really means an unknown node.
			if nodes == nil {
				klog.V(5).InfoS("pod allocated unknown node resources",
					"pod", klog.KRef(p.Namespace, p.Name), "nodeID", p.NodeID)
			}
			continue
		}
		allocationsByGPU := map[string][]nvidia.MigAllocation{}
		if slotRaw, ok := p.Annotations[nvidia.MigAllocationsAnnotation]; ok {
			if allocations, err := nvidia.DecodeMigAllocations(slotRaw); err == nil {
				for _, allocation := range allocations {
					allocationsByGPU[allocation.GPUUUID] = append(allocationsByGPU[allocation.GPUUUID], allocation)
				}
			}
		}
		for devType, podsingleds := range p.Devices {
			for _, ctrdevs := range podsingleds {
				for _, udevice := range ctrdevs {
					matched := false
					for _, d := range node.Devices.DeviceLists {
						deviceID := udevice.UUID
						if matchesDevice(d.Device, devType, deviceID) {
							matched = true
							// Raw entries carry no slot count; clamp to at least one.
							slots := max(udevice.Slots, 1)
							d.Device.Used += slots
							d.Device.Usedmem += udevice.Usedmem
							if accounting, ok := device.GetDevices()[udevice.Type].(device.CoreMaskAccounting); ok {
								d.Device.Usedcores = accounting.AccumulateCores(d.Device.Usedcores, udevice.Usedcores)
							} else {
								d.Device.Usedcores += udevice.Usedcores
							}
							d.Device.PodInfos = append(d.Device.PodInfos, p)

							if allocations := allocationsByGPU[udevice.UUID]; devType == nvidia.NvidiaGPUDevice && len(allocations) > 0 {
								if strings.Compare(d.Device.Mode, "hami-core") == 0 {
									klog.Errorf("found a mig task running on a hami-core GPU\n")
									d.Device.Health = false
									continue
								}
								allocation := allocations[0]
								allocationsByGPU[udevice.UUID] = allocations[1:]
								d.Device.MigAllocationsInUse = append(d.Device.MigAllocationsInUse, migAllocationUsage(allocation))
								continue
							}
							if d.Device.Mode == nvidia.MigMode {
								klog.ErrorS(nil, "MIG Pod lacks a matching profile/placement reservation", "pod", klog.KRef(p.Namespace, p.Name), "gpuUUID", udevice.UUID)
								d.Device.Health = false
							}
						}
					}
					if !matched {
						klog.ErrorS(nil, "pod allocated unknown or stale device resources", "pod", klog.KRef(p.Namespace, p.Name), "nodeID", p.NodeID, "gpuUUID", udevice.UUID)
						// The node withdrew this GPU, for example because it is lost.
						// The reservations on it take nothing from the other GPUs.
						delete(allocationsByGPU, udevice.UUID)
					}
				}
			}
		}
		for gpuUUID, allocations := range allocationsByGPU {
			if len(allocations) == 0 {
				continue
			}
			matched := false
			for _, d := range node.Devices.DeviceLists {
				if !matchesDevice(d.Device, nvidia.NvidiaGPUDevice, gpuUUID) {
					continue
				}
				matched = true
				if d.Device.Mode != nvidia.MigMode {
					klog.ErrorS(nil, "unconsumed MIG reservations reference a non-MIG device", "pod", klog.KRef(p.Namespace, p.Name), "gpuUUID", gpuUUID, "reservations", len(allocations))
					d.Device.Health = false
					break
				}
				for _, allocation := range allocations {
					d.Device.MigAllocationsInUse = append(d.Device.MigAllocationsInUse, migAllocationUsage(allocation))
				}
				klog.InfoS("restored MIG reservations missing from cached Pod devices", "pod", klog.KRef(p.Namespace, p.Name), "gpuUUID", gpuUUID, "reservations", len(allocations))
				break
			}
			if !matched {
				klog.ErrorS(nil, "unconsumed MIG reservations reference an unknown device", "pod", klog.KRef(p.Namespace, p.Name), "gpuUUID", gpuUUID, "reservations", len(allocations))
				for _, d := range node.Devices.DeviceLists {
					if d.Device.DeviceVendor == nvidia.NvidiaGPUDevice && d.Device.Mode == nvidia.MigMode {
						d.Device.Health = false
					}
				}
			}
		}
		klog.V(5).Infof("usage: pod %v assigned %v %v", p.Name, p.NodeID, p.Devices)
	}
	return &cachenodeMap, &overallnodeMap, failedNodes, nil
}

func (s *Scheduler) getSimulationNodesUsage(nodes *corev1.NodeList, task *corev1.Pod) (*map[string]*NodeUsage, map[string]string, error) {
	candidateNodes := make(map[string]*NodeUsage)
	failedNodes := make(map[string]string)
	if nodes == nil {
		klog.V(3).InfoS("Simulation node usage requested with nil node list",
			"pod", klog.KObj(task))
		return &candidateNodes, failedNodes, nil
	}
	klog.V(3).InfoS("Building simulation node usage from request nodes",
		"pod", klog.KObj(task),
		"nodesLen", len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		nodeInfo, err := buildTransientNodeInfo(node)
		if err != nil {
			klog.V(4).InfoS("Simulation node rejected during transient node construction",
				"pod", klog.KObj(task),
				"node", node.Name,
				"reason", err.Error())
			failedNodes[node.Name] = err.Error()
			continue
		}
		candidateNodes[node.Name] = buildNodeUsage(nodeInfo, task)
	}
	klog.V(3).InfoS("Built simulation node usage",
		"pod", klog.KObj(task),
		"candidateNodes", len(candidateNodes),
		"failedNodes", len(failedNodes))
	return &candidateNodes, failedNodes, nil
}

func (s *Scheduler) cleanupStalePodAllocation(pod *corev1.Pod) {
	s.removePodAllocation(pod)
}

func (s *Scheduler) lockAllDevices(node *corev1.Node, pod *corev1.Pod) error {
	devs := device.GetDevices()
	keys := make([]string, 0, len(devs))
	for k := range devs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	acquired := make([]device.Devices, 0, len(keys))
	for _, k := range keys {
		val := devs[k]
		if err := val.LockNode(node, pod); err != nil {
			for _, locked := range slices.Backward(acquired) {
				if relErr := locked.ReleaseNodeLock(node, pod); relErr != nil {
					klog.ErrorS(relErr, "Failed to release node lock during rollback", "node", node.Name, "pod", klog.KObj(pod))
				}
			}
			return err
		}
		acquired = append(acquired, val)
	}
	return nil
}

func (s *Scheduler) releaseAllDevices(node *corev1.Node, pod *corev1.Pod) {
	devs := device.GetDevices()
	keys := make([]string, 0, len(devs))
	for k := range devs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := devs[k]
		if err := val.ReleaseNodeLock(node, pod); err != nil {
			klog.ErrorS(err, "Failed to release node lock", "node", node.Name, "pod", klog.KObj(pod))
		}
	}
}

func (s *Scheduler) acquireNodeLocks(node *corev1.Node, pod *corev1.Pod) error {
	if config.NodeLockRetryTimeout <= 0 {
		return s.lockAllDevices(node, pod)
	}

	deadline := time.Now().Add(config.NodeLockRetryTimeout)
	for {
		err := s.lockAllDevices(node, pod)
		if err == nil {
			return nil
		}
		if !nodelockutil.IsNodeLockContention(err) {
			return err
		}
		// A look at the cached node costs no API call. Try the live lock every 5s
		// anyway: the cache can be late, or the holder gone.
		for retry := time.Now().Add(5 * time.Second); ; {
			if time.Now().After(deadline) {
				return fmt.Errorf("timed out after %v waiting for node %s to be unlocked: %w",
					config.NodeLockRetryTimeout, node.Name, nodelockutil.ErrNodeLockContention)
			}
			select {
			case <-s.stopCh:
				return fmt.Errorf("scheduler shutting down while waiting for node lock: %w", nodelockutil.ErrNodeLockContention)
			case <-time.After(100 * time.Millisecond):
			}
			cached, err := s.nodeLister.Get(node.Name)
			if err != nil || cached.Annotations[nodelockutil.NodeLockKey] == "" || time.Now().After(retry) {
				break
			}
		}
	}
}

// verifyBindTarget rejects a bind request that does not describe the live pod
// it names. Everything below it acts on privileged state: node locks, an
// annotation patch and the binding itself, all driven by fields the caller
// supplied.
func (s *Scheduler) verifyBindTarget(args extenderv1.ExtenderBindingArgs, current *corev1.Pod) error {
	// An absent UID is refused rather than waved through, otherwise omitting
	// the field is all it takes to skip the identity check below.
	if args.PodUID == "" {
		return fmt.Errorf("bind request for pod %s/%s carries no UID", args.PodNamespace, args.PodName)
	}
	if current.UID != args.PodUID {
		return fmt.Errorf("pod %s/%s has UID %s, bind request carries UID %s",
			args.PodNamespace, args.PodName, current.UID, args.PodUID)
	}
	if current.Spec.NodeName != "" {
		return fmt.Errorf("pod %s/%s is already assigned to node %s",
			args.PodNamespace, args.PodName, current.Spec.NodeName)
	}
	// The node the filter phase picked is the only node this pod may be bound
	// to. Binding it elsewhere would leave the reservation on the scheduled
	// node while the pod consumes devices on another.
	pi, reserved := s.podManager.GetPod(current)
	if !reserved {
		if remotegpu.PodRequestsRemoteGPU(current) {
			if _, selected := current.Annotations[remotegpu.LupineServerSelectorAnno]; selected {
				return fmt.Errorf("RemoteGPU pod %s/%s has no scheduler reservation", args.PodNamespace, args.PodName)
			}
		}
		return nil
	}
	if pi.NodeID != "" && pi.NodeID != args.Node {
		return fmt.Errorf("pod %s/%s was scheduled to node %s, bind request names node %s",
			args.PodNamespace, args.PodName, pi.NodeID, args.Node)
	}
	return nil
}

// Bind validates and commits a reserved device allocation to the target node.
func (s *Scheduler) Bind(args extenderv1.ExtenderBindingArgs) (*extenderv1.ExtenderBindingResult, error) {
	klog.InfoS("Attempting to bind pod to node", "pod", args.PodName, "namespace", args.PodNamespace, "node", args.Node)
	var res *extenderv1.ExtenderBindingResult

	binding := &corev1.Binding{
		ObjectMeta: metav1.ObjectMeta{Name: args.PodName, Namespace: args.PodNamespace, UID: args.PodUID},
		Target:     corev1.ObjectReference{Kind: "Node", Name: args.Node},
	}

	current, err := s.podLister.Pods(args.PodNamespace).Get(args.PodName)
	ctx, span := tracing.Tracer().Start(s.bindParentContext(args.PodUID, current), "bind",
		trace.WithAttributes(
			tracing.PodUIDKey.String(string(args.PodUID)),
			tracing.PodNameKey.String(args.PodName),
			tracing.NamespaceKey.String(args.PodNamespace),
			tracing.NodeKey.String(args.Node),
		))
	defer span.End()
	if err != nil {
		klog.ErrorS(err, "Failed to get pod from cache", tracing.WithTraceID(span, "pod", args.PodName, "namespace", args.PodNamespace)...)
		s.cleanupStalePodAllocation(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       args.PodUID,
				Name:      args.PodName,
				Namespace: args.PodNamespace,
			},
		})
		s.GetAllocationMetrics().ObserveAllocationFailure("bind", "unknown", metrics.FailureReasonLookup)
		tracing.SetFailure(span, string(metrics.FailureReasonLookup), err.Error())
		return &extenderv1.ExtenderBindingResult{Error: err.Error()}, err
	}
	if span.IsRecording() {
		span.SetAttributes(tracing.DeviceTypeKey.String(s.podAllocationType(current)))
	}

	if err := s.verifyBindTarget(args, current); err != nil {
		klog.ErrorS(err, "Rejecting bind request", tracing.WithTraceID(span, "pod", args.PodName, "namespace", args.PodNamespace, "node", args.Node)...)
		s.GetAllocationMetrics().ObserveAllocationFailure("bind", s.podAllocationType(current), metrics.FailureReasonIdentity)
		tracing.SetFailure(span, string(metrics.FailureReasonIdentity), err.Error())
		return &extenderv1.ExtenderBindingResult{Error: err.Error()}, nil
	}

	klog.InfoS("Trying to get the target node for pod", "pod", args.PodName, "namespace", args.PodNamespace, "node", args.Node)

	node, err := s.nodeLister.Get(args.Node)
	if err != nil {
		klog.ErrorS(err, "Failed to get node from cache", tracing.WithTraceID(span, "node", args.Node)...)
		s.recordScheduleBindingResultEvent(current, EventReasonBindingFailed, []string{}, fmt.Errorf("failed to get node %s", args.Node))
		deviceType := s.podAllocationType(current)
		s.cleanupStalePodAllocation(current)
		s.GetAllocationMetrics().ObserveAllocationFailure("bind", deviceType, metrics.FailureReasonLookup)
		tracing.SetFailure(span, string(metrics.FailureReasonLookup), err.Error())
		res = &extenderv1.ExtenderBindingResult{Error: err.Error()}
		return res, nil
	}

	// bound says the pod is, or may be, on its node, so a RemoteGPU booking
	// must stay.
	bound := false
	// release says the pod is marked as allocating, which stops
	// releaseOnSchedulingFailureLocked, but is surely on no node.
	release := false
	pi, reserved := s.podManager.GetPod(current)
	fail := func(e error) (*extenderv1.ExtenderBindingResult, error) {
		klog.InfoS("Release node locks", tracing.WithTraceID(span, "node", args.Node)...)
		s.releaseAllDevices(node, current)
		if remote, ok := device.GetDevices()[remotegpu.RemoteGPUCommonWord].(*remotegpu.RemoteGPUDevices); ok && !bound {
			remote.ReleaseReservation(current)
		}
		// Drop unconfirmed Domain Lease claims only when no other admitted
		// sibling can still bind. Serialize with Filter's claim/reservation
		// publication under allocLock. Sticky claims stay until Release.
		if group, _, hard := s.topologyHardGangNeedsLease(current); hard {
			s.allocLock.Lock()
			if !s.topologyGangHasOutstandingAdmission(current, group) {
				s.topologyDomainLease.ReleaseUnconfirmed(group)
			}
			s.allocLock.Unlock()
		}
		span.AddEvent("reservation released")
		reason := metrics.FailureReasonBind
		if e != nil {
			reason = bindFailureReason(e)
		}
		s.GetAllocationMetrics().ObserveAllocationFailure("bind", s.podAllocationType(current), reason)
		s.GetAllocationMetrics().ObserveBindRollback("bind", s.podAllocationType(current), reason)
		s.recordScheduleBindingResultEvent(current, EventReasonBindingFailed, []string{}, e)
		errStr := ""
		if e != nil {
			errStr = e.Error()
		}
		tracing.SetFailure(span, string(reason), errStr)
		if release && reserved {
			s.allocLock.Lock()
			defer s.allocLock.Unlock()
			// Keep what a later Filter reserved, or another Bind bound, while
			// this Bind was running.
			key := reservationKey(pi.Pod)
			if latest, ok := s.podManager.GetPod(current); ok && latest.Spec.NodeName == "" && reservationKey(latest.Pod) == key {
				s.reconcileTopologyGangLease(s.removePodAllocationLocked(current))
				s.markReservationReleased(current.UID, key)
				s.clearReleasedAllocation(pi.Pod)
			}
		}
		return &extenderv1.ExtenderBindingResult{Error: errStr}, nil
	}

	// A RemoteGPU selector can stop matching after Filter has made a
	// reservation (for example, following a pool refresh after a server label
	// change). Validate it only after fail is available: rejection must release
	// this Pod's short-lived pool booking just like every other bind failure.
	remote, hasRemote := device.GetDevices()[remotegpu.RemoteGPUCommonWord].(*remotegpu.RemoteGPUDevices)
	remoteReserved := false
	if reserved && hasRemote {
		if err := remote.ValidateReservedServer(current, pi.Devices); err != nil {
			klog.ErrorS(err, "Reserved RemoteGPU server no longer matches pod selector", "pod", klog.KObj(current))
			return fail(err)
		}
		// The booking stays pinned while Bind runs, which can outlast heldTTL.
		defer func() { remote.UnpinReservation(current, bound) }()
		// A pod without remote GPUs still has an empty entry per container.
		remoteReserved = slices.ContainsFunc(pi.Devices[remotegpu.RemoteGPUCommonWord], func(d device.ContainerDevices) bool { return len(d) > 0 })
	}

	_, lockSpan := tracing.Tracer().Start(ctx, "lock node")
	if err = s.acquireNodeLocks(node, current); err != nil {
		tracing.SetError(lockSpan, err.Error())
		lockSpan.End()
		klog.ErrorS(err, "Failed to lock node", "node", args.Node, "pod", klog.KObj(current))
		return fail(err)
	}
	lockSpan.End()

	tmppatch := map[string]string{
		util.BindTimeAnnotations: strconv.FormatInt(time.Now().Unix(), 10),
	}
	// GKE allocates TPU chips without reporting a HAMi device-plugin result.
	if s.podAllocationType(current) != googletpu.GoogleTPUDevice {
		tmppatch[util.DeviceBindPhase] = util.DeviceBindAllocating
	}

	release = true
	_, patchSpan := tracing.Tracer().Start(ctx, "patch pod")
	if err = util.PatchPodAnnotations(current, tmppatch); err != nil {
		tracing.SetError(patchSpan, err.Error())
		patchSpan.End()
		klog.ErrorS(err, "Failed to patch pod annotations", "pod", klog.KObj(current))
		return fail(fmt.Errorf("%w: %v", errBindAnnotationPatch, err))
	}
	patchSpan.End()

	// The pod's Lupine server starts while the pod does.
	if remoteReserved {
		if err = remote.StartServer(context.Background(), current); err != nil {
			klog.ErrorS(err, "Failed to start the Lupine server", "pod", klog.KObj(current))
			return fail(err)
		}
	}

	group, gangSize, hardGang := s.topologyHardGangNeedsLease(current)
	if hardGang {
		s.allocLock.Lock()
		pin, ok := s.topologyDomainLease.ProtectBind(group)
		s.allocLock.Unlock()
		if !ok {
			if remoteReserved {
				remote.StopServer(context.Background(), current)
			}
			return fail(fmt.Errorf("topology domain lease expired for group %s; reschedule required", group))
		}
		defer func() {
			s.allocLock.Lock()
			s.topologyDomainLease.UnprotectBind(group, pin)
			s.allocLock.Unlock()
		}()
	}

	_, bindSpan := tracing.Tracer().Start(ctx, "bind pod")
	if err = s.kubeClient.CoreV1().Pods(args.PodNamespace).Bind(context.Background(), binding, metav1.CreateOptions{}); err != nil {
		tracing.SetError(bindSpan, err.Error())
		bindSpan.End()
		klog.ErrorS(err, "Failed to bind pod", "pod", args.PodName, "namespace", args.PodNamespace, "node", args.Node)
		if remoteReserved {
			bound = remote.StopServer(context.Background(), current)
		}
		// Any other error, such as a timeout, can hide a stored binding.
		release = !bound && (apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) || apierrors.IsInvalid(err))
		return fail(err)
	}
	bindSpan.End()
	bound = true

	if hardGang {
		s.allocLock.Lock()
		s.completeTopologyGangBind(current, group, gangSize)
		s.allocLock.Unlock()
	}
	s.GetAllocationMetrics().ObserveAllocation("bind", s.podAllocationType(current))
	s.recordScheduleBindingResultEvent(current, EventReasonBindingSucceed, []string{args.Node}, nil)
	klog.InfoS("Successfully bound pod to node", tracing.WithTraceID(span, "pod", args.PodName, "namespace", args.PodNamespace, "node", args.Node)...)
	return &extenderv1.ExtenderBindingResult{Error: ""}, nil
}

// authoritativePod resolves the pod an extender request names and refuses the
// request unless the live object still matches the identity the request
// carries and is still unscheduled. /filter and /bind authenticate no caller,
// so the pod in the request body is input, not evidence: a caller is free to
// pair a running pod's identity with a spec of its own, and the device
// reservation and annotation patch further down would act on it.
func (s *Scheduler) authoritativePod(claimed *corev1.Pod) (*corev1.Pod, error) {
	if s.podLister != nil {
		live, err := s.podLister.Pods(claimed.Namespace).Get(claimed.Name)
		if err == nil {
			return matchesClaimedPod(claimed, live)
		}
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		// A pod created moments ago may not have reached the informer yet, so
		// a cache miss falls through to the API server rather than being
		// trusted or rejected on its own.
	}
	live, err := s.kubeClient.CoreV1().Pods(claimed.Namespace).Get(context.Background(), claimed.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return matchesClaimedPod(claimed, live)
}

func matchesClaimedPod(claimed, live *corev1.Pod) (*corev1.Pod, error) {
	// An absent UID is refused rather than waved through, otherwise omitting
	// the field is all it takes to skip the identity check below.
	if claimed.UID == "" {
		return nil, fmt.Errorf("filter request for pod %s/%s carries no UID", claimed.Namespace, claimed.Name)
	}
	if live.UID != claimed.UID {
		return nil, fmt.Errorf("pod %s/%s has UID %s, filter request carries UID %s",
			claimed.Namespace, claimed.Name, live.UID, claimed.UID)
	}
	if live.Spec.NodeName != "" {
		return nil, fmt.Errorf("pod %s/%s is already assigned to node %s",
			claimed.Namespace, claimed.Name, live.Spec.NodeName)
	}
	return live, nil
}

func (s *Scheduler) ensureSuperpodInformersForPod(pod *corev1.Pod) error {
	if pod == nil ||
		pod.Labels[util.TaskIDLabel] == "" ||
		!util.PolicyContains(resolveNodeSchedulerPolicy(pod), util.NodeSchedulerPolicySuperpod) {
		return nil
	}
	if err := s.ensureSuperpodInformers(); err != nil {
		return fmt.Errorf("failed to initialize SuperPod informers: %w", err)
	}
	return nil
}

// Filter selects a node and reserves devices for a scheduler extender request.
func (s *Scheduler) Filter(args extenderv1.ExtenderArgs) (*extenderv1.ExtenderFilterResult, error) {
	start := time.Now()
	klog.InfoS("Starting schedule filter process", "pod", args.Pod.Name, "uuid", args.Pod.UID, "namespace", args.Pod.Namespace)
	// Simulation callers describe pods that need not exist, and the path they
	// take reserves nothing, so only the scheduling path resolves the pod.
	pod := args.Pod
	if args.Nodes == nil {
		live, err := s.authoritativePod(args.Pod)
		if err != nil {
			klog.ErrorS(err, "Rejecting filter request", "pod", klog.KObj(args.Pod))
			return nil, err
		}
		pod = live
	}

	resourceReqs, reqErr := device.Resourcereqs(pod)
	if reqErr != nil {
		// A container declared HAMi resources but the request is invalid
		// (for example a core limit out of the 0-100 range). Failing closed
		// rejects the pod here; treating it as device-less would bind it
		// with no device at all.
		err := fmt.Errorf("invalid device request for pod %v: %w", pod.Name, reqErr)
		klog.ErrorS(nil, "Rejecting pod with an invalid device request", "pod", klog.KObj(pod), "error", reqErr)
		s.recordScheduleFilterResultEvent(pod, EventReasonFilteringFailed, "", err)
		return &extenderv1.ExtenderFilterResult{
			FailedNodes: map[string]string{},
			Error:       err.Error(),
		}, err
	}

	hasHAMiResource := false

	for _, reqMap := range resourceReqs {
		if len(reqMap) > 0 {
			hasHAMiResource = true
			break
		}
	}

	if !hasHAMiResource {
		klog.V(1).InfoS("Pod does not request any resources", "pod", pod.Name)
		// Simulation callers such as the cluster autoscaler send Nodes
		// instead of NodeNames; echo both back so a pod without HAMi
		// resources keeps every candidate node on either protocol shape.
		return &extenderv1.ExtenderFilterResult{
			Nodes:       args.Nodes,
			NodeNames:   args.NodeNames,
			FailedNodes: nil,
			Error:       "",
		}, nil
	}
	if err := s.ensureSuperpodInformersForPod(pod); err != nil {
		err = fmt.Errorf("calcScore failed %v for pod %v", err, pod.Name)
		if args.Nodes == nil {
			s.GetAllocationMetrics().ObserveAllocationFailure("filter", deviceTypeForRequests(resourceReqs), metrics.FailureReasonInternal)
			s.recordFilterFailure(start, pod, resourceReqs, len(*args.NodeNames), nil, metrics.FailureReasonInternal, err.Error())
			s.recordScheduleFilterResultEvent(pod, EventReasonFilteringFailed, "", err)
		}
		return nil, err
	}
	if args.Nodes != nil {
		return s.filterSimulation(args, resourceReqs)
	}

	s.allocLock.Lock()
	defer s.allocLock.Unlock()

	if pi, ok := s.podManager.TakeAndDeletePod(pod); ok {
		s.quotaManager.RmUsage(pod, pi.Devices)
		delete(s.refitWrites, pod.UID)
		delete(s.filterWrites, pod.UID)
	}
	s.restoreTopologyGangClaims()
	// Devices held back for nominated pods and by reservations count as taken.
	nominated := s.nominatedReservations(pod)
	podsInfo := append(s.podManager.ListPodsInfoForNodes(args.NodeNames), nominated...)
	podsInfo = append(podsInfo, s.reservedFrom(pod, nil)...)
	nodeUsage, _, failedNodes, err := s.nodesUsageFrom(args.NodeNames, pod, podsInfo, nil)
	if err != nil {
		s.GetAllocationMetrics().ObserveAllocationFailure("filter", deviceTypeForRequests(resourceReqs), metrics.FailureReasonInternal)
		s.recordFilterFailure(start, pod, resourceReqs, len(*args.NodeNames), failedNodes, metrics.FailureReasonInternal, err.Error())
		s.recordScheduleFilterResultEvent(pod, EventReasonFilteringFailed, "", err)
		return nil, err
	}
	if len(failedNodes) != 0 {
		klog.V(5).InfoS("Nodes failed during usage retrieval", "nodes", failedNodes)
	}
	var fleetRev uint64
	rgpu, hasRGPU := device.GetDevices()[remotegpu.RemoteGPUDevice].(*remotegpu.RemoteGPUDevices)
	if hasRGPU {
		fleetRev = rgpu.FleetRevision()
		defer rgpu.HoldFrom(pod, nominated)()
	}
	nodeScores, err := s.calcScore(nodeUsage, resourceReqs, pod, failedNodes)
	if err != nil {
		if waiting, ok := errors.AsType[*topologyGangWaitingError](err); ok {
			// Leave FailedNodes empty. kube-scheduler retries an extender Error
			// and would otherwise park this Pod as Unschedulable until a
			// sibling that can already see the whole gang binds alone.
			klog.InfoS("topology gang waiting for members", "pod", klog.KObj(pod), "have", waiting.have, "need", waiting.need)
			return &extenderv1.ExtenderFilterResult{Error: waiting.Error()}, nil
		}
		err := fmt.Errorf("calcScore failed %v for pod %v", err, pod.Name)
		s.GetAllocationMetrics().ObserveAllocationFailure("filter", deviceTypeForRequests(resourceReqs), metrics.FailureReasonInternal)
		s.recordFilterFailure(start, pod, resourceReqs, len(*args.NodeNames), failedNodes, metrics.FailureReasonInternal, err.Error())
		s.recordScheduleFilterResultEvent(pod, EventReasonFilteringFailed, "", err)
		return nil, err
	}
	if len((*nodeScores).NodeList) == 0 {
		klog.V(4).InfoS("No available nodes meet the required scores", "pod", pod.Name)
		s.rollbackTopologyGangAdmission(pod)
		if hasRGPU && requestsDevice(resourceReqs, remotegpu.RemoteGPUCommonWord) {
			rgpu.WaitForFleet(pod, fleetRev)
		}
		s.GetAllocationMetrics().ObserveAllocationFailure("filter", deviceTypeForRequests(resourceReqs), metrics.FailureReasonNoFit)
		s.recordFilterFailure(start, pod, resourceReqs, len(*args.NodeNames), failedNodes, metrics.FailureReasonNoFit,
			fmt.Sprintf("no available node, %d nodes do not meet", len(*args.NodeNames)))
		s.recordScheduleFilterResultEvent(pod, EventReasonFilteringFailed, "", fmt.Errorf("no available node, %d nodes do not meet", len(*args.NodeNames)))
		return &extenderv1.ExtenderFilterResult{
			FailedNodes: failedNodes,
		}, nil
	}
	klog.V(4).Infoln("nodeScores_len=", len((*nodeScores).NodeList))
	sort.Sort(nodeScores)
	m := (*nodeScores).NodeList[len((*nodeScores).NodeList)-1]
	ctx, span := startFilterSpan(start, pod, resourceReqs, len(*args.NodeNames), failedNodes)
	defer span.End()
	skipped := s.clearFilterFailure(pod)
	if span.IsRecording() {
		span.SetAttributes(tracing.NodeKey.String(m.NodeID), tracing.DeviceUUIDsKey.StringSlice(podDeviceUUIDs(m.Devices)))
		if skipped > 0 {
			span.SetAttributes(tracing.FilterSkippedAttemptsKey.Int(skipped))
		}
	}
	klog.InfoS("Scheduling pod to node", tracing.WithTraceID(span,
		"podNamespace", pod.Namespace,
		"podName", pod.Name,
		"nodeID", m.NodeID,
		"devices", m.Devices)...)
	annotations := make(map[string]string)
	annotations[util.AssignedNodeAnnotations] = m.NodeID
	annotations[util.AssignedTimeAnnotations] = strconv.FormatInt(time.Now().Unix(), 10)
	annotations[util.AllocationIDAnnotation] = uuid.NewString()
	// Record the total the capacity check just passed, not a later resolve.
	if nodeScores.SuperpodTotal > 0 {
		annotations[util.SuperpodAdmittedTotalAnnotation] = strconv.FormatInt(nodeScores.SuperpodTotal, 10)
	}

	for _, val := range device.GetDevices() {
		val.PatchAnnotations(pod, &annotations, m.Devices)
	}
	annotations = tracing.Inject(ctx, annotations)

	rawDevices := m.Devices
	effectiveDevices := device.CollapseInitContainerUsage(pod, rawDevices)
	if args.Nodes == nil {
		// Cache a copy with the newly written annotations so usage checks run
		// before the informer catches up see the pod's current reservations.
		cachedPod := pod.DeepCopy()
		if cachedPod.Annotations == nil {
			cachedPod.Annotations = make(map[string]string, len(annotations))
		}
		delete(cachedPod.Annotations, nvidia.MigAllocationsAnnotation)
		delete(cachedPod.Annotations, util.SuperpodAdmittedTotalAnnotation)
		maps.Copy(cachedPod.Annotations, annotations)
		added := s.podManager.AddPodWithRawDevices(cachedPod, m.NodeID, effectiveDevices, rawDevices)
		if added {
			s.quotaManager.AddUsage(pod, effectiveDevices) // use collapsed
		}
		s.podManager.SetTraceparent(pod, annotations[tracing.TraceparentAnnotation])
		var deleteAnnotations []string
		if _, hasMig := annotations[nvidia.MigAllocationsAnnotation]; !hasMig {
			deleteAnnotations = append(deleteAnnotations, nvidia.MigAllocationsAnnotation)
		}
		if nodeScores.SuperpodTotal <= 0 {
			// A total that this allocation was not checked for proves nothing.
			deleteAnnotations = append(deleteAnnotations, util.SuperpodAdmittedTotalAnnotation)
		}
		patched, err := util.PatchPodAnnotationsAndGet(pod, annotations, deleteAnnotations...)
		if err != nil {
			s.GetAllocationMetrics().ObserveAllocationFailure("filter", deviceTypeForRequests(resourceReqs), metrics.FailureReasonAnnotationPatch)
			tracing.SetFailure(span, string(metrics.FailureReasonAnnotationPatch), err.Error())
			s.recordScheduleFilterResultEvent(pod, EventReasonFilteringFailed, "", err)
			if added {
				s.quotaManager.RmUsage(pod, effectiveDevices)
			}
			s.podManager.DelPod(pod)
			if hasRGPU {
				rgpu.ReleaseReservation(pod)
			}
			s.rollbackTopologyGangAdmission(pod)
			return nil, err
		}
		s.recordFilterWrite(patched, annotations)
		// The pod got devices, so drop its plan.
		delete(s.preemptionPlans, pod.UID)
		s.forgetReleasedReservation(pod.UID)
	}

	s.GetAllocationMetrics().ObserveAllocation("filter", deviceTypeForRequests(resourceReqs))
	successMsg := genSuccessMsg(len(*args.NodeNames), m.NodeID, nodeScores.NodeList)
	s.recordScheduleFilterResultEvent(pod, EventReasonFilteringSucceed, successMsg, nil)
	res := extenderv1.ExtenderFilterResult{NodeNames: &[]string{m.NodeID}}
	return &res, nil
}

func (s *Scheduler) filterSimulation(args extenderv1.ExtenderArgs, resourceReqs device.PodDeviceRequests) (*extenderv1.ExtenderFilterResult, error) {
	klog.V(2).InfoS("Entering simulation filter path",
		"pod", klog.KObj(args.Pod),
		"nodesLen", nodeListLen(args.Nodes))
	nodeUsage, failedNodes, err := s.getSimulationNodesUsage(args.Nodes, args.Pod)
	if err != nil {
		return nil, err
	}
	klog.V(3).InfoS("Collected simulation node usage for filtering",
		"pod", klog.KObj(args.Pod),
		"candidateNodes", len(*nodeUsage),
		"failedNodes", len(failedNodes))
	// Cluster autoscaler templates often lack topology labels. Skip hard
	// topology only for those nodes; labeled nodes still have to match the rack.
	unlabeled := s.takeUnlabeledSimulationNodes(nodeUsage)
	nodeScores := &policy.NodeScoreList{}
	if len(*nodeUsage) > 0 {
		labeledScores, err := s.calcScoreFilteredView(nodeUsage, resourceReqs, args.Pod, failedNodes, false, true, false, s.simulationTopologyView(args.Nodes))
		if err != nil {
			if waiting, ok := errors.AsType[*topologyGangWaitingError](err); ok {
				if len(unlabeled) == 0 {
					return &extenderv1.ExtenderFilterResult{Error: waiting.Error()}, nil
				}
			} else {
				return nil, fmt.Errorf("calcScore failed %v for pod %v", err, args.Pod.Name)
			}
		} else if labeledScores != nil {
			nodeScores = labeledScores
		}
	}
	if len(unlabeled) > 0 {
		unlabeledScores, err := s.calcScoreFiltered(&unlabeled, resourceReqs, args.Pod, failedNodes, false, true, true)
		if err != nil {
			return nil, fmt.Errorf("calcScore failed %v for pod %v", err, args.Pod.Name)
		}
		if unlabeledScores != nil {
			nodeScores.NodeList = append(nodeScores.NodeList, unlabeledScores.NodeList...)
			if nodeScores.Policy == "" {
				nodeScores.Policy = unlabeledScores.Policy
			}
		}
	}
	if len(nodeScores.NodeList) == 0 {
		klog.V(3).InfoS("Simulation filter found no fit nodes",
			"pod", klog.KObj(args.Pod),
			"failedNodes", failedNodes)
		return &extenderv1.ExtenderFilterResult{
			FailedNodes: failedNodes,
		}, nil
	}
	sort.Sort(nodeScores)
	bestNodeID := nodeScores.NodeList[len(nodeScores.NodeList)-1].NodeID
	filteredNodes := make([]corev1.Node, 0, 1)
	for i := range args.Nodes.Items {
		if args.Nodes.Items[i].Name == bestNodeID {
			filteredNodes = append(filteredNodes, *args.Nodes.Items[i].DeepCopy())
			break
		}
	}
	klog.V(2).InfoS("Simulation filter selected best node",
		"pod", klog.KObj(args.Pod),
		"selectedNode", bestNodeID,
		"filteredNodesLen", len(filteredNodes))
	return &extenderv1.ExtenderFilterResult{
		Nodes: &corev1.NodeList{
			Items: filteredNodes,
		},
		FailedNodes: failedNodes,
	}, nil
}

func genSuccessMsg(totalNodes int, target string, nodes []*policy.NodeScore) string {
	successMsg := "find fit node(%s), %d nodes not fit, %d nodes fit(%s)"
	var scores []string
	for _, no := range nodes {
		scores = append(scores, fmt.Sprintf("%s:%.2f", no.NodeID, no.Score))
	}
	score := strings.Join(scores, ",")
	return fmt.Sprintf(successMsg, target, totalNodes-len(nodes), len(nodes), score)
}
