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
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/device/awsneuron"
	"github.com/Project-HAMi/HAMi/pkg/device/cambricon"
	"github.com/Project-HAMi/HAMi/pkg/device/enflame"
	"github.com/Project-HAMi/HAMi/pkg/device/googletpu"
	"github.com/Project-HAMi/HAMi/pkg/device/kunlun"
	"github.com/Project-HAMi/HAMi/pkg/device/metax"
	"github.com/Project-HAMi/HAMi/pkg/device/mthreads"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/tracing"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

const template = "Processing admission hook for pod %v/%v, UID: %v"

type webhook struct {
	decoder admission.Decoder
}

func NewWebHook() (*admission.Webhook, error) {
	logf.SetLogger(klog.NewKlogr())
	schema := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(schema); err != nil {
		return nil, err
	}
	decoder := admission.NewDecoder(schema)
	wh := &admission.Webhook{Handler: &webhook{decoder: decoder}}
	wh.WithContextFunc = tracing.ExtractRequest
	return wh, nil
}

func (h *webhook) Handle(ctx context.Context, req admission.Request) admission.Response {
	start := time.Now()
	pod := &corev1.Pod{}
	err := h.decoder.Decode(req, pod)
	if err != nil {
		klog.Errorf("Failed to decode request: %v", err)
		return admission.Errored(http.StatusBadRequest, err)
	}
	if req.Operation == admissionv1.Update {
		return h.handleUpdate(ctx, req, pod)
	}
	if len(pod.Spec.Containers) == 0 {
		klog.Warningf(template+" - Denying admission as pod has no containers", pod.Namespace, pod.Name, pod.UID)
		return admission.Denied("pod has no containers")
	}
	// This must come before the different-scheduler case below: that path
	// returns without validating anything, and a pod taking it keeps whatever
	// allocation annotations it was created with. The device plugin hands out
	// devices from exactly those annotations, so a pod naming its own GPU and
	// memory would be served them, outside the scheduler's accounting.
	if annotation, found := schedulerOwnedAnnotation(pod); found {
		klog.Warningf(template+" - Denying admission as pod presets %s", pod.Namespace, pod.Name, pod.UID, annotation)
		return admission.Denied(fmt.Sprintf("annotation %s is written by the scheduler and cannot be set when creating a pod", annotation))
	}
	if usesOtherScheduler(pod) {
		klog.V(3).Infof(template+" - Pod already has different scheduler assigned", req.Namespace, req.Name, req.UID)
		return admission.Allowed("pod already has different scheduler assigned")
	}
	// Reject invalid numa-alignment values at admission, so a typo surfaces
	// to the user instead of only appearing in a device-plugin log later.
	if _, err := util.GetNumaAlignmentModeByPod(pod); err != nil {
		klog.Warningf(template+" - Denying admission: %v", pod.Namespace, pod.Name, pod.UID, err)
		return admission.Denied(err.Error())
	}
	if remotegpu.PodRequestsRemoteGPU(pod) {
		if err := remotegpu.ValidateLupineServerSelector(pod); err != nil {
			klog.Warningf(template+" - Denying admission: %v", pod.Namespace, pod.Name, pod.UID, err)
			return admission.Denied(err.Error())
		}
	}
	klog.V(5).Infof(template, pod.Namespace, pod.Name, pod.UID)
	privilegedName, hasPrivileged := privilegedContainerName(pod)
	hasResource := false
	// isolated is set when the pod asks for a device whose limits HAMi or its
	// vendor enforces inside the container. Only those pods may not be
	// privileged. GKE needs privileged TPU pods before 1.28.
	isolated := false
	// usesDevice is set when a container asks a backend for at least one device.
	// A resource listed with a zero count still routes the pod here, but it
	// allocates nothing, so it must not trigger the checks below that protect
	// an allocation.
	usesDevice := false

	// 1. Process InitContainers
	for idx := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[idx]
		for _, val := range device.GetDevices() {
			found, err := val.MutateAdmission(c, pod)
			if err != nil {
				klog.Errorf("validating pod failed:%s", err.Error())
				return admission.Denied(err.Error())
			}
			hasResource = hasResource || found
			used := found && containerUsesDevice(val, c)
			usesDevice = usesDevice || used
			isolated = isolated || used && val.CommonWord() != googletpu.GoogleTPUCommonWord
		}
	}

	// 2. Process Regular Containers (Keep your existing loop here)
	for idx := range pod.Spec.Containers {
		c := &pod.Spec.Containers[idx]
		for _, val := range device.GetDevices() {
			found, err := val.MutateAdmission(c, pod)
			if err != nil {
				klog.Errorf("validating pod failed:%s", err.Error())
				return admission.Denied(err.Error())
			}
			hasResource = hasResource || found
			used := found && containerUsesDevice(val, c)
			usesDevice = usesDevice || used
			isolated = isolated || used && val.CommonWord() != googletpu.GoogleTPUCommonWord
		}
	}
	// Delivery must precede GPU-using init containers. Reorder only after all
	// mutations, when no pointers into the init-container slice remain live.
	remotegpu.FinalizeAdmission(pod)
	span := trace.SpanFromContext(ctx)
	if hasResource {
		ctx, span = startAdmissionSpan(ctx, start, req.Namespace, pod)
		defer span.End()
	}
	// Validate device-scoring weights for HAMi workloads so malformed input is
	// reported before scheduling. The scheduler retains the same validation as
	// a defense-in-depth check.
	if hasResource {
		if _, err := util.GetDeviceScoringWeightsByPod(pod); err != nil {
			klog.Warningf(template+" - Denying admission: %v", pod.Namespace, pod.Name, pod.UID, err)
			tracing.SetError(span, err.Error())
			return admission.Denied(err.Error())
		}
		// The scheduler ignores an unrecognized scheduler-policy value and
		// keeps the configured default, so a typo only shows up as
		// unexpected packing (#2767). Deny it here instead.
		if err := util.SchedulerPolicyAnnotationError(pod); err != nil {
			klog.Warningf(template+" - Denying admission: %v", pod.Namespace, pod.Name, pod.UID, err)
			tracing.SetError(span, err.Error())
			return admission.Denied(err.Error())
		}
	}
	if hasPrivileged && isolated {
		klog.Warningf(template+" - Denying admission as container %s is privileged", pod.Namespace, pod.Name, pod.UID, privilegedName)
		tracing.SetError(span, fmt.Sprintf("container %s is privileged", privilegedName))
		return admission.Denied(fmt.Sprintf("container %s is privileged", privilegedName))
	}

	if !hasResource {
		klog.V(3).Infof(template+" - Allowing admission: no GPU resource found", pod.Namespace, pod.Name, pod.UID)
		//return admission.Allowed("no resource found")
	} else if len(config.SchedulerName) > 0 {
		pod.Spec.SchedulerName = config.SchedulerName
		if pod.Spec.NodeName != "" && usesDevice {
			klog.Infof(template+" - Pod already has node assigned", pod.Namespace, pod.Name, pod.UID)
			tracing.SetError(span, "pod has node assigned")
			return admission.Denied("pod has node assigned")
		}
	}
	// Known only now that a pod requesting a device names this scheduler. A pod
	// that requests none may use a key as plain as assigned-containers.
	if annotation, found := vendorSchedulerAnnotation(pod); found {
		klog.Warningf(template+" - Denying admission as pod presets %s", pod.Namespace, pod.Name, pod.UID, annotation)
		tracing.SetError(span, "pod presets "+annotation)
		return admission.Denied(fmt.Sprintf("annotation %s is written by the scheduler and cannot be set when creating a pod", annotation))
	}
	if err := fitResourceQuota(pod); err != nil {
		tracing.SetError(span, err.Error())
		return admission.Denied(err.Error())
	}

	if hasResource {
		injectSuperpodAffinity(pod)
	}

	delete(pod.Annotations, tracing.TraceparentAnnotation)
	if hasResource {
		pod.Annotations = tracing.Inject(ctx, pod.Annotations)
	}
	marshaledPod, err := json.Marshal(pod)
	if err != nil {
		klog.Errorf(template+" - Failed to marshal pod, error: %v", pod.Namespace, pod.Name, pod.UID, err)
		tracing.SetError(span, err.Error())
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, marshaledPod)
}

// handleUpdate guards the same annotations on an existing pod. Denying them at
// create closes only half the door: the keys can be patched in afterward by
// anyone holding update on pods, and the device plugin hands out devices from
// whatever they name, so the pod is served memory and cores the scheduler never
// accounted for. An update that leaves those keys alone is not ours to judge
// and passes through as-is, which also keeps the create path's mutation off an
// existing pod, whose schedulerName the API server will not let us change.
func (h *webhook) handleUpdate(ctx context.Context, req admission.Request, pod *corev1.Pod) admission.Response {
	oldPod := &corev1.Pod{}
	if err := h.decoder.DecodeRaw(req.OldObject, oldPod); err != nil {
		klog.Errorf("Failed to decode old object: %v", err)
		return admission.Errored(http.StatusBadRequest, err)
	}
	if (remotegpu.PodRequestsRemoteGPU(oldPod) || remotegpu.PodRequestsRemoteGPU(pod)) && remoteGPUSelectorChanged(oldPod, pod) {
		return admission.Denied(fmt.Sprintf("annotation %s cannot be changed after a pod is created", remotegpu.LupineServerSelectorAnno))
	}
	if remotegpu.PodRequestsRemoteGPU(pod) {
		if err := remotegpu.ValidateLupineServerSelector(pod); err != nil {
			return admission.Denied(err.Error())
		}
	}
	// Container resources cannot change, so the request says whether this is
	// a RemoteGPU pod even when its labels have been edited.
	remoteGPU := remotegpu.PodRequestsRemoteGPU(oldPod) || remotegpu.PodRequestsRemoteGPU(pod)
	// Reconcile finds a RemoteGPU pod's Lupine server through this label, so a
	// pod that drops it has its server deleted while it still runs.
	if remoteGPU && oldPod.Labels[remotegpu.RemoteGPUPodLabel] == "true" && pod.Labels[remotegpu.RemoteGPUPodLabel] != "true" && !canWriteNodes(ctx, req.UserInfo) {
		klog.Warningf(template+" - Denying update as %s removes %s from a RemoteGPU pod", pod.Namespace, pod.Name, pod.UID, req.UserInfo.Username, remotegpu.RemoteGPUPodLabel)
		return admission.Denied(fmt.Sprintf("label %s cannot be removed from a pod requesting %s", remotegpu.RemoteGPUPodLabel, remotegpu.RemoteGPUResourceCount))
	}
	// The skip label decides whether this webhook sees the pod at all.
	// Kubernetes calls the webhook when either object matches its selector,
	// so both changes are seen here. Dropping the label would let annotations
	// that admission never checked through, and adding it would let the pod
	// rewrite its allocation or placed request annotations in later updates
	// the webhook no longer sees. Any pod HAMi places for a device is held to
	// this before its allocation is written, since the annotations come later
	// and the label would already hide them. A RemoteGPU pod is also checked
	// by its own request and label, as its hami.io/remote-gpu label may be gone.
	if skipped, skips := oldPod.Labels[remotegpu.WebhookSkipLabel] == remotegpu.WebhookSkipValue, pod.Labels[remotegpu.WebhookSkipLabel] == remotegpu.WebhookSkipValue; skipped != skips {
		guarded, found := schedulerOwnedAnnotation(pod)
		if !found {
			guarded, found = vendorSchedulerAnnotation(pod)
		}
		if !found && remoteGPU {
			guarded, found = "a request for "+remotegpu.RemoteGPUResourceCount, true
		} else if !found && (oldPod.Labels[remotegpu.RemoteGPUPodLabel] == "true" || pod.Labels[remotegpu.RemoteGPUPodLabel] == "true") {
			guarded, found = "label "+remotegpu.RemoteGPUPodLabel, true
		} else if !found {
			guarded, found = guardedDeviceRequest(oldPod, pod)
		}
		if found && !canWriteNodes(ctx, req.UserInfo) {
			verb := "removed from"
			if skips {
				verb = "added to"
			}
			klog.Warningf(template+" - Denying update as %s changes %s on a pod carrying %s", pod.Namespace, pod.Name, pod.UID, req.UserInfo.Username, remotegpu.WebhookSkipLabel, guarded)
			return admission.Denied(fmt.Sprintf("label %s cannot be %s a pod carrying %s", remotegpu.WebhookSkipLabel, verb, guarded))
		}
	}
	// Backends read the request of a placed pod, one with hami.io/vgpu-node, such
	// as its MPS v3 request or sharing mode.
	// Known gap: an update through pods/status does not reach this webhook and can still change it.
	if key, changed := changedPlacedRequest(oldPod, pod); changed {
		klog.Warningf(template+" - Denying update as %s changes %s on a placed pod", pod.Namespace, pod.Name, pod.UID, req.UserInfo.Username, key)
		return admission.Denied(fmt.Sprintf("%s cannot be changed after %s is set", key, util.AssignedNodeAnnotations))
	}
	annotation, changed := changedSchedulerOwnedAnnotation(oldPod, pod)
	if !changed {
		return admission.Allowed("no scheduler-owned annotation changed")
	}
	// HAMi rewrites these itself once a pod is admitted: the scheduler patches
	// them as it filters and binds, and a device plugin rewrites them as each
	// container gets its devices. Both hold node write access for the locks they
	// take around that work, and both only ever touch a pod this scheduler was
	// asked to place, so a request failing either test is neither of them.
	if !canWriteNodes(ctx, req.UserInfo) {
		return denySchedulerOwnedAnnotation(pod, req.UserInfo.Username, annotation)
	}
	if len(config.SchedulerName) > 0 && pod.Spec.SchedulerName != config.SchedulerName {
		return denySchedulerOwnedAnnotation(pod, req.UserInfo.Username, annotation)
	}
	return admission.Allowed("scheduler-owned annotation changed by a HAMi component")
}

// usesOtherScheduler reports whether the webhook leaves the pod to another scheduler.
func usesOtherScheduler(pod *corev1.Pod) bool {
	return pod.Spec.SchedulerName != "" &&
		(pod.Spec.SchedulerName != corev1.DefaultSchedulerName || !config.ForceOverwriteDefaultScheduler) &&
		(len(config.SchedulerName) == 0 || pod.Spec.SchedulerName != config.SchedulerName)
}

// usesThisScheduler reports whether an admitted pod goes to this scheduler.
// Unlike with usesOtherScheduler, one left on default-scheduler because it
// requests no device does not count.
func usesThisScheduler(pod *corev1.Pod) bool {
	if len(config.SchedulerName) == 0 {
		return !usesOtherScheduler(pod)
	}
	return pod.Spec.SchedulerName == config.SchedulerName
}

// guardedDeviceRequest reports a HAMi-managed device resource requested by a
// pod this scheduler places. Its allocation annotations are written only when
// the scheduler places it, and backends may also read its request annotations
// after placement, so the skip label must not hide updates beforehand.
func guardedDeviceRequest(oldPod, newPod *corev1.Pod) (string, bool) {
	if !usesThisScheduler(newPod) {
		return "", false
	}
	devices := device.GetDevices()
	for _, name := range slices.Sorted(maps.Keys(devices)) {
		dev := devices[name]
		if device.PodRequiresDevice(dev, oldPod) || device.PodRequiresDevice(dev, newPod) {
			res := dev.GetResourceNames()
			return "a request for " + cmp.Or(res.ResourceCountName, res.ResourceCoreName, res.ResourceMemoryName, name), true
		}
	}
	return "", false
}

func remoteGPUSelectorChanged(oldPod, pod *corev1.Pod) bool {
	oldValue, oldFound := oldPod.Annotations[remotegpu.LupineServerSelectorAnno]
	value, found := pod.Annotations[remotegpu.LupineServerSelectorAnno]
	return oldFound != found || oldValue != value
}

// canWriteNodes asks the API server whether the caller may patch nodes.
func canWriteNodes(ctx context.Context, user authenticationv1.UserInfo) bool {
	kubeClient := client.GetClient()
	if kubeClient == nil {
		klog.Error("No client to review node write access with, refusing the annotation change")
		return false
	}
	extra := make(map[string]authorizationv1.ExtraValue, len(user.Extra))
	for key, value := range user.Extra {
		extra[key] = authorizationv1.ExtraValue(value)
	}
	review, err := kubeClient.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   user.Username,
			UID:    user.UID,
			Groups: user.Groups,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb:     "patch",
				Resource: "nodes",
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		klog.Errorf("Failed to review node write access for %s, refusing the annotation change: %v", user.Username, err)
		return false
	}
	return review.Status.Allowed
}

func denySchedulerOwnedAnnotation(pod *corev1.Pod, username, annotation string) admission.Response {
	klog.Warningf(template+" - Denying update as %s writes %s", pod.Namespace, pod.Name, pod.UID, username, annotation)
	return admission.Denied(fmt.Sprintf("annotation %s is written by the scheduler and cannot be set by %s", annotation, username))
}

// schedulerOwnedAnnotationKeys lists the annotations the scheduler writes after
// a pod is admitted, together with the per-device keys each backend fills in.
func schedulerOwnedAnnotationKeys() []string {
	keys := []string{
		util.AssignedNodeAnnotations,
		util.BindTimeAnnotations,
		util.DeviceBindPhase,
		util.AssignedTimeAnnotations,
		util.AllocationIDAnnotation,
		util.SuperpodAdmittedTotalAnnotation,
		nvidia.MigAllocationsAnnotation,
		// A RemoteGPU pod's Lupine server is rebuilt from these, so a changed
		// value would start it on another port or with other cards.
		remotegpu.LupineServerAnno,
		remotegpu.ServerDevicesAnno,
	}
	for _, perDevice := range []map[string]string{device.InRequestDevices, device.SupportDevices} {
		for _, key := range perDevice {
			keys = append(keys, key)
		}
	}
	for _, aliases := range device.PodDeviceAnnoAliases {
		keys = append(keys, aliases...)
	}
	return keys
}

func isSchedulerOwnedAnnotationPrefix(key string) bool {
	return strings.HasPrefix(key, remotegpu.VisibleDevicesAnnoPrefix)
}

// schedulerOwnedAnnotation reports an annotation the scheduler writes after a
// pod is admitted. A pod that already carries one at create did not get it from
// the scheduler: it was either written by hand or copied from a scheduled pod's
// manifest, and in both cases the device plugin would act on it as though the
// scheduler had decided it.
func schedulerOwnedAnnotation(pod *corev1.Pod) (string, bool) {
	for _, key := range schedulerOwnedAnnotationKeys() {
		if _, ok := pod.Annotations[key]; ok {
			return key, true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(pod.Annotations)) {
		if isSchedulerOwnedAnnotationPrefix(key) {
			return key, true
		}
	}
	return "", false
}

// vendorSchedulerAnnotationKeys lists annotations the scheduler writes for a
// vendor's device plugin, which serves devices from them. The vendor's own
// scheduler writes the same keys on the pods it places, so they are guarded
// only on pods this scheduler places.
func vendorSchedulerAnnotationKeys() []string {
	keys := []string{
		// Enflame's gcushare device plugin picks the card, the DRS profile
		// and the pod to serve first from these.
		enflame.PodHasAssignedGCU,
		enflame.PodAssignedGCUTime,
		enflame.PodAssignedGCUIdx,
		enflame.PodAssignedGCUID,
		enflame.PodAssignedGCUMin,
		enflame.PodRequestGCUSize,
		enflame.AssignedContainers,
		// Cambricon's device plugin creates the sMLU from the card, cores
		// and memory in the profile, for the pod it finds not yet assigned.
		cambricon.DsmluProfile,
		cambricon.DsmluResourceAssigned,
		// The plugin writes this one itself and destroys the sMLU it names
		// when the pod is deleted, so a forged value destroys another pod's.
		cambricon.DsmluProfileAndInstance,
		// MetaX's sGPU device plugin allocates devices from the serialized
		// allocation list and predicate time written by the scheduler.
		metax.MetaxAllocatedSDevices,
		metax.MetaxPredicateTime,
		// Mthreads's device plugin reads the assigned GPU index, node and
		// predicate time written by the scheduler.
		mthreads.MthreadsAssignedGPUIndex,
		mthreads.MthreadsPredicateTime,
		mthreads.MthreadsAssignedNode,
		// AWS Neuron's device plugin allocates cores/devices from the IDs,
		// resource type, node and timestamp written by the scheduler.
		// NEURON_ALLOCATED is left out: it does not pick a device, and the
		// plugin may not patch nodes, so guarding it would lock the plugin out.
		awsneuron.AWSNeuronResourceType,
		awsneuron.AWSNeuronAssignedIndex,
		awsneuron.AWSNeuronPredicateTime,
		awsneuron.AWSNeuronAssignedNode,
		// Kunlun's device plugin selects XPU devices from the index list written
		// by the scheduler.
		kunlun.KunlunDeviceSelection,
	}
	// Ascend's device plugin builds the vNPU from the template, memory and
	// cores in one annotation per configured chip.
	devices := device.GetDevices()
	for _, name := range slices.Sorted(maps.Keys(devices)) {
		if dev, ok := devices[name].(*ascend.Devices); ok {
			keys = append(keys, dev.RuntimeInfoAnnotation())
		}
	}
	return keys
}

// vendorSchedulerAnnotation reports a vendor annotation carried by a pod this
// scheduler places.
func vendorSchedulerAnnotation(pod *corev1.Pod) (string, bool) {
	if !usesThisScheduler(pod) {
		return "", false
	}
	for _, key := range vendorSchedulerAnnotationKeys() {
		if _, ok := pod.Annotations[key]; ok {
			return key, true
		}
	}
	return "", false
}

// changedSchedulerOwnedAnnotation reports a scheduler-owned annotation the
// update adds, rewrites or drops.
func changedSchedulerOwnedAnnotation(oldPod, newPod *corev1.Pod) (string, bool) {
	// A key added or dropped with an empty value is a change too.
	for _, key := range schedulerOwnedAnnotationKeys() {
		if valueChanged(oldPod.Annotations, newPod.Annotations, key) {
			return key, true
		}
	}
	for _, annos := range []map[string]string{oldPod.Annotations, newPod.Annotations} {
		for _, key := range slices.Sorted(maps.Keys(annos)) {
			if isSchedulerOwnedAnnotationPrefix(key) && valueChanged(oldPod.Annotations, newPod.Annotations, key) {
				return key, true
			}
		}
	}
	if usesThisScheduler(newPod) {
		for _, key := range vendorSchedulerAnnotationKeys() {
			if valueChanged(oldPod.Annotations, newPod.Annotations, key) {
				return key, true
			}
		}
	}
	// Not in schedulerOwnedAnnotationKeys, so a pod created with this one is
	// not denied: the webhook drops it unless the pod goes to another scheduler.
	if oldPod.Annotations[tracing.TraceparentAnnotation] != newPod.Annotations[tracing.TraceparentAnnotation] {
		return tracing.TraceparentAnnotation, true
	}
	return "", false
}

func privilegedContainerName(pod *corev1.Pod) (string, bool) {
	for i := range pod.Spec.InitContainers {
		if isPrivilegedContainer(&pod.Spec.InitContainers[i]) {
			return pod.Spec.InitContainers[i].Name, true
		}
	}
	for i := range pod.Spec.Containers {
		if isPrivilegedContainer(&pod.Spec.Containers[i]) {
			return pod.Spec.Containers[i].Name, true
		}
	}
	return "", false
}

func isPrivilegedContainer(ctr *corev1.Container) bool {
	return ctr.SecurityContext != nil &&
		ctr.SecurityContext.Privileged != nil &&
		*ctr.SecurityContext.Privileged
}

func fitResourceQuota(pod *corev1.Pod) error {
	for deviceName, dev := range device.GetDevices() {
		resourceNames := dev.GetResourceNames()
		if len(resourceNames.ResourceMemoryName) == 0 && len(resourceNames.ResourceCoreName) == 0 {
			continue
		}

		// Ask the backend what the pod is requesting rather than reading the
		// container spec here. It applies its own memory factor, defaults and
		// template rounding, which is what the scheduler later records as used.
		//
		// This is only a lower bound on the eventual quota charge: it runs
		// before placement, so podDeviceRequestTotal returns the peak at one
		// time, while Filter sums the per-device reservations held for the
		// pod's whole life (see PodQuotaUsage). Passing here does not
		// guarantee Filter's quota check passes.
		memoryReq, coresReq, err := podDeviceRequestTotal(pod, dev)
		if err != nil {
			return err
		}
		if memoryReq == 0 && coresReq == 0 {
			continue
		}
		if deviceName == amd.AMDDevice {
			// AMD requests cores as a percentage, but its core quota counts
			// compute units, and the GPU that converts one into the other is
			// not chosen yet. Count the one unit any percentage books at least,
			// so a quota that is used up or 0 still denies the pod. Fit checks
			// the units of the chosen GPUs.
			coresReq = min(coresReq, 1)
		}
		if deviceName == nvidia.NvidiaGPUDevice {
			// Fit charges cores by GPU mode, and gpucores can be more than that.
			coresReq = nvidia.MinQuotaCores(pod.Annotations, coresReq)
		}
		if deviceName == metax.MetaxSGPUDevice && pod.Annotations[metax.MetaxSGPUAppClass] == metax.Online {
			// Metax sGPU online pods are charged 0 cores in Fit and
			// AddResourceUsage, whereas GenerateResourceRequests has no access
			// to pod annotations and defaults to 100.
			coresReq = 0
		}

		klog.V(5).Infof("Checking quota for device %s: memory %d, cores %d", deviceName, memoryReq, coresReq)
		if blocked := device.GetLocalCache().BlockingQuotaForPod(pod, memoryReq, coresReq, deviceName); blocked != nil {
			klog.Infof(template+" - Denying admission", pod.Namespace, pod.Name, pod.UID)
			return fmt.Errorf("exceeding resource quota for device %s: quota=%s, resource=%s, used=%d, limit=%d",
				deviceName, blocked.Name, blocked.Resource, blocked.Used, blocked.Limit)
		}
	}
	return nil
}

// injects a required podAffinity term that converges
// pods of the same task (hami.io/taskid) into the same superpod
// (topologyKey hami.io/superpodid). It is a hard constraint, mirroring the
// scheduler's superpod filter. Activated when the pod's superpod policy is
// enabled and it carries a taskid label.
func injectSuperpodAffinity(pod *corev1.Pod) {
	userNodePolicy := resolveNodeSchedulerPolicy(pod)
	if !util.PolicyContains(userNodePolicy, util.NodeSchedulerPolicySuperpod) {
		return
	}
	taskid, ok := pod.Labels[util.TaskIDLabel]
	if !ok || taskid == "" {
		return
	}
	selector := &metav1.LabelSelector{
		MatchLabels: map[string]string{util.TaskIDLabel: taskid},
	}
	term := corev1.PodAffinityTerm{
		LabelSelector: selector,
		TopologyKey:   util.SuperPodIDLabel,
	}
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.PodAffinity == nil {
		pod.Spec.Affinity.PodAffinity = &corev1.PodAffinity{}
	}
	for _, existing := range pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		if existing.TopologyKey == util.SuperPodIDLabel &&
			existing.LabelSelector != nil &&
			existing.LabelSelector.MatchLabels[util.TaskIDLabel] == taskid &&
			len(existing.LabelSelector.MatchExpressions) == 0 &&
			len(existing.LabelSelector.MatchLabels) == 1 {
			return
		}
	}
	pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
		pod.Spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution, term)
	klog.V(3).InfoS("Injected superpod podAffinity", "pod", klog.KObj(pod), "taskid", taskid)
}

// podDeviceRequestTotal returns the most device memory and cores pod requests
// from dev at one time, over its init, sidecar and app containers.
func podDeviceRequestTotal(pod *corev1.Pod, dev device.Devices) (memory, cores int64, err error) {
	var appMemoryReq, appCoresReq int64
	for i := range pod.Spec.Containers {
		req, reqErr := dev.GenerateResourceRequests(&pod.Spec.Containers[i])
		if reqErr != nil {
			return 0, 0, reqErr
		}
		if req.Nums == 0 {
			continue
		}
		appMemoryReq += req.Memreq * req.Nums
		if req.TotalCoresreq > 0 {
			appCoresReq += req.TotalCoresreq
		} else {
			appCoresReq += req.Coresreq * req.Nums
		}
	}

	var initPeakMemoryReq, initPeakCoresReq int64
	var sidecarMemoryReq, sidecarCoresReq int64
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		req, reqErr := dev.GenerateResourceRequests(c)
		if reqErr != nil {
			return 0, 0, reqErr
		}
		if req.Nums == 0 {
			continue
		}
		mem := req.Memreq * req.Nums
		cores := req.Coresreq * req.Nums
		if req.TotalCoresreq > 0 {
			cores = req.TotalCoresreq
		}
		if util.IsSidecarContainer(c) {
			sidecarMemoryReq += mem
			sidecarCoresReq += cores
			initPeakMemoryReq = max(initPeakMemoryReq, sidecarMemoryReq)
			initPeakCoresReq = max(initPeakCoresReq, sidecarCoresReq)
			continue
		}
		initPeakMemoryReq = max(initPeakMemoryReq, sidecarMemoryReq+mem)
		initPeakCoresReq = max(initPeakCoresReq, sidecarCoresReq+cores)
	}

	return max(initPeakMemoryReq, sidecarMemoryReq+appMemoryReq),
		max(initPeakCoresReq, sidecarCoresReq+appCoresReq), nil
}

// containerUsesDevice reports whether a container that a backend recognized
// during admission asks that backend for at least one device. A count of zero,
// such as nvidia.com/gpu: 0 left in a chart, names the resource without using
// it, so the backend builds an empty request. A request the backend cannot build
// counts as a use: the scheduler reports that error when it filters the pod.
func containerUsesDevice(dev device.Devices, ctr *corev1.Container) bool {
	request, err := dev.GenerateResourceRequests(ctr)
	return err != nil || request.Nums > 0
}
