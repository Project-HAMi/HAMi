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

package util

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
)

var (
	HandshakeAnnos map[string]string
)

func init() {
	HandshakeAnnos = make(map[string]string)
}

func GetNode(nodename string) (*corev1.Node, error) {
	return GetNodeWithContext(context.Background(), nodename)
}

// GetNodeWithContext allows callers to cancel a node lookup during shutdown.
func GetNodeWithContext(ctx context.Context, nodename string) (*corev1.Node, error) {
	if nodename == "" {
		klog.ErrorS(nil, "Node name is empty")
		return nil, fmt.Errorf("nodename is empty")
	}

	c := client.GetClient()
	if c == nil {
		return nil, fmt.Errorf("kubernetes client is not initialized")
	}

	klog.V(5).InfoS("Fetching node", "nodeName", nodename)
	n, err := c.CoreV1().Nodes().Get(ctx, nodename, metav1.GetOptions{})
	if err != nil {
		switch {
		case apierrors.IsNotFound(err):
			klog.ErrorS(err, "Node not found", "nodeName", nodename)
			return nil, fmt.Errorf("node %s not found: %w", nodename, err)
		case apierrors.IsUnauthorized(err):
			klog.ErrorS(err, "Unauthorized to access node", "nodeName", nodename)
			return nil, fmt.Errorf("unauthorized to access node %s: %w", nodename, err)
		default:
			klog.ErrorS(err, "Failed to get node", "nodeName", nodename)
			return nil, fmt.Errorf("failed to get node %s: %w", nodename, err)
		}
	}

	klog.V(5).InfoS("Successfully fetched node", "nodeName", nodename)
	return n, nil
}

// GetPendingPod returns the pod the node lock names. The kubelet never tells a
// device plugin which pod an Allocate is for, so the lock is the only record of
// it the scheduler leaves behind. There is deliberately no fallback to matching
// pending pods by their own hami.io/ annotations: writing those needs no rbac
// beyond creating the pod, and when the lock is missing the nearest annotated
// pod is not the pod being allocated, so that path served one pod's devices to
// another (issue #3076).
//
// The lock records only a namespace and a name, so the pod it resolves to is
// checked against what the scheduler leaves on the pod it locks for: bound to
// this node, assigned here by the scheduler, and still allocating. A pod
// failing any of these is not the pod this Allocate is for, and serving it
// would hand its allocation, and mark its bind phase, from the wrong node.
//
// The pod is not compared with the time the lock was taken. A pod recreated
// under the same name, as a StatefulSet replacement is, finds the lock its
// predecessor left and keeps it without a new timestamp, and the lock time
// comes from the scheduler's clock while the creation time comes from the API
// server's. Either way the pod being allocated would be refused.
func GetPendingPod(ctx context.Context, node string) (*corev1.Pod, error) {
	pod, err := GetAllocatePodByNode(ctx, node)
	if err != nil {
		return nil, err
	}
	if pod == nil {
		return nil, fmt.Errorf("no node lock naming a pending pod on node %s", node)
	}
	if err := checkPendingPod(pod, node); err != nil {
		return nil, err
	}
	return pod, nil
}

// checkPendingPod rejects a pod the node lock names that cannot be the pod
// the scheduler locked the node for.
func checkPendingPod(pod *corev1.Pod, node string) error {
	if pod.Spec.NodeName != node {
		return fmt.Errorf("node lock on %s names pod %s/%s, which is bound to node %q",
			node, pod.Namespace, pod.Name, pod.Spec.NodeName)
	}
	if assigned := pod.Annotations[AssignedNodeAnnotations]; assigned != node {
		return fmt.Errorf("node lock on %s names pod %s/%s, which the scheduler assigned to node %q",
			node, pod.Namespace, pod.Name, assigned)
	}
	if phase := pod.Annotations[DeviceBindPhase]; phase != DeviceBindAllocating {
		return fmt.Errorf("node lock on %s names pod %s/%s, whose bind phase is %q, not %q",
			node, pod.Namespace, pod.Name, phase, DeviceBindAllocating)
	}
	return nil
}

func GetAllocatePodByNode(ctx context.Context, nodeName string) (*corev1.Pod, error) {
	node, err := client.GetClient().CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if value, ok := node.Annotations[nodelock.NodeLockKey]; ok {
		klog.V(2).Infof("node annotation key is %s, value is %s ", nodelock.NodeLockKey, value)
		_, ns, name, err := nodelock.ParseNodeLock(value)
		if err != nil {
			return nil, err
		}
		if ns == "" || name == "" {
			return nil, nil
		}
		return client.GetClient().CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	}
	return nil, nil
}

func PatchNodeAnnotations(node *corev1.Node, annotations map[string]string) error {
	return PatchNodeAnnotationsWithContext(context.Background(), node, annotations)
}

// PatchNodeAnnotationsWithContext allows callers to cancel registration on shutdown.
func PatchNodeAnnotationsWithContext(ctx context.Context, node *corev1.Node, annotations map[string]string) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	c := client.GetClient()
	if c == nil {
		return fmt.Errorf("kubernetes client is not initialized")
	}
	type patchMetadata struct {
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	type patchNode struct {
		Metadata patchMetadata `json:"metadata"`
	}

	p := patchNode{}
	p.Metadata.Annotations = annotations

	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = c.CoreV1().Nodes().
		Patch(ctx, node.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.Infoln("annotations=", annotations)
		klog.Infof("patch node %v failed, %v", node.Name, err)
	}
	return err
}

func PatchNodeStatusCapacity(node *corev1.Node, resources corev1.ResourceList) error {
	return PatchNodeStatusCapacityWithContext(context.Background(), node, resources)
}

// PatchNodeStatusCapacityWithContext patches capacity and allocatable resources using ctx.
func PatchNodeStatusCapacityWithContext(ctx context.Context, node *corev1.Node, resources corev1.ResourceList) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	if len(resources) == 0 {
		return nil
	}
	c := client.GetClient()
	if c == nil {
		return fmt.Errorf("kubernetes client is not initialized")
	}

	type patchStatusDetails struct {
		Capacity    corev1.ResourceList `json:"capacity,omitempty"`
		Allocatable corev1.ResourceList `json:"allocatable,omitempty"`
	}
	type patchStatusNode struct {
		Status patchStatusDetails `json:"status"`
	}

	p := patchStatusNode{
		Status: patchStatusDetails{
			Capacity:    resources,
			Allocatable: resources,
		},
	}

	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = c.CoreV1().Nodes().
		Patch(ctx, node.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{}, "status")
	if err != nil {
		klog.Infoln("resources=", resources)
		klog.Infof("patch node status capacity %v failed, %v", node.Name, err)
	}
	return err
}

func AllNonSidecarInitContainersSucceeded(pod *corev1.Pod) bool {
	if len(pod.Spec.InitContainers) == 0 {
		return false
	}
	statusByName := make(map[string]corev1.ContainerStatus, len(pod.Status.InitContainerStatuses))
	for _, s := range pod.Status.InitContainerStatuses {
		statusByName[s.Name] = s
	}
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		if IsSidecarContainer(c) {
			continue
		}
		s, ok := statusByName[c.Name]
		if !ok || s.State.Terminated == nil || s.State.Terminated.ExitCode != 0 {
			return false
		}
	}
	return true
}

func PatchPodAnnotations(pod *corev1.Pod, annotations map[string]string) error {
	return PatchPodAnnotationsAndDelete(pod, annotations)
}

// PatchPodAnnotationsAndDelete patches pod annotations with a JSON merge patch,
// removing any keys listed in deleteKeys by encoding them as null. Keys present
// in annotations take precedence over deleteKeys.
func PatchPodAnnotationsAndDelete(pod *corev1.Pod, annotations map[string]string, deleteKeys ...string) error {
	_, err := PatchPodAnnotationsAndGet(pod, annotations, deleteKeys...)
	return err
}

// PatchPodAnnotationsAndGet applies the same patch as PatchPodAnnotationsAndDelete
// and returns the pod as it was when the API server applied the patch.
func PatchPodAnnotationsAndGet(pod *corev1.Pod, annotations map[string]string, deleteKeys ...string) (*corev1.Pod, error) {
	if pod == nil {
		return nil, fmt.Errorf("pod is nil")
	}
	type patchMetadata struct {
		// UID makes the patch conditional on the object's identity. A merge
		// patch is addressed by name, so without it a patch computed for one
		// pod can land on a different pod that later took the same name.
		// Kubernetes rejects an update that changes the UID, so a mismatch
		// fails the request instead of writing to the wrong object.
		UID         k8stypes.UID       `json:"uid,omitempty"`
		Annotations map[string]*string `json:"annotations,omitempty"`
		Labels      map[string]*string `json:"labels,omitempty"`
	}
	type patchPod struct {
		Metadata patchMetadata `json:"metadata"`
	}

	p := patchPod{}
	p.Metadata.UID = pod.UID
	if len(annotations) > 0 || len(deleteKeys) > 0 {
		patchAnnos := make(map[string]*string, len(annotations))
		for k, v := range annotations {
			patchAnnos[k] = &v
		}
		for _, k := range deleteKeys {
			if _, exists := annotations[k]; !exists {
				patchAnnos[k] = nil
			}
		}
		p.Metadata.Annotations = patchAnnos
	}
	if v, ok := annotations[AssignedNodeAnnotations]; ok && v != "" {
		// A node name may be longer than a label value can be, and the API
		// server would then refuse the whole patch. Such a pod names its node
		// in the annotation only, and loses a label naming an earlier node.
		var label *string
		if len(content.IsLabelValue(v)) == 0 {
			label = &v
		}
		p.Metadata.Labels = map[string]*string{AssignedNodeAnnotations: label}
	}

	bytes, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	klog.V(5).Infof("patch pod %s/%s annotation content is %s", pod.Namespace, pod.Name, string(bytes))
	updated, err := client.GetClient().CoreV1().Pods(pod.Namespace).
		Patch(context.Background(), pod.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.Infof("patch pod %v failed, %v", pod.Name, err)
	}
	return updated, err
}

func PatchPodLabels(namespace, name string, labels map[string]string) error {
	type patchMetadata struct {
		Labels map[string]string `json:"labels,omitempty"`
	}
	type patchPod struct {
		Metadata patchMetadata `json:"metadata"`
	}

	p := patchPod{
		Metadata: patchMetadata{
			Labels: labels,
		},
	}

	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}
	klog.V(5).InfoS("Patching pod labels", "namespace", namespace, "name", name, "labels", labels)
	_, err = client.GetClient().CoreV1().Pods(namespace).
		Patch(context.Background(), name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.ErrorS(err, "Failed to patch pod labels", "namespace", namespace, "name", name)
	}
	return err
}

// PatchNodeLabels merges the given labels onto the node. An empty string value
// is a deliberate label (for example hami.io/lupine-server with the chart
// default port), not an omit.
func PatchNodeLabels(node *corev1.Node, labels map[string]string) error {
	return PatchNodeLabelsWithContext(context.Background(), node, labels)
}

// PatchNodeLabelsWithContext allows callers to cancel a label patch on shutdown.
func PatchNodeLabelsWithContext(ctx context.Context, node *corev1.Node, labels map[string]string) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	c := client.GetClient()
	if c == nil {
		return fmt.Errorf("kubernetes client is not initialized")
	}
	type patchMetadata struct {
		Labels map[string]string `json:"labels,omitempty"`
	}
	type patchNode struct {
		Metadata patchMetadata `json:"metadata"`
	}

	bytes, err := json.Marshal(patchNode{Metadata: patchMetadata{Labels: labels}})
	if err != nil {
		return err
	}
	_, err = c.CoreV1().Nodes().
		Patch(ctx, node.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.InfoS("patch node labels failed", "node", node.Name, "labels", labels, "err", err)
	}
	return err
}

// RemoveNodeLabels deletes the named labels from the node via a merge patch.
func RemoveNodeLabels(node *corev1.Node, labelKeys ...string) error {
	return RemoveNodeLabelsWithContext(context.Background(), node, labelKeys...)
}

// RemoveNodeLabelsWithContext allows callers to cancel a label removal on shutdown.
func RemoveNodeLabelsWithContext(ctx context.Context, node *corev1.Node, labelKeys ...string) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	labels := make(map[string]any, len(labelKeys))
	for _, key := range labelKeys {
		labels[key] = nil
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"labels": labels,
		},
	}
	bytes, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	c := client.GetClient()
	if c == nil {
		return fmt.Errorf("kubernetes client is not initialized")
	}
	_, err = c.CoreV1().Nodes().
		Patch(ctx, node.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.InfoS("remove node labels failed", "node", node.Name, "labelKeys", labelKeys, "err", err)
	}
	return err
}

func InitKlogFlags() *flag.FlagSet {
	// Init log flags
	flagset := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(flagset)

	return flagset
}

func MarkAnnotationsToDelete(devType string, nn string) error {
	n, err := GetNode(nn)
	if err != nil {
		klog.Errorln("get node failed", err.Error())
		return err
	}
	return RemoveNodeAnnotation(n, devType)
}

func RemoveNodeAnnotation(node *corev1.Node, annotationKeys ...string) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	annos := make(map[string]any, len(annotationKeys))
	for _, key := range annotationKeys {
		annos[key] = nil
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"annotations": annos,
		},
	}
	bytes, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	c := client.GetClient()
	if c == nil {
		return fmt.Errorf("kubernetes client is not initialized")
	}
	_, err = c.CoreV1().Nodes().
		Patch(context.Background(), node.Name, k8stypes.MergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.Infoln("remove annotation failed for node", node.Name, "annotationKeys", annotationKeys)
	}
	return err
}

// IsValidGPUSchedulerPolicy reports whether policy names GPU scheduling
// policies HAMi recognizes. The value is read as a comma-separated ordered
// list, the same way PolicyContains and the sort-key chain read it, so
// "binpack,numa" and "mutex,topology-aware" are both accepted. An empty or
// blank value is not.
func IsValidGPUSchedulerPolicy(policy string) bool {
	if strings.TrimSpace(policy) == "" {
		return false
	}
	for p := range strings.SplitSeq(policy, ",") {
		switch SchedulerPolicyName(strings.TrimSpace(p)) {
		case GPUSchedulerPolicyBinpack, GPUSchedulerPolicySpread, GPUSchedulerPolicyNuma,
			GPUSchedulerPolicyMutex, GPUSchedulerPolicyTopology:
		default:
			return false
		}
	}
	return true
}

// normalizeSchedulerPolicy trims every comma-separated token so consumers
// that compare whole strings or split without trimming see canonical values.
func normalizeSchedulerPolicy(policy string) string {
	parts := strings.Split(policy, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return strings.Join(parts, ",")
}

// IsValidNodeSchedulerPolicy reports whether policy names a supported node
// sort key, optionally combined with the superpod filter. Binpack and spread
// are mutually exclusive because only the first sort key is applied.
func IsValidNodeSchedulerPolicy(policy string) bool {
	if strings.TrimSpace(policy) == "" {
		return false
	}
	hasBinpack, hasSpread := false, false
	for p := range strings.SplitSeq(policy, ",") {
		switch SchedulerPolicyName(strings.TrimSpace(p)) {
		case NodeSchedulerPolicyBinpack:
			hasBinpack = true
		case NodeSchedulerPolicySpread:
			hasSpread = true
		case NodeSchedulerPolicySuperpod:
		default:
			return false
		}
	}
	return !hasBinpack || !hasSpread
}

// SchedulerPolicyAnnotationError reports a scheduler-policy annotation HAMi
// does not recognize. A missing annotation is not an error: the configured
// default applies. GetGPUSchedulerPolicyByPod and resolveNodeSchedulerPolicy
// already ignore a bad value at schedule time, so this is the admission-time
// signal that turns the same typo into a kubectl apply failure.
func SchedulerPolicyAnnotationError(pod *corev1.Pod) error {
	if pod == nil || pod.Annotations == nil {
		return nil
	}
	if value, ok := pod.Annotations[GPUSchedulerPolicyAnnotationKey]; ok && !IsValidGPUSchedulerPolicy(value) {
		return fmt.Errorf("invalid %s annotation %q: expected binpack, spread, numa, mutex, topology-aware, or a comma-separated chain of them",
			GPUSchedulerPolicyAnnotationKey, value)
	}
	if value, ok := pod.Annotations[NodeSchedulerPolicyAnnotationKey]; ok && !IsValidNodeSchedulerPolicy(value) {
		return fmt.Errorf("invalid %s annotation %q: expected binpack or spread, optionally combined with superpod (binpack and spread cannot be combined)",
			NodeSchedulerPolicyAnnotationKey, value)
	}
	return nil
}

// GetGPUSchedulerPolicyByPod returns the GPU scheduling policy to apply to
// task, preferring its GPUSchedulerPolicyAnnotationKey annotation over
// defaultPolicy. An annotation that does not name a known policy is ignored
// with a warning, so defaultPolicy stands.
func GetGPUSchedulerPolicyByPod(defaultPolicy string, task *corev1.Pod) string {
	// Startup validation of --gpu-scheduler-policy accepts padded tokens, so
	// a padded cluster default reaches DeviceUsageList.Less the same way a
	// padded annotation would.
	userGPUPolicy := normalizeSchedulerPolicy(defaultPolicy)
	if task != nil && task.Annotations != nil {
		if value, ok := task.Annotations[GPUSchedulerPolicyAnnotationKey]; ok {
			if IsValidGPUSchedulerPolicy(value) {
				// The validator trims each token, but DeviceUsageList.Less
				// compares the whole string and its chain dispatch splits on
				// commas, so store the canonical form. An accepted padded
				// value would otherwise silently sort as the spread default.
				userGPUPolicy = normalizeSchedulerPolicy(value)
			} else {
				klog.Warningf("ignoring unrecognized %s=%q on pod %s/%s, using configured policy %q",
					GPUSchedulerPolicyAnnotationKey, value, task.Namespace, task.Name, userGPUPolicy)
			}
		}
	}
	return userGPUPolicy
}

// PolicyContains reports whether policy names name, treating policy as a
// comma-separated ordered list (e.g. "binpack,numa"). A single value with no
// comma is compared directly, so existing single-policy callers are unaffected.
func PolicyContains(policy string, name SchedulerPolicyName) bool {
	target := name.String()
	for p := range strings.SplitSeq(policy, ",") {
		if strings.TrimSpace(p) == target {
			return true
		}
	}
	return false
}

func IsPodInTerminatedState(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	return pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}

func IsPodTerminating(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	return pod.DeletionTimestamp != nil
}

func IsSidecarContainer(c *corev1.Container) bool {
	return c != nil && c.RestartPolicy != nil &&
		*c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// EmitNodeWarningEvent emits a Warning event on the given Node with deduplication.
func EmitNodeWarningEvent(node *corev1.Node, reason, message string, dedupWindow time.Duration) {
	EmitNodeWarningEventWithContext(context.Background(), node, reason, message, dedupWindow)
}

// EmitNodeWarningEventWithContext emits a deduplicated warning until ctx is canceled.
func EmitNodeWarningEventWithContext(ctx context.Context, node *corev1.Node, reason, message string, dedupWindow time.Duration) {
	c := client.GetClient()
	if c == nil {
		klog.Warningf("cannot emit node event for %s: Kubernetes client not initialized", node.Name)
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	fieldSel := fmt.Sprintf(
		"involvedObject.kind=Node,involvedObject.name=%s,involvedObject.uid=%s,reason=%s",
		node.Name, string(node.UID), reason,
	)
	existing, err := c.CoreV1().Events(corev1.NamespaceDefault).List(ctx, metav1.ListOptions{
		FieldSelector: fieldSel,
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		klog.Warningf("failed to list events for node %s: %v; will attempt create", node.Name, err)
	}

	now := metav1.Now()

	if err == nil && len(existing.Items) > 0 {
		// Client-side filter: the field selector is a server-side optimization; re-check
		// here so the function is correct even against fake clients or non-compliant servers.
		var latest *corev1.Event
		for i := range existing.Items {
			ev := &existing.Items[i]
			if ev.InvolvedObject.UID != node.UID || ev.Reason != reason {
				continue
			}
			if latest == nil || ev.LastTimestamp.After(latest.LastTimestamp.Time) {
				latest = ev
			}
		}
		if latest != nil && now.Sub(latest.LastTimestamp.Time) <= dedupWindow {
			latest.Count++
			latest.LastTimestamp = now
			latest.Message = message
			if _, err := c.CoreV1().Events(corev1.NamespaceDefault).Update(ctx, latest, metav1.UpdateOptions{}); err != nil {
				klog.Warningf("failed to update node event for %s: %v", node.Name, err)
			}
			return
		}
	}

	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: node.Name + "-",
			Namespace:    corev1.NamespaceDefault,
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: "v1",
			Kind:       "Node",
			Name:       node.Name,
			UID:        node.UID,
		},
		Reason:         reason,
		Message:        message,
		Type:           corev1.EventTypeWarning,
		Count:          1,
		FirstTimestamp: now,
		LastTimestamp:  now,
		Source:         corev1.EventSource{Component: "hami-device-plugin"},
	}
	if _, err := c.CoreV1().Events(corev1.NamespaceDefault).Create(ctx, event, metav1.CreateOptions{}); err != nil {
		klog.Warningf("failed to create node event for %s: %v", node.Name, err)
	}
}

func IsPodGroupMember(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.Labels[PodGroupLabel] != "" {
		return true
	}
	if sg := pod.Spec.SchedulingGroup; sg != nil && sg.PodGroupName != nil && *sg.PodGroupName != "" {
		return true
	}
	return false
}
