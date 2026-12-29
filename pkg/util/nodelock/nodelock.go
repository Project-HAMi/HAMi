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

package nodelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/util/client"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

const (
	NodeLockKey = "hami.io/mutex.lock"
	NodeLockSep = ","
)

// ErrNodeLockContention indicates the node lock is currently held by another
// valid pod. Callers may retry this error when the caller is a PodGroup member.
var ErrNodeLockContention = errors.New("node lock contention")

func IsNodeLockContention(err error) bool {
	return errors.Is(err, ErrNodeLockContention)
}

var (
	// nodeLocks manages per-node locks for fine-grained concurrency control.
	nodeLocks = newNodeLockManager()
	// NodeLockTimeout is the global timeout for node locks.
	NodeLockTimeout time.Duration = time.Minute * 5

	DefaultStrategy = wait.Backoff{
		Steps:    5,
		Duration: 100 * time.Millisecond,
		Factor:   2.0,
		Jitter:   0.5,
	}

	// beforeLockNodeMutexHook is an optional test hook called right before acquiring the per-node mutex in LockNode.
	beforeLockNodeMutexHook func(nodeName string, pods *corev1.Pod)
)

// nodeLockManager manages locks on a per-node basis to allow concurrent
// operations on different nodes while maintaining mutual exclusion for
// operations on the same node.
type nodeLockManager struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// newNodeLockManager returns a nodeLockManager with its lock map initialized.
func newNodeLockManager() nodeLockManager {
	return nodeLockManager{
		locks: make(map[string]*sync.Mutex),
	}
}

// getLock returns the mutex for a specific node, creating it if necessary.
// This method is thread-safe.
func (m *nodeLockManager) getLock(nodeName string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.locks[nodeName]; !ok {
		m.locks[nodeName] = &sync.Mutex{}
	}
	return m.locks[nodeName]
}

// deleteLock removes the lock entry for a specific node from the manager.
// It is safe to call regardless of whether a lock exists. Removing the entry
// does not affect any goroutine that may still hold or wait on the returned
// mutex pointer; the mutex object itself is not deallocated by deletion from
// the map.
func (m *nodeLockManager) deleteLock(nodeName string) {
	m.mu.Lock()
	delete(m.locks, nodeName)
	m.mu.Unlock()
}

// CleanupNodeLock deletes in-memory lock bookkeeping for a node. This should
// be called when a node is removed from the cluster (e.g., by a node
// autoscaler) to avoid unbounded growth of the internal lock map.
func CleanupNodeLock(nodeName string) {
	nodeLocks.deleteLock(nodeName)
}

func init() {
	setupNodeLockTimeout()
}

// setupNodeLockTimeout configures the node lock timeout from the environment.
func setupNodeLockTimeout() {
	nodelock := os.Getenv("HAMI_NODELOCK_EXPIRE")
	if nodelock != "" {
		d, err := time.ParseDuration(nodelock)
		if err != nil {
			klog.ErrorS(err, "Failed to parse HAMI_NODELOCK_EXPIRE, using default", "duration", NodeLockTimeout)
		} else if d <= 0 {
			// A lock older than a non-positive timeout is always expired, so every lock could be taken over at once.
			klog.ErrorS(nil, "HAMI_NODELOCK_EXPIRE must be positive, using default", "value", nodelock, "duration", NodeLockTimeout)
		} else {
			NodeLockTimeout = d
			klog.InfoS("Node lock expiration time set from environment variable", "duration", d)
		}
	}
}

func SetNodeLock(nodeName string, lockname string, pods *corev1.Pod) error {
	if pods == nil {
		return fmt.Errorf("cannot set node lock: pod is nil")
	}
	// Acquire per-node lock instead of global lock
	nodeLock := nodeLocks.getLock(nodeName)
	nodeLock.Lock()
	defer nodeLock.Unlock()

	return setNodeLockLocked(nodeName, lockname, pods)
}

func setNodeLockLocked(nodeName string, lockname string, pods *corev1.Pod) error {
	ctx := context.Background()
	node, err := client.GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, ok := node.Annotations[NodeLockKey]; ok {
		return fmt.Errorf("node %s is locked: %w", nodeName, ErrNodeLockContention)
	}
	lockOwner := NodeLockSep + GeneratePodNamespaceName(pods, NodeLockSep)
	err = retry.OnError(DefaultStrategy, func(err error) bool {
		return !IsNodeLockContention(err)
	}, func() error {
		node, err = client.GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to get node when retry to patch", "node", nodeName)
			return err
		}
		lockStr, ok := node.Annotations[NodeLockKey]
		if ok && strings.Contains(lockStr, NodeLockSep) && strings.HasSuffix(lockStr, lockOwner) {
			return nil
		}
		if ok {
			return fmt.Errorf("node %s is locked: %w", nodeName, ErrNodeLockContention)
		}
		patchData := fmt.Sprintf(`{"metadata":{"annotations":{"%s":"%s"},"resourceVersion":"%s"}}`, NodeLockKey, GenerateNodeLockKeyByPod(pods), node.ResourceVersion)
		_, err = client.GetClient().CoreV1().Nodes().Patch(ctx, nodeName, types.MergePatchType, []byte(patchData), metav1.PatchOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to patch node when retry to patch", "node", nodeName)
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to set node lock (node=%s, retry strategy=%+v): %w", nodeName, DefaultStrategy, err)
	}

	klog.InfoS("Node lock set", "node", nodeName, "podName", pods.Name)
	return nil
}

func ReleaseNodeLock(nodeName string, lockname string, pod *corev1.Pod, skipNodeLockOwnerCheck bool) error {
	if pod == nil {
		return fmt.Errorf("cannot release node lock: pod is nil")
	}
	// Acquire per-node lock instead of global lock
	nodeLock := nodeLocks.getLock(nodeName)
	nodeLock.Lock()
	defer nodeLock.Unlock()

	return releaseNodeLockLocked(nodeName, lockname, pod, skipNodeLockOwnerCheck, nil)
}

func releaseNodeLockLocked(nodeName string, lockname string, pod *corev1.Pod, skipNodeLockOwnerCheck bool, expectedLock *string) error {
	ctx := context.Background()
	node, err := client.GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}

	lockStr, ok := node.Annotations[NodeLockKey]
	if !ok {
		return nil
	}
	if expectedLock != nil && lockStr != *expectedLock {
		return fmt.Errorf("node %s lock changed during recovery: %w", nodeName, ErrNodeLockContention)
	}
	lockOwner := NodeLockSep + GeneratePodNamespaceName(pod, NodeLockSep)
	// Keep backward compatibility with the legacy format, which is simply a timestamp
	if !skipNodeLockOwnerCheck && strings.Contains(lockStr, NodeLockSep) && !strings.HasSuffix(lockStr, lockOwner) {
		klog.InfoS("NodeLock is not set by this pod", NodeLockKey, lockStr, "podName", pod.Name, "podNamespace", pod.Namespace)
		return nil
	}

	released := false
	err = retry.OnError(DefaultStrategy, func(err error) bool {
		return !IsNodeLockContention(err)
	}, func() error {
		node, err = client.GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to get node when retry to patch", "node", nodeName)
			return err
		}
		currentLock, ok := node.Annotations[NodeLockKey]
		if !ok {
			return nil
		}
		if expectedLock != nil && currentLock != *expectedLock {
			return fmt.Errorf("node %s lock changed during recovery: %w", nodeName, ErrNodeLockContention)
		}
		if skipNodeLockOwnerCheck || !strings.Contains(currentLock, NodeLockSep) {
			if currentLock != lockStr {
				return nil
			}
		} else if !strings.HasSuffix(currentLock, lockOwner) {
			return nil
		}
		patchData := fmt.Sprintf(`{"metadata":{"annotations":{"%s":null},"resourceVersion":"%s"}}`, NodeLockKey, node.ResourceVersion)
		_, err = client.GetClient().CoreV1().Nodes().Patch(ctx, nodeName, types.MergePatchType, []byte(patchData), metav1.PatchOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to patch node when retry to patch", "node", nodeName)
			return err
		}
		released = true
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to release node lock (node=%s, retry strategy=%+v): %w", nodeName, DefaultStrategy, err)
	}

	if released {
		klog.InfoS("Node lock released", "node", nodeName, "podName", pod.Name)
	}
	return nil
}

// Mirror util.DeviceBindPhase and util.DeviceBindAllocating, which this package
// cannot import without a cycle.
const (
	deviceBindPhaseAnnotation = "hami.io/bind-phase"
	deviceBindAllocating      = "allocating"
)

// lockHolder returns the pod named by a node lock, or nil when that pod can no
// longer be handed an allocation on the node: it is gone, it has moved past
// Pending, or it is bound to another node. A pod the kubelet rejects before
// Allocate ends up Failed and keeps its object, so nothing else releases the
// lock it took in Bind.
func lockHolder(ctx context.Context, nodeName, ns, name string) (*corev1.Pod, error) {
	pod, err := client.GetClient().CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if pod.Status.Phase != "" && pod.Status.Phase != corev1.PodPending {
		return nil, nil
	}
	// Bind takes the lock before it sets the node, so an empty node name says nothing.
	if pod.Spec.NodeName != "" && pod.Spec.NodeName != nodeName {
		return nil, nil
	}
	return pod, nil
}

// podAwaitingAllocation reports whether the pod named by an expired node lock
// is still pending and marked allocating, which is the window in which the
// device plugin reads that lock to find out which pod its Allocate belongs to.
// Besides a pod that lockHolder rules out, a pod that has finished allocating
// (one that stays Pending on an image pull after its lock release failed) can
// no longer be handed an allocation, so its lock is free to take.
//
// The lock records only a namespace and a name, so a later pod can carry the
// same one, as a StatefulSet replacement does. A pod created after the lock was
// taken cannot be the pod the lock was taken for, and holding the node for it
// would keep the node locked for as long as it stays pending, so only a pod
// that already existed counts as the holder.
func podAwaitingAllocation(ctx context.Context, nodeName, ns, name string, lockTime time.Time) (bool, error) {
	if ns == "" || name == "" {
		return false, nil
	}
	pod, err := lockHolder(ctx, nodeName, ns, name)
	if err != nil || pod == nil {
		return false, err
	}
	if pod.CreationTimestamp.After(lockTime) {
		return false, nil
	}
	return pod.Status.Phase == corev1.PodPending &&
		pod.Annotations[deviceBindPhaseAnnotation] == deviceBindAllocating, nil
}

func LockNode(nodeName string, lockname string, pods *corev1.Pod) error {
	if pods == nil {
		return fmt.Errorf("cannot lock node: pod is nil")
	}
	if beforeLockNodeMutexHook != nil {
		beforeLockNodeMutexHook(nodeName, pods)
	}
	// Acquire per-node lock instead of global lock
	nodeLock := nodeLocks.getLock(nodeName)
	nodeLock.Lock()
	defer nodeLock.Unlock()

	ctx := context.Background()
	node, err := client.GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if _, ok := node.Annotations[NodeLockKey]; !ok {
		return setNodeLockLocked(nodeName, lockname, pods)
	}
	lockTime, ns, previousPodName, err := ParseNodeLock(node.Annotations[NodeLockKey])
	if err != nil {
		return err
	}

	var skipOwnerCheck = false
	if time.Since(lockTime) > NodeLockTimeout {
		klog.InfoS("Node lock expired", "node", nodeName, "lockTime", lockTime, "timeout", NodeLockTimeout)
		// The holder may still be waiting for its Allocate. The kubelet passes
		// no pod identity to a device plugin, so the plugin reads this lock to
		// learn which pod it is serving; handing the lock to another pod while
		// the holder waits makes the holder read that other pod's allocation
		// (issue #3096). Leave the lock alone until the holder is past the
		// point of being allocated. Only another pod's allocation can be
		// crossed with this one, so a pod reclaiming its own expired lock
		// still re-stamps it below and keeps its place.
		if ns != pods.Namespace || previousPodName != pods.Name {
			waiting, err := podAwaitingAllocation(ctx, nodeName, ns, previousPodName, lockTime)
			if err != nil {
				return err
			}
			if waiting {
				return fmt.Errorf("node %s lock expired while %s/%s still waits to be allocated: %w", nodeName, ns, previousPodName, ErrNodeLockContention)
			}
		}
		skipOwnerCheck = true
	} else if ns == pods.Namespace && previousPodName == pods.Name {
		// The lock is already held by this exact pod. lockAllDevices calls
		// LockNode once per device vendor a pod requests resources from, so
		// a pod requesting resources from two or more vendors (e.g. both
		// nvidia.com/gpu and cambricon.com/vmlu) would otherwise contend
		// with its own still-valid lock on the second call and never
		// become schedulable. Treat this as already acquired.
		klog.V(4).InfoS("Node lock already held by this pod, treating as acquired", "node", nodeName, "podName", pods.Name)
		return nil
	} else if ns != "" && previousPodName != "" {
		// Check dangling nodeLock
		holder, err := lockHolder(ctx, nodeName, ns, previousPodName)
		if err != nil {
			klog.ErrorS(err, "Failed to get pod of NodeLock", "podName", previousPodName, "namespace", ns)
			return err
		}
		if holder == nil {
			klog.InfoS("Previous pod of NodeLock is gone or past allocation, releasing lock", "podName", previousPodName, "namespace", ns, "nodeLock", node.Annotations[NodeLockKey])
			skipOwnerCheck = true
		}
	}

	if skipOwnerCheck {
		inspectedLock := node.Annotations[NodeLockKey]
		err = releaseNodeLockLocked(nodeName, lockname, pods, true, &inspectedLock)
		if err != nil {
			klog.ErrorS(err, "Failed to release node lock", "node", nodeName)
			return err
		}
		return setNodeLockLocked(nodeName, lockname, pods)
	}

	return fmt.Errorf("node %s has been locked within %v: %w", nodeName, NodeLockTimeout, ErrNodeLockContention)
}

func ParseNodeLock(value string) (lockTime time.Time, ns, name string, err error) {
	if !strings.Contains(value, NodeLockSep) {
		lockTime, err = time.Parse(time.RFC3339, value)
		return lockTime, "", "", err
	}
	s := strings.Split(value, NodeLockSep)
	if len(s) != 3 {
		return time.Time{}, "", "", fmt.Errorf("malformed lock annotation: expected 3 parts, got %d from %s", len(s), value)
	}
	lockTime, err = time.Parse(time.RFC3339, s[0])
	return lockTime, s[1], s[2], err
}

func GenerateNodeLockKeyByPod(pod *corev1.Pod) string {
	// Nanoseconds keep a lock taken in the same second as its pod's creation
	// ordered after it. ParseNodeLock reads both spellings.
	now := time.Now().Format(time.RFC3339Nano)
	if pod == nil {
		return now
	}
	return fmt.Sprintf("%s%s%s", now, NodeLockSep, GeneratePodNamespaceName(pod, NodeLockSep))
}

func GeneratePodNamespaceName(pod *corev1.Pod, sep string) string {
	if pod == nil {
		return ""
	}
	return fmt.Sprintf("%s%s%s", pod.Namespace, sep, pod.Name)
}
