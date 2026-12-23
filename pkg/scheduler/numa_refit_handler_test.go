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
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"gotest.tools/v3/assert"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/enflame"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

const (
	refitPodUID  = "refit-pod-uid"
	refitPodName = "refit-pod"
	refitNode    = "node-1"

	// The device-plugin identity RefitNumaAllocation is configured to accept
	// in these tests, standing in for the chart-populated config.DevicePluginNamespace
	// / config.DevicePluginServiceAccount. See issue #2878.
	devicePluginNamespace       = "hami-system"
	devicePluginServiceAccount  = "hami-device-plugin"
	expectedRefitCallerUsername = "system:serviceaccount:" + devicePluginNamespace + ":" + devicePluginServiceAccount

	// callerPod is the bound pod a valid token's TokenReview points at; it
	// runs on refitNode, matching the workload pod's node.
	callerPodName = "hami-device-plugin-xyz"
	callerPodUID  = "caller-pod-uid"
	// callerPodWrongNode is a same-SA caller bound pod that runs on a
	// different node, for the "right SA, wrong node" rejection case.
	callerPodWrongNodeName = "hami-device-plugin-other"
	callerPodWrongNodeUID  = "caller-pod-other-uid"

	validRefitToken     = "valid-device-plugin-token"
	wrongNodeRefitToken = "wrong-node-device-plugin-token"
	wrongSARefitToken   = "wrong-sa-token"
)

var (
	stubServerPodsMu sync.Mutex
	stubServerPods   map[string]*corev1.Pod
)

// registerStubServerPod records a pod in the stub API server registry, keyed
// by namespace/name.
func registerStubServerPod(pod *corev1.Pod) {
	stubServerPodsMu.Lock()
	defer stubServerPodsMu.Unlock()
	if stubServerPods == nil {
		stubServerPods = make(map[string]*corev1.Pod)
	}
	key := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
	stubServerPods[key] = pod.DeepCopy()
}

// unregisterStubServerPod removes pod from the stub API server, so getPod
// no longer finds it.
func unregisterStubServerPod(pod *corev1.Pod) {
	stubServerPodsMu.Lock()
	defer stubServerPodsMu.Unlock()
	delete(stubServerPods, fmt.Sprintf("%s/%s", pod.Namespace, pod.Name))
}

// stubGetPod installs a test replacement for getPod that resolves pods registered
// in stubServerPods or falls back to client.KubeClient. It registers cleanup with t.
func stubGetPod(t *testing.T, pods ...*corev1.Pod) {
	t.Helper()
	prev := getPod
	t.Cleanup(func() { getPod = prev })
	for _, p := range pods {
		registerStubServerPod(p)
	}
	getPod = func(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
		stubServerPodsMu.Lock()
		defer stubServerPodsMu.Unlock()
		key := fmt.Sprintf("%s/%s", namespace, name)
		if p, ok := stubServerPods[key]; ok {
			return p.DeepCopy(), nil
		}
		if client.KubeClient != nil {
			return client.GetClient().CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		}
		return nil, apierrors.NewNotFound(corev1.Resource("pods"), name)
	}
}

// setupRefitAuth points config.DevicePluginNamespace/DevicePluginServiceAccount
// at the fixture identity, installs a fake TokenReview responder recognizing
// validRefitToken/wrongNodeRefitToken/wrongSARefitToken, and gives s a
// podLister that can resolve the bound caller pods those tokens reference.
func setupRefitAuth(t *testing.T, s *Scheduler) {
	t.Helper()

	stubServerPodsMu.Lock()
	stubServerPods = make(map[string]*corev1.Pod)
	stubServerPodsMu.Unlock()
	stubGetPod(t)

	origNamespace, origSA := config.DevicePluginNamespace, config.DevicePluginServiceAccount
	config.DevicePluginNamespace = devicePluginNamespace
	config.DevicePluginServiceAccount = devicePluginServiceAccount
	t.Cleanup(func() {
		config.DevicePluginNamespace, config.DevicePluginServiceAccount = origNamespace, origSA
	})

	fakeClient := fake.NewClientset()
	fakeClient.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review, ok := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		if !ok {
			return false, nil, nil
		}
		review.Status = tokenReviewStatusFor(review.Spec.Token)
		return true, review, nil
	})
	client.KubeClient = fakeClient

	informerFactory := informers.NewSharedInformerFactoryWithOptions(fakeClient, time.Hour)
	indexer := informerFactory.Core().V1().Pods().Informer().GetIndexer()
	_ = indexer.Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: callerPodName, Namespace: devicePluginNamespace, UID: callerPodUID},
		Spec:       corev1.PodSpec{NodeName: refitNode},
	})
	_ = indexer.Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: callerPodWrongNodeName, Namespace: devicePluginNamespace, UID: callerPodWrongNodeUID},
		Spec:       corev1.PodSpec{NodeName: "node-2"},
	})
	s.podLister = informerFactory.Core().V1().Pods().Lister()
}

// tokenReviewStatusFor stands in for the kube-apiserver's TokenReview
// authenticator against the fixture's canned bearer tokens.
func tokenReviewStatusFor(token string) authenticationv1.TokenReviewStatus {
	switch token {
	case validRefitToken:
		return authenticationv1.TokenReviewStatus{
			Authenticated: true,
			User: authenticationv1.UserInfo{
				Username: expectedRefitCallerUsername,
				Extra: map[string]authenticationv1.ExtraValue{
					boundPodNameExtraKey: {callerPodName},
					boundPodUIDExtraKey:  {callerPodUID},
				},
			},
		}
	case wrongNodeRefitToken:
		return authenticationv1.TokenReviewStatus{
			Authenticated: true,
			User: authenticationv1.UserInfo{
				Username: expectedRefitCallerUsername,
				Extra: map[string]authenticationv1.ExtraValue{
					boundPodNameExtraKey: {callerPodWrongNodeName},
					boundPodUIDExtraKey:  {callerPodWrongNodeUID},
				},
			},
		}
	case wrongSARefitToken:
		return authenticationv1.TokenReviewStatus{
			Authenticated: true,
			User:          authenticationv1.UserInfo{Username: "system:serviceaccount:other-namespace:other-sa"},
		}
	default:
		return authenticationv1.TokenReviewStatus{Authenticated: false, Error: "invalid bearer token"}
	}
}

// refitFixture builds a cache-only scheduler tracking one pod that reserves
// GPU-a, on a node carrying GPU-a (NUMA 1) and GPU-b (NUMA 0).
func refitFixture(t *testing.T, gpuBDevmem int64) (*Scheduler, *corev1.Pod) {
	t.Helper()
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: gpuBDevmem, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})

	reserved := device.PodSingleDevice{{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(reserved),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(reserved),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: reserved})

	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	registerStubServerPod(pod)
	return s, pod
}

// phaseAwareRefitFixture builds a scheduler tracking a pod across init and app containers
// with given reservations and node device capacities.
func phaseAwareRefitFixture(t *testing.T, initContainers, containers []corev1.Container, reserved device.PodSingleDevice, gpuBDevmem, externalGPUBMemory int64) (*Scheduler, *corev1.Pod) {
	t.Helper()
	if len(containers) == 0 {
		containers = []corev1.Container{{Name: "main"}}
	}
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: gpuBDevmem, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(reserved),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(reserved),
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: initContainers,
			Containers:     containers,
		},
	}
	raw := device.PodDevices{nvidia.NvidiaGPUDevice: reserved}
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, device.CollapseInitContainerUsage(pod, raw))
	if externalGPUBMemory > 0 {
		externalPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "external-pod", Name: "external-pod", Namespace: "default"}}
		pods.AddPod(externalPod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: {{{
			UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: externalGPUBMemory, Usedcores: 10,
		}}}})
	}

	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	registerStubServerPod(pod)
	return s, pod
}

// stubRefitPatch replaces the annotation patch with a capture; returns the
// captured map and a call counter. Simulates optimistic concurrency: if a pod
// has a ResourceVersion, it verifies that the caller passes the latest version
// known to the server, returning a 409 Conflict error on mismatch.
func stubRefitPatch(t *testing.T, fail error) (map[string]string, *int) {
	t.Helper()
	captured := map[string]string{}
	calls := 0
	previous := patchPodAnnotations
	patchPodAnnotations = func(_ context.Context, pod *corev1.Pod, annotations map[string]string) error {
		calls++
		if fail != nil {
			return fail
		}
		stubServerPodsMu.Lock()
		defer stubServerPodsMu.Unlock()
		key := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
		serverPod, exists := stubServerPods[key]
		if exists && serverPod.ResourceVersion != "" && pod.ResourceVersion != "" {
			if pod.ResourceVersion != serverPod.ResourceVersion {
				return apierrors.NewConflict(
					corev1.Resource("pods"),
					pod.Name,
					fmt.Errorf("Operation cannot be fulfilled on pods %q: the object has been modified; please apply your changes to the latest version and try again", pod.Name),
				)
			}
			serverPod.ResourceVersion = fmt.Sprintf("%s-bumped-%d", serverPod.ResourceVersion, calls)
		}
		maps.Copy(captured, annotations)
		if exists {
			if serverPod.Annotations == nil {
				serverPod.Annotations = make(map[string]string)
			}
			maps.Copy(serverPod.Annotations, annotations)
		}
		return nil
	}
	t.Cleanup(func() { patchPodAnnotations = previous })
	return captured, &calls
}

// TestRefitNumaAllocationPatchDeadlineReleasesFilter verifies that a patch timing out
// on the API server releases the allocLock promptly and allows subsequent filtering.
func TestRefitNumaAllocationPatchDeadlineReleasesFilter(t *testing.T) {
	resetQuotaManager(t)
	s, pod := refitFixture(t, 40000)
	resourceNames := device.GetDevices()[nvidia.NvidiaGPUDevice].GetResourceNames()
	s.quotaManager.AddUsage(pod, device.PodDevices{nvidia.NvidiaGPUDevice: {{{
		UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30,
	}}}})

	patchStarted := make(chan struct{})
	releasePatch := make(chan struct{})
	filterStarted := make(chan struct{})
	filterDone := make(chan error, 1)
	previousPatch := patchPodAnnotations
	patchPodAnnotations = func(_ context.Context, _ *corev1.Pod, _ map[string]string) error {
		close(patchStarted)
		<-releasePatch
		return context.DeadlineExceeded
	}
	t.Cleanup(func() { patchPodAnnotations = previousPatch })

	refitDone := make(chan device.NumaRefitResponse, 1)
	go func() {
		refitDone <- s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	}()
	select {
	case <-patchStarted:
	case <-time.After(time.Second):
		t.Fatal("refit did not reach the annotation PATCH")
	}
	if s.allocLock.TryLock() {
		s.allocLock.Unlock()
		t.Fatal("refit did not hold allocLock while patching annotations")
	}

	filterPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "waiting-filter-uid", Name: "waiting-filter", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "main",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName(resourceNames.ResourceCountName): *resource.NewQuantity(1, resource.DecimalSI),
			}},
		}}},
	}
	// Filter resolves the pod it is asked about against the API server, so the
	// waiting pod has to exist there.
	s.kubeClient = client.KubeClient
	if _, err := client.KubeClient.CoreV1().Pods(filterPod.Namespace).Create(context.Background(), filterPod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create the waiting pod: %v", err)
	}

	go func() {
		close(filterStarted)
		_, err := s.Filter(extenderv1.ExtenderArgs{Pod: filterPod, NodeNames: &[]string{}})
		filterDone <- err
	}()
	<-filterStarted
	close(releasePatch)

	select {
	case response := <-refitDone:
		assert.Equal(t, response.Succeeded, false)
		assert.Assert(t, strings.Contains(response.FailureReason, context.DeadlineExceeded.Error()), "reason: %s", response.FailureReason)
	case <-time.After(time.Second):
		t.Fatal("refit did not stop after the annotation PATCH deadline")
	}
	select {
	case err := <-filterDone:
		assert.NilError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Filter did not continue after the refit released allocLock")
	}

	assert.Equal(t, trackedUUID(t, s), "GPU-a")
	quota := s.quotaManager.GetResourceQuota()[pod.Namespace]
	assert.Equal(t, (*quota)[resourceNames.ResourceMemoryName].Used, int64(20000))
	assert.Equal(t, (*quota)[resourceNames.ResourceCoreName].Used, int64(30))
}

func refitTestRequestFor(allowed ...string) device.NumaRefitRequest {
	return device.NumaRefitRequest{
		PodUID:             refitPodUID,
		PodNamespace:       "default",
		PodName:            refitPodName,
		NodeName:           refitNode,
		ContainerIndex:     0,
		DeviceType:         nvidia.NvidiaGPUDevice,
		AllowedDeviceUUIDs: allowed,
	}
}

func refitNominatedHoldFixture(t *testing.T, mode util.NumaAlignmentMode) (*Scheduler, *corev1.Pod) {
	t.Helper()
	s, pod := refitFixture(t, 40000)
	pod.Annotations[util.NumaAlignmentAnnotationKey] = string(mode)
	registerStubServerPod(pod)
	stubRefitPatch(t, nil)

	other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "other-uid", Name: "other", Namespace: "default"}}
	s.podManager.AddPod(other, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 15000, Usedcores: 10}}}})

	priority := int32(100)
	high := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "high-uid", Name: "high", Namespace: "default"},
		Spec:       corev1.PodSpec{Priority: &priority},
		Status:     corev1.PodStatus{NominatedNodeName: refitNode},
	}
	factory := informers.NewSharedInformerFactoryWithOptions(fake.NewClientset(), time.Hour)
	indexer := factory.Core().V1().Pods().Informer().GetIndexer()
	assert.NilError(t, indexer.Add(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: callerPodName, Namespace: devicePluginNamespace, UID: callerPodUID},
		Spec:       corev1.PodSpec{NodeName: refitNode},
	}))
	assert.NilError(t, indexer.Add(high))
	s.podLister = factory.Core().V1().Pods().Lister()
	held := device.PodDevices{nvidia.NvidiaGPUDevice: {{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 50}}}}
	s.preemptionPlans = map[k8stypes.UID]*preemptionPlan{high.UID: {
		pod: high, at: time.Now(), nodes: map[string]plannedDevices{refitNode: {devices: held}},
	}}
	return s, pod
}

// TestRefitNumaAllocationKeepsNominatedHold verifies that a strict refit counts
// devices planned for a nominated pod, like Filter does.
func TestRefitNumaAllocationKeepsNominatedHold(t *testing.T) {
	s, _ := refitNominatedHoldFixture(t, util.NumaAlignmentStrict)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, false, "GPU-b holds 30000 of its 40000 MiB for high")
}

// TestRefitNumaAllocationBestEffortIgnoresNominatedHold verifies that a
// best-effort refit keeps its existing behavior when devices are planned for a
// nominated pod.
func TestRefitNumaAllocationBestEffortIgnoresNominatedHold(t *testing.T) {
	s, _ := refitNominatedHoldFixture(t, util.NumaAlignmentBestEffort)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true)
	assert.Equal(t, trackedUUID(t, s), "GPU-b")
}

func trackedUUID(t *testing.T, s *Scheduler) string {
	t.Helper()
	pi, ok := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: refitPodUID}})
	assert.Equal(t, ok, true)
	return pi.Devices[nvidia.NvidiaGPUDevice][0][0].UUID
}

func TestRefitNumaAllocationMovesReservation(t *testing.T) {
	s, _ := refitFixture(t, 40000)
	captured, calls := stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	devices, err := device.DecodeContainerDevices(response.ContainerDevices)
	assert.NilError(t, err)
	assert.Equal(t, len(devices), 1)
	assert.Equal(t, devices[0].UUID, "GPU-b")
	assert.Equal(t, devices[0].Usedmem, int64(20000))
	assert.Equal(t, devices[0].Usedcores, int64(30))

	// Both annotations were patched together onto the new device, with the
	// value shape preserved byte for byte (no phantom container entries).
	assert.Equal(t, *calls, 1)
	expected := device.EncodePodSingleDevice(device.PodSingleDevice{{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}})
	for _, key := range []string{device.InRequestDevices[nvidia.NvidiaGPUDevice], device.SupportDevices[nvidia.NvidiaGPUDevice]} {
		value, ok := captured[key]
		assert.Equal(t, ok, true, "annotation %s not patched", key)
		assert.Equal(t, value, expected, "annotation %s", key)
	}

	// In-memory accounting moved with it, without arming the init shrink.
	assert.Equal(t, trackedUUID(t, s), "GPU-b")
	pi, _ := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: refitPodUID}})
	assert.Equal(t, pi.InitContainerResourceReleased, false)
	raw, err := device.DecodePodDevices(device.SupportDevices, captured)
	assert.NilError(t, err)
	assert.DeepEqual(t, pi.RawDevices, raw)
}

func TestRefitNumaAllocationNoOpWhenAlreadyAllowed(t *testing.T) {
	s, _ := refitFixture(t, 40000)
	_, calls := stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-a", "GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, true)
	devices, err := device.DecodeContainerDevices(response.ContainerDevices)
	assert.NilError(t, err)
	assert.Equal(t, devices[0].UUID, "GPU-a")
	assert.Equal(t, *calls, 0)
	assert.Equal(t, trackedUUID(t, s), "GPU-a")
}

func TestRefitNumaAllocationInsufficientCapacity(t *testing.T) {
	s, _ := refitFixture(t, 16000)
	_, calls := stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "no allowed device fits"), "reason: %s", response.FailureReason)
	assert.Equal(t, *calls, 0)
	assert.Equal(t, trackedUUID(t, s), "GPU-a")
}

func TestRefitNumaAllocationUsesPhaseAwareCapacity(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	tests := []struct {
		name              string
		initContainers    []corev1.Container
		containers        []corev1.Container
		reserved          device.PodSingleDevice
		gpuBMemory        int64
		externalGPUMemory int64
		containerIndex    int
		containerName     string
		wantSucceeded     bool
		wantMemory        int64
		wantSlots         int64
	}{
		{
			name:           "regular init and app use the phase peak",
			initContainers: []corev1.Container{{Name: "init"}},
			reserved: device.PodSingleDevice{
				{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 60}},
				{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}},
			},
			gpuBMemory:     40000,
			containerIndex: 1,
			containerName:  "main",
			wantSucceeded:  true,
			wantMemory:     30000,
			wantSlots:      1,
		},
		{
			name:           "other pod usage is not released",
			initContainers: []corev1.Container{{Name: "init"}},
			reserved: device.PodSingleDevice{
				{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 60}},
				{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}},
			},
			gpuBMemory:        40000,
			externalGPUMemory: 15000,
			containerIndex:    1,
			containerName:     "main",
		},
		{
			name: "sidecar starting after a larger init does not inflate the peak",
			initContainers: []corev1.Container{
				{Name: "prepare"},
				{Name: "sidecar", RestartPolicy: &always},
			},
			reserved: device.PodSingleDevice{
				{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 60}},
				{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 10000, Usedcores: 10}},
				{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}},
			},
			gpuBMemory:     30000,
			containerIndex: 1,
			containerName:  "sidecar",
			wantSucceeded:  true,
			wantMemory:     30000,
			wantSlots:      2,
		},
		{
			name:           "sidecar and two apps preserve three concurrent slots",
			initContainers: []corev1.Container{{Name: "sidecar", RestartPolicy: &always}},
			containers:     []corev1.Container{{Name: "main"}, {Name: "worker"}},
			reserved: device.PodSingleDevice{
				{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
				{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 10000, Usedcores: 20}},
				{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}},
			},
			gpuBMemory:     40000,
			containerIndex: 2,
			containerName:  "worker",
			wantSucceeded:  true,
			wantMemory:     35000,
			wantSlots:      3,
		},
		{
			name:           "sidecar and app remain concurrent",
			initContainers: []corev1.Container{{Name: "sidecar", RestartPolicy: &always}},
			reserved: device.PodSingleDevice{
				{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 60}},
				{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}},
			},
			gpuBMemory:    40000,
			containerName: "sidecar",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, _ := phaseAwareRefitFixture(t, test.initContainers, test.containers, test.reserved, test.gpuBMemory, test.externalGPUMemory)
			captured, calls := stubRefitPatch(t, nil)

			request := refitTestRequestFor("GPU-b")
			request.ContainerIndex = test.containerIndex
			request.ContainerName = test.containerName
			response := s.RefitNumaAllocation(context.Background(), request, validRefitToken)

			assert.Equal(t, response.Succeeded, test.wantSucceeded, "reason: %s", response.FailureReason)
			if !test.wantSucceeded {
				assert.Equal(t, *calls, 0)
				assert.Assert(t, strings.Contains(response.FailureReason, "CardInsufficientMemory"), "reason: %s", response.FailureReason)
				return
			}

			assert.Equal(t, *calls, 1)
			allocated, err := device.DecodePodDevices(device.SupportDevices, captured)
			assert.NilError(t, err)
			assert.Equal(t, allocated[nvidia.NvidiaGPUDevice][test.containerIndex][0].UUID, "GPU-b")

			pi, ok := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: refitPodUID}})
			assert.Equal(t, ok, true)
			var usedMemory, usedSlots int64
			for _, containerDevices := range pi.Devices[nvidia.NvidiaGPUDevice] {
				for _, d := range containerDevices {
					if d.UUID == "GPU-b" {
						usedMemory += d.Usedmem
						usedSlots += max(d.Slots, 1)
					}
				}
			}
			assert.Equal(t, usedMemory, test.wantMemory)
			assert.Equal(t, usedSlots, test.wantSlots)
		})
	}
}

func TestRefitNumaAllocationUnmatchedAllowedSet(t *testing.T) {
	s, _ := refitFixture(t, 40000)
	stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-a-0", "GPU-a-1"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, AllowedSetUnmatched), "reason: %s", response.FailureReason)
}

func TestRefitNumaAllocationPatchFailureLeavesStateUntouched(t *testing.T) {
	s, _ := refitFixture(t, 40000)
	_, calls := stubRefitPatch(t, errors.New("apiserver unavailable"))

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "apiserver unavailable"))
	assert.Equal(t, *calls, 1)
	assert.Equal(t, trackedUUID(t, s), "GPU-a")
}

// TestRefitNumaAllocationConsumedAllocation verifies that an allocation already consumed
// by Allocate is rejected on refit since no pending entry remains.
func TestRefitNumaAllocationConsumedAllocation(t *testing.T) {
	s, pod := refitFixture(t, 40000)
	stubRefitPatch(t, nil)
	// Simulate Allocate having consumed the container's pending entry.
	pod.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]] = device.EncodePodSingleDevice(device.PodSingleDevice{{}})
	s.podManager.UpdatePod(pod)
	registerStubServerPod(pod)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "no pending"), "reason: %s", response.FailureReason)
	assert.Equal(t, trackedUUID(t, s), "GPU-a")
}

func TestRefitNumaAllocationValidation(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*device.NumaRefitRequest)
		wantReason string
		// token defaults to validRefitToken; the "wrong node" case needs a
		// token whose caller is actually bound to the mutated node so the
		// request clears caller authentication and reaches the deeper,
		// pod-tracking node check this case targets.
		token string
	}{
		{
			name:       "unknown pod",
			mutate:     func(r *device.NumaRefitRequest) { r.PodUID = "other-uid" },
			wantReason: "not tracked",
		},
		{
			name:       "pod identity mismatch",
			mutate:     func(r *device.NumaRefitRequest) { r.PodName = "other-name" },
			wantReason: "does not match",
		},
		{
			name:       "wrong node",
			mutate:     func(r *device.NumaRefitRequest) { r.NodeName = "node-2" },
			wantReason: "tracked on node",
			token:      wrongNodeRefitToken,
		},
		{
			name:       "unknown device type",
			mutate:     func(r *device.NumaRefitRequest) { r.DeviceType = "NoSuchVendor" },
			wantReason: "unknown device type",
		},
		{
			name:       "registered non-NVIDIA device type",
			mutate:     func(r *device.NumaRefitRequest) { r.DeviceType = enflame.EnflameVGCUDevice },
			wantReason: "not supported by the NUMA refit yet",
		},
		{
			name:       "empty allowed set",
			mutate:     func(r *device.NumaRefitRequest) { r.AllowedDeviceUUIDs = nil },
			wantReason: "empty allowed device set",
		},
		{
			name:       "container index out of range",
			mutate:     func(r *device.NumaRefitRequest) { r.ContainerIndex = 3 },
			wantReason: "outside the pod's containers",
		},
		{
			name:       "negative container index",
			mutate:     func(r *device.NumaRefitRequest) { r.ContainerIndex = -1 },
			wantReason: "outside the pod's containers",
		},
		{
			name:       "incomplete request",
			mutate:     func(r *device.NumaRefitRequest) { r.PodNamespace = "" },
			wantReason: "incomplete refit request",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, _ := refitFixture(t, 40000)
			_, calls := stubRefitPatch(t, nil)

			request := refitTestRequestFor("GPU-b")
			test.mutate(&request)
			token := test.token
			if token == "" {
				token = validRefitToken
			}
			response := s.RefitNumaAllocation(context.Background(), request, token)

			assert.Equal(t, response.Succeeded, false)
			assert.Assert(t, strings.Contains(response.FailureReason, test.wantReason),
				"reason %q does not contain %q", response.FailureReason, test.wantReason)
			assert.Equal(t, *calls, 0)
			assert.Equal(t, trackedUUID(t, s), "GPU-a")
		})
	}
}

// TestRefitNumaAllocationSeedsExistingAllocations verifies that refitting a second container
// leaves the first container's consumed allocation intact.
func TestRefitNumaAllocationSeedsExistingAllocations(t *testing.T) {
	resetQuotaManager(t)
	// Two GPU containers: container 0 already consumed its to-allocate
	// entry, container 1 is pending. The refit of container 1 must keep
	// container 0's entries intact, including the blank to-allocate slot.
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})

	first := device.ContainerDevices{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}}
	second := device.ContainerDevices{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(device.PodSingleDevice{{}, second}),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(device.PodSingleDevice{first, second}),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "first"}, {Name: "second"}}},
	}
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: {first, second}})
	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	registerStubServerPod(pod)
	captured, _ := stubRefitPatch(t, nil)

	request := refitTestRequestFor("GPU-b")
	request.ContainerIndex = 1
	response := s.RefitNumaAllocation(context.Background(), request, validRefitToken)

	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	toAllocate := captured[device.InRequestDevices[nvidia.NvidiaGPUDevice]]
	allocatedAnno := captured[device.SupportDevices[nvidia.NvidiaGPUDevice]]
	// Container 0's consumed to-allocate slot stays blank; its allocated
	// record stays on GPU-a; only container 1 moves to GPU-b.
	assert.Assert(t, strings.HasPrefix(toAllocate, ";"), "to-allocate: %q", toAllocate)
	assert.Assert(t, strings.Contains(toAllocate, "GPU-b"), "to-allocate: %q", toAllocate)
	assert.Assert(t, strings.Contains(allocatedAnno, "GPU-a,NVIDIA,5000,10"), "allocated: %q", allocatedAnno)
	assert.Assert(t, strings.Contains(allocatedAnno, "GPU-b,NVIDIA,20000,30"), "allocated: %q", allocatedAnno)

	// In-memory accounting is rebuilt collapsed (one aggregate entry), the
	// same shape Filter and the informer store: GPU-a keeps container 0's
	// usage, GPU-b carries the refitted container 1.
	pi, _ := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: refitPodUID}})
	collapsed := pi.Devices[nvidia.NvidiaGPUDevice]
	assert.Equal(t, len(collapsed), 1)
	byUUID := map[string]device.ContainerDevice{}
	for _, d := range collapsed[0] {
		byUUID[d.UUID] = d
	}
	assert.Equal(t, byUUID["GPU-a"].Usedmem, int64(5000))
	assert.Equal(t, byUUID["GPU-b"].Usedmem, int64(20000))
}

// TestRefitNumaAllocationMultiContainerSequential verifies a multi-container pod where
// container 0 and container 1 are refitted sequentially. Between container 0's refit and
// container 1's refit, kubelet invokes Allocate for container 0, updating annotations (blanking
// container 0's to-allocate slot) and bumping ResourceVersion on the API server.
// RefitNumaAllocation must fetch the live pod from the API server to observe container 0's
// post-Allocate annotations and updated ResourceVersion, ensuring optimistic concurrency
// precondition matches without mutating the scheduler cache's pod metadata directly.
func TestRefitNumaAllocationMultiContainerSequential(t *testing.T) {
	resetQuotaManager(t)
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})

	first := device.ContainerDevices{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}}
	second := device.ContainerDevices{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default", ResourceVersion: "100",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(device.PodSingleDevice{first, second}),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(device.PodSingleDevice{first, second}),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "first"}, {Name: "second"}}},
	}
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: {first, second}})
	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	registerStubServerPod(pod)

	var sentResourceVersions []string
	captured, calls := stubRefitPatch(t, nil)
	previousPatch := patchPodAnnotations
	patchPodAnnotations = func(ctx context.Context, p *corev1.Pod, annotations map[string]string) error {
		sentResourceVersions = append(sentResourceVersions, p.ResourceVersion)
		return previousPatch(ctx, p, annotations)
	}
	t.Cleanup(func() { patchPodAnnotations = previousPatch })

	// First refit: container 0 moved to GPU-b
	req0 := refitTestRequestFor("GPU-b")
	req0.ContainerIndex = 0
	req0.ContainerName = "first"
	resp0 := s.RefitNumaAllocation(context.Background(), req0, validRefitToken)
	assert.Equal(t, resp0.Succeeded, true, "first refit failed: %s", resp0.FailureReason)
	assert.Equal(t, *calls, 1)
	assert.Equal(t, sentResourceVersions[0], "100")

	// Simulate device plugin Allocate for container 0:
	// kubelet calls Allocate on container 0, which patches the API server pod to blank
	// container 0's to-allocate entry and bumps ResourceVersion on the API server.
	// Note: s.podManager's cached pod is deliberately NOT updated here, simulating
	// an informer delay or an un-reconciled pod metadata update.
	stubServerPodsMu.Lock()
	serverPod := stubServerPods[fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)]
	parts := strings.Split(serverPod.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]], device.OnePodMultiContainerSplitSymbol)
	parts[0] = ""
	serverPod.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]] = strings.Join(parts, device.OnePodMultiContainerSplitSymbol)
	serverPod.ResourceVersion = "100-bumped-1-allocate"
	stubServerPodsMu.Unlock()

	// Second refit: container 1 moved to GPU-b
	req1 := refitTestRequestFor("GPU-b")
	req1.ContainerIndex = 1
	req1.ContainerName = "second"
	resp1 := s.RefitNumaAllocation(context.Background(), req1, validRefitToken)
	assert.Equal(t, resp1.Succeeded, true, "second refit failed: %s", resp1.FailureReason)
	assert.Equal(t, *calls, 2)
	assert.Equal(t, sentResourceVersions[1], "100-bumped-1-allocate")

	// Verify to-allocate annotation preserved container 0's blanked slot (from Allocate)
	// and container 1's refitted slot on GPU-b.
	toAllocate := captured[device.InRequestDevices[nvidia.NvidiaGPUDevice]]
	assert.Assert(t, strings.HasPrefix(toAllocate, ";"), "to-allocate should keep blank container 0 slot: %s", toAllocate)
	assert.Assert(t, strings.Contains(toAllocate, "GPU-b"), "to-allocate should contain container 1 on GPU-b: %s", toAllocate)

	// Verify final allocated annotation reflects container 0 on GPU-b and container 1 on GPU-b
	allocatedAnno := captured[device.SupportDevices[nvidia.NvidiaGPUDevice]]
	trimmed := strings.TrimSuffix(allocatedAnno, device.OnePodMultiContainerSplitSymbol)
	partsAllocated := strings.Split(trimmed, device.OnePodMultiContainerSplitSymbol)
	assert.Equal(t, len(partsAllocated), 2)
	assert.Assert(t, strings.Contains(partsAllocated[0], "GPU-b"), "container 0 annotation: %s", partsAllocated[0])
	assert.Assert(t, strings.Contains(partsAllocated[1], "GPU-b"), "container 1 annotation: %s", partsAllocated[1])

	// Verify decoded PodDevices reflect both containers refitted to GPU-b
	decoded, err := device.DecodePodDevices(device.SupportDevices, captured)
	assert.NilError(t, err)
	single := decoded[nvidia.NvidiaGPUDevice]
	assert.Assert(t, len(single) >= 2)
	assert.Equal(t, single[0][0].UUID, "GPU-b")
	assert.Equal(t, single[1][0].UUID, "GPU-b")

	// Verify cached pod in podManager was NOT mutated by UpdatePod (remains at initial ResourceVersion)
	// avoiding races with terminating pods or external metadata updates.
	pi, ok := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: refitPodUID}})
	assert.Assert(t, ok)
	assert.Equal(t, pi.ResourceVersion, "100")

	// Verify that if patchPodAnnotations returns a 409 Conflict (e.g. concurrent modification),
	// RefitNumaAllocation fails cleanly and restores quota.
	conflictErr := apierrors.NewConflict(
		corev1.Resource("pods"),
		pod.Name,
		fmt.Errorf("Operation cannot be fulfilled on pods %q: the object has been modified; please apply your changes to the latest version and try again", pod.Name),
	)
	conflictPatch := patchPodAnnotations
	patchPodAnnotations = func(_ context.Context, _ *corev1.Pod, _ map[string]string) error {
		return conflictErr
	}
	reqConflict := refitTestRequestFor("GPU-a")
	reqConflict.ContainerIndex = 1
	reqConflict.ContainerName = "second"
	respConflict := s.RefitNumaAllocation(context.Background(), reqConflict, validRefitToken)
	patchPodAnnotations = conflictPatch
	assert.Equal(t, respConflict.Succeeded, false)
	assert.Assert(t, strings.Contains(respConflict.FailureReason, "the object has been modified"), "expected 409 conflict, got: %s", respConflict.FailureReason)
}

// TestPatchPodAnnotationsRealClient verifies that getPod fetches from the API server and
// patchPodAnnotations includes the pod's ResourceVersion precondition in the merge patch payload.
func TestPatchPodAnnotationsRealClient(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-real-patch-pod",
			Namespace:       "default",
			ResourceVersion: "100",
			Annotations: map[string]string{
				"existing": "val",
			},
		},
	}
	fakeClient := fake.NewSimpleClientset(pod)
	previousClient := client.KubeClient
	client.KubeClient = fakeClient
	t.Cleanup(func() { client.KubeClient = previousClient })

	// Verify getPod fetches the live pod with resourceVersion.
	fetched, err := getPod(context.Background(), "default", "test-real-patch-pod")
	assert.NilError(t, err)
	assert.Equal(t, fetched.ResourceVersion, "100")
	assert.Equal(t, fetched.Annotations["existing"], "val")

	newAnnotations := map[string]string{
		device.SupportDevices[nvidia.NvidiaGPUDevice]: "GPU-b,NVIDIA,5000,10:;",
	}
	err = patchPodAnnotations(context.Background(), fetched, newAnnotations)
	assert.NilError(t, err)

	// Verify that patchPodAnnotations sent a MergePatch containing the resourceVersion precondition.
	var patchAction k8stesting.PatchAction
	for _, action := range fakeClient.Actions() {
		if pa, ok := action.(k8stesting.PatchAction); ok {
			patchAction = pa
			break
		}
	}
	assert.Assert(t, patchAction != nil, "expected PatchAction in client actions")
	assert.Equal(t, patchAction.GetPatchType(), k8stypes.MergePatchType)
	patchBody := string(patchAction.GetPatch())
	assert.Assert(t, strings.Contains(patchBody, `"resourceVersion":"100"`), "patch body should contain resourceVersion precondition: %s", patchBody)
	assert.Assert(t, strings.Contains(patchBody, "GPU-b,NVIDIA,5000,10:;"), "patch body should contain new annotation: %s", patchBody)
}

// TestRefitNumaAllocationCompetingRefits verifies that when two pods compete for a single
// remaining GPU slot on a NUMA node, the second refit is rejected for insufficient capacity.
func TestRefitNumaAllocationCompetingRefits(t *testing.T) {
	resetQuotaManager(t)
	// GPU-b only has room for one of the two reservations: after the first
	// refit moves onto it, the second must be refused on capacity.
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 20000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})
	pods := device.NewPodManager()
	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	stubRefitPatch(t, nil)

	makePod := func(uid, name string) *corev1.Pod {
		reserved := device.PodSingleDevice{{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 15000, Usedcores: 10}}}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID: k8stypes.UID(uid), Name: name, Namespace: "default",
				Annotations: map[string]string{
					device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(reserved),
					device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(reserved),
				},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		}
		pods.AddPod(pod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: reserved})
		registerStubServerPod(pod)
		return pod
	}
	makePod("pod-1-uid", "pod-1")
	makePod("pod-2-uid", "pod-2")

	requestFor := func(uid, name string) device.NumaRefitRequest {
		return device.NumaRefitRequest{
			PodUID: uid, PodNamespace: "default", PodName: name, NodeName: refitNode,
			DeviceType: nvidia.NvidiaGPUDevice, AllowedDeviceUUIDs: []string{"GPU-b"},
		}
	}

	firstResponse := s.RefitNumaAllocation(context.Background(), requestFor("pod-1-uid", "pod-1"), validRefitToken)
	assert.Equal(t, firstResponse.Succeeded, true, "first refit failed: %s", firstResponse.FailureReason)

	secondResponse := s.RefitNumaAllocation(context.Background(), requestFor("pod-2-uid", "pod-2"), validRefitToken)
	assert.Equal(t, secondResponse.Succeeded, false)
	assert.Assert(t, strings.Contains(secondResponse.FailureReason, "no allowed device fits"),
		"reason: %s", secondResponse.FailureReason)

	// The loser keeps its original reservation.
	pi, _ := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod-2-uid"}})
	assert.Equal(t, pi.Devices[nvidia.NvidiaGPUDevice][0][0].UUID, "GPU-a")
}

func TestRefitNumaAllocationContainerNameMismatch(t *testing.T) {
	s, _ := refitFixture(t, 40000)
	_, calls := stubRefitPatch(t, nil)

	request := refitTestRequestFor("GPU-b")
	request.ContainerName = "sidecar"
	response := s.RefitNumaAllocation(context.Background(), request, validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, `is "main", not "sidecar"`), "reason: %s", response.FailureReason)
	assert.Equal(t, *calls, 0)

	// The matching name is accepted.
	request.ContainerName = "main"
	response = s.RefitNumaAllocation(context.Background(), request, validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
}

// TestRefitNumaAllocationRejectsMigDevice verifies that refits onto MIG devices
// are rejected as unsupported.
func TestRefitNumaAllocationRejectsMigDevice(t *testing.T) {
	resetQuotaManager(t)
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 7, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Mode: nvidia.MigMode, Health: true},
		}},
	})
	reserved := device.PodSingleDevice{{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(reserved),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(reserved),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: reserved})
	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	registerStubServerPod(pod)
	stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "MIG"), "reason: %s", response.FailureReason)
}

// TestRefitNumaAllocationHeterogeneousReservation verifies that a container with multiple
// differing device reservations cannot be refit.
func TestRefitNumaAllocationHeterogeneousReservation(t *testing.T) {
	resetQuotaManager(t)
	// Two devices in one container with differing reserved amounts (possible
	// with percentage requests on mixed GPUs) cannot be re-fit faithfully.
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 20000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-c", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-d", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})
	reserved := device.PodSingleDevice{{
		{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 40000, Usedcores: 30},
		{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30},
	}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(reserved),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(reserved),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
	}
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: reserved})
	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	registerStubServerPod(pod)
	_, calls := stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-c", "GPU-d"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "heterogeneous"), "reason: %s", response.FailureReason)
	assert.Equal(t, *calls, 0)
}

// TestRefitNumaAllocationKeepsShrunkAccounting verifies that a later refit
// cannot restore a completed init container's peak reservation.
func TestRefitNumaAllocationKeepsShrunkAccounting(t *testing.T) {
	resetQuotaManager(t)
	// A pod whose init-container usage was already released must not have its
	// reservation re-inflated back to the init peak by a later refit.
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})
	initDevices := device.ContainerDevices{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 60}}
	appDevices := device.ContainerDevices{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}
	reserved := device.PodSingleDevice{initDevices, appDevices}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(reserved),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(reserved),
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "main"}},
		},
	}
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, device.PodDevices{nvidia.NvidiaGPUDevice: reserved})
	// Simulate the informer's post-init shrink, which arms the released flag.
	steady := device.SteadyStateDeviceUsage(pod, device.PodDevices{nvidia.NvidiaGPUDevice: reserved})
	pods.UpdatePodDevice(pod, steady)

	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	setupRefitAuth(t, s)
	registerStubServerPod(pod)
	stubRefitPatch(t, nil)

	request := refitTestRequestFor("GPU-b")
	request.ContainerIndex = 1
	request.ContainerName = "main"
	response := s.RefitNumaAllocation(context.Background(), request, validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)

	pi, ok := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: refitPodUID}})
	assert.Equal(t, ok, true)
	assert.Equal(t, pi.InitContainerResourceReleased, true)
	// Steady state is app-only: the refitted GPU-b at the app amount, with no
	// re-inflated init-container reservation on GPU-a.
	total := int64(0)
	for _, containerDevices := range pi.Devices[nvidia.NvidiaGPUDevice] {
		for _, d := range containerDevices {
			total += d.Usedmem
			assert.Equal(t, d.UUID, "GPU-b", "unexpected device %s after refit", d.UUID)
		}
	}
	assert.Equal(t, total, int64(20000))
}

func TestRefitNumaAllocationCallerAuthentication(t *testing.T) {
	tests := []struct {
		name  string
		token string
	}{
		{name: "wrong service account", token: wrongSARefitToken},
		{name: "right service account wrong node", token: wrongNodeRefitToken},
		{name: "missing token", token: ""},
		{name: "invalid token", token: "garbage"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, _ := refitFixture(t, 40000)
			_, calls := stubRefitPatch(t, nil)

			response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), test.token)

			assert.Equal(t, response.Succeeded, false)
			assert.Assert(t, strings.Contains(response.FailureReason, "caller authentication"), "reason: %s", response.FailureReason)
			assert.Equal(t, *calls, 0)
			assert.Equal(t, trackedUUID(t, s), "GPU-a")
		})
	}
}

// refitFailureSample is the exposition of one refit failure counted once.
func refitFailureSample(deviceType, reason string) string {
	return fmt.Sprintf(`
# HELP hami_scheduler_allocation_failures_total HAMi device allocation failures.
# TYPE hami_scheduler_allocation_failures_total counter
hami_scheduler_allocation_failures_total{device_type=%q,failure_reason=%q,phase="refit"} 1
`, deviceType, reason)
}

// TestRefitNumaAllocationOutcomeMetrics checks the refit phase of the
// scheduler outcome counters: a move counts as an allocation, a no-op is not
// counted, a refusal of an authenticated, valid request counts once under its
// reason, and refusals before that are not counted.
func TestRefitNumaAllocationOutcomeMetrics(t *testing.T) {
	tests := []struct {
		name       string
		gpuBDevmem int64
		allowed    []string
		patchErr   error
		token      string
		mutate     func(*device.NumaRefitRequest)
		prepare    func(s *Scheduler, pod *corev1.Pod)
		server     func(pod *corev1.Pod)
		want       string
	}{
		{
			name: "moved",
			want: `
# HELP hami_scheduler_allocations_total Successful HAMi device allocations.
# TYPE hami_scheduler_allocations_total counter
hami_scheduler_allocations_total{device_type="NVIDIA",failure_reason="none",phase="refit"} 1
`,
		},
		{
			name:    "already allowed",
			allowed: []string{"GPU-a", "GPU-b"},
		},
		{
			name:       "no allowed device fits",
			gpuBDevmem: 16000,
			want:       refitFailureSample("NVIDIA", "no_fit"),
		},
		{
			name:     "patch conflict",
			patchErr: apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, refitPodName, errors.New("the object has been modified")),
			want:     refitFailureSample("NVIDIA", "conflict"),
		},
		{
			name:     "patch failure",
			patchErr: errors.New("apiserver unavailable"),
			want:     refitFailureSample("NVIDIA", "annotation_patch"),
		},
		{
			name:   "untracked pod",
			mutate: func(r *device.NumaRefitRequest) { r.PodUID = "other-uid" },
			want:   refitFailureSample("NVIDIA", "lookup"),
		},
		{
			name:   "pod identity mismatch",
			mutate: func(r *device.NumaRefitRequest) { r.PodName = "other-name" },
			want:   refitFailureSample("NVIDIA", "identity"),
		},
		{
			name:   "live pod deleted",
			server: unregisterStubServerPod,
			want:   refitFailureSample("NVIDIA", "lookup"),
		},
		{
			name: "live pod replaced",
			server: func(pod *corev1.Pod) {
				replacement := pod.DeepCopy()
				replacement.UID = "replacement-uid"
				registerStubServerPod(replacement)
			},
			want: refitFailureSample("NVIDIA", "identity"),
		},
		{
			name: "undecodable pending annotation",
			prepare: func(_ *Scheduler, pod *corev1.Pod) {
				pod.Annotations[device.InRequestDevices[nvidia.NvidiaGPUDevice]] = "GPU-a,NVIDIA,bad,30:;"
			},
			want: refitFailureSample("NVIDIA", "internal"),
		},
		{
			name: "undecodable allocated annotation",
			prepare: func(_ *Scheduler, pod *corev1.Pod) {
				pod.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]] = "GPU-a,NVIDIA,bad,30:;"
			},
			want: refitFailureSample("NVIDIA", "internal"),
		},
		{
			name: "no recorded allocation",
			prepare: func(_ *Scheduler, pod *corev1.Pod) {
				pod.Annotations[device.SupportDevices[nvidia.NvidiaGPUDevice]] = device.EncodePodSingleDevice(device.PodSingleDevice{{}})
			},
			want: refitFailureSample("NVIDIA", "lookup"),
		},
		{
			name:    "node unavailable",
			prepare: func(s *Scheduler, _ *corev1.Pod) { s.rmNode(refitNode) },
			want:    refitFailureSample("NVIDIA", "lookup"),
		},
		{
			name: "invalid scoring weights",
			prepare: func(_ *Scheduler, pod *corev1.Pod) {
				pod.Annotations[util.DeviceScoringWeightsAnnotationKey] = "slot=1,core=1"
			},
			want: refitFailureSample("NVIDIA", "internal"),
		},
		{
			name:  "failed caller authentication",
			token: wrongSARefitToken,
		},
		{
			name:   "unregistered device type",
			mutate: func(r *device.NumaRefitRequest) { r.DeviceType = "NoSuchVendor" },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gpuBDevmem := test.gpuBDevmem
			if gpuBDevmem == 0 {
				gpuBDevmem = 40000
			}
			s, pod := refitFixture(t, gpuBDevmem)
			stubRefitPatch(t, test.patchErr)
			if test.prepare != nil {
				test.prepare(s, pod)
				s.podManager.UpdatePod(pod)
				registerStubServerPod(pod)
			}
			if test.server != nil {
				test.server(pod)
			}
			allowed := test.allowed
			if allowed == nil {
				allowed = []string{"GPU-b"}
			}
			request := refitTestRequestFor(allowed...)
			if test.mutate != nil {
				test.mutate(&request)
			}
			token := test.token
			if token == "" {
				token = validRefitToken
			}

			s.RefitNumaAllocation(context.Background(), request, token)

			assert.NilError(t, promtestutil.CollectAndCompare(s.GetAllocationMetrics(), strings.NewReader(withInitialAllocationFailures(test.want)),
				"hami_scheduler_allocations_total", "hami_scheduler_allocation_failures_total"))
		})
	}
}

// TestEffectivePodDeviceUsageHonorsInitRelease verifies that quota validation
// and committed accounting select the same phase-aware usage shape.
func TestEffectivePodDeviceUsageHonorsInitRelease(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init"}},
		Containers:     []corev1.Container{{Name: "main"}},
	}}
	raw := device.PodDevices{nvidia.NvidiaGPUDevice: {
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 60}},
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}},
	}}

	beforeRelease := effectivePodDeviceUsage(pod, raw, false)[nvidia.NvidiaGPUDevice][0][0]
	afterRelease := effectivePodDeviceUsage(pod, raw, true)[nvidia.NvidiaGPUDevice][0][0]

	assert.Equal(t, beforeRelease.Usedmem, int64(30000))
	assert.Equal(t, beforeRelease.Usedcores, int64(60))
	assert.Equal(t, afterRelease.Usedmem, int64(20000))
	assert.Equal(t, afterRelease.Usedcores, int64(30))
}

// TestRefitNumaAllocationSerializesInitRelease verifies that the informer
// cannot replace quota and reservations while a refit uses its earlier snapshot.
func TestRefitNumaAllocationSerializesInitRelease(t *testing.T) {
	testRefitNumaAllocationSerializesInitRelease(t, false)
}

// TestRefitNumaAllocationSerializesInitReleaseOnAdd verifies serialization of init
// release when an informer re-adds an existing running pod.
func TestRefitNumaAllocationSerializesInitReleaseOnAdd(t *testing.T) {
	resetQuotaManager(t)
	testRefitNumaAllocationSerializesInitRelease(t, true)
}

// testRefitNumaAllocationSerializesInitRelease tests that concurrent init container release
// and refits correctly synchronize quota and device states.
func testRefitNumaAllocationSerializesInitRelease(t *testing.T, replay bool) {
	t.Helper()
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})

	raw := device.PodDevices{nvidia.NvidiaGPUDevice: {
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 30000, Usedcores: 60}},
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}},
	}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations:                    refitNode,
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(raw[nvidia.NvidiaGPUDevice]),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(raw[nvidia.NvidiaGPUDevice]),
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "main"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	collapsed := device.CollapseInitContainerUsage(pod, raw)
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, collapsed)
	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	oldQuotas := s.quotaManager.Quotas
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	t.Cleanup(func() { s.quotaManager.Quotas = oldQuotas })
	s.quotaManager.AddUsage(pod, collapsed)
	setupRefitAuth(t, s)
	registerStubServerPod(pod)

	patchStarted := make(chan struct{})
	releasePatch := make(chan struct{})
	previousPatch := patchPodAnnotations
	patchPodAnnotations = func(_ context.Context, _ *corev1.Pod, _ map[string]string) error {
		close(patchStarted)
		<-releasePatch
		return errors.New("conflict")
	}
	t.Cleanup(func() { patchPodAnnotations = previousPatch })

	request := refitTestRequestFor("GPU-b")
	request.ContainerIndex = 1
	request.ContainerName = "main"
	refitDone := make(chan device.NumaRefitResponse, 1)
	go func() { refitDone <- s.RefitNumaAllocation(context.Background(), request, validRefitToken) }()
	select {
	case <-patchStarted:
	case <-time.After(time.Second):
		t.Fatal("refit did not reach the annotation patch")
	}

	updatedPod := pod.DeepCopy()
	updatedPod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name: "init",
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
		},
	}}
	updateStarted := make(chan struct{})
	updateDone := make(chan struct{})
	go func() {
		close(updateStarted)
		if replay {
			s.onAddPod(updatedPod)
		} else {
			s.onUpdatePod(pod, updatedPod)
		}
		close(updateDone)
	}()
	<-updateStarted

	updateInterleaved := false
	select {
	case <-updateDone:
		updateInterleaved = true
	case <-time.After(100 * time.Millisecond):
	}
	close(releasePatch)

	var response device.NumaRefitResponse
	select {
	case response = <-refitDone:
	case <-time.After(time.Second):
		t.Fatal("refit did not finish after the patch was released")
	}
	select {
	case <-updateDone:
	case <-time.After(time.Second):
		t.Fatal("pod update did not finish after the refit released allocLock")
	}

	assert.Equal(t, updateInterleaved, false, "init-release accounting changed while the refit held allocLock")
	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "conflict"), "reason: %s", response.FailureReason)
	pi, ok := s.podManager.GetPod(pod)
	assert.Equal(t, ok, true)
	assert.Equal(t, pi.InitContainerResourceReleased, true)
	steady := pi.Devices[nvidia.NvidiaGPUDevice][0][0]
	assert.Equal(t, steady.UUID, "GPU-a")
	assert.Equal(t, steady.Usedmem, int64(20000))
	resourceNames := device.GetDevices()[nvidia.NvidiaGPUDevice].GetResourceNames()
	dq := s.quotaManager.GetResourceQuota()[pod.Namespace]
	assert.Equal(t, (*dq)[resourceNames.ResourceMemoryName].Used, int64(20000))
}

// TestRefitNumaAllocationSerializesPodRemoval verifies that a pod removed while its
// refit holds allocLock leaves the namespace quota exactly once, after the refit has
// added the pod's usage back (#3027).
func TestRefitNumaAllocationSerializesPodRemoval(t *testing.T) {
	resetQuotaManager(t)
	for _, event := range []string{"delete", "terminated add", "terminated update", "bind cleanup"} {
		t.Run(event, func(t *testing.T) {
			s, pod := refitFixture(t, 40000)
			resourceNames := device.GetDevices()[nvidia.NvidiaGPUDevice].GetResourceNames()
			s.quotaManager.AddUsage(pod, device.PodDevices{nvidia.NvidiaGPUDevice: {{{
				UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30,
			}}}})
			other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "other-pod", Name: "other-pod", Namespace: pod.Namespace}}
			s.quotaManager.AddUsage(other, device.PodDevices{nvidia.NvidiaGPUDevice: {{{
				UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 15000, Usedcores: 20,
			}}}})

			patchStarted := make(chan struct{})
			releasePatch := make(chan struct{})
			previousPatch := patchPodAnnotations
			patchPodAnnotations = func(_ context.Context, _ *corev1.Pod, _ map[string]string) error {
				close(patchStarted)
				<-releasePatch
				return nil
			}
			t.Cleanup(func() { patchPodAnnotations = previousPatch })

			refitDone := make(chan device.NumaRefitResponse, 1)
			go func() {
				refitDone <- s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
			}()
			select {
			case <-patchStarted:
			case <-time.After(time.Second):
				t.Fatal("refit did not reach the annotation patch")
			}

			finished := pod.DeepCopy()
			finished.Status.Phase = corev1.PodSucceeded
			removeStarted := make(chan struct{})
			removeDone := make(chan struct{})
			go func() {
				close(removeStarted)
				switch event {
				case "delete":
					s.onDelPod(pod)
				case "terminated add":
					s.onAddPod(finished)
				case "terminated update":
					s.onUpdatePod(pod, finished)
				default:
					s.cleanupStalePodAllocation(pod)
				}
				close(removeDone)
			}()
			<-removeStarted

			removeInterleaved := false
			select {
			case <-removeDone:
				removeInterleaved = true
			case <-time.After(100 * time.Millisecond):
			}
			close(releasePatch)

			select {
			case response := <-refitDone:
				assert.Equal(t, response.Succeeded, true, response.FailureReason)
			case <-time.After(time.Second):
				t.Fatal("refit did not finish after the patch was released")
			}
			select {
			case <-removeDone:
			case <-time.After(time.Second):
				t.Fatal("pod removal did not finish after the refit released allocLock")
			}

			assert.Check(t, !removeInterleaved, "pod removal ran while the refit held allocLock")
			_, cached := s.podManager.GetPod(pod)
			assert.Equal(t, cached, false)
			quota := s.quotaManager.GetResourceQuota()[pod.Namespace]
			assert.Equal(t, (*quota)[resourceNames.ResourceMemoryName].Used, int64(15000))
			assert.Equal(t, (*quota)[resourceNames.ResourceCoreName].Used, int64(20))
		})
	}
}

// initRefitFixture creates a scheduler fixture for testing init container refits with an
// init container (index 0) and two app containers (indices 1 and 2), each
// reserving 5000 of GPU-a. With numInit=1, CollapseInitContainerUsage folds the
// init container into the peak and sums the two app containers, so the effective
// GPU-a usage is max(5000, 5000+5000) = 10000 - the value tracked in memory and
// counted against the namespace gpumem quota, which is capped at gpumemLimit.
// GPU-b (NUMA 0) is the refit target.
func initRefitFixture(t *testing.T, gpumemLimit int64) (*Scheduler, *corev1.Pod, string) {
	t.Helper()
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})

	// One raw entry per container position: init container first, then the two
	// app containers. The annotations keep this per-container layout; in-memory
	// accounting keeps the collapsed aggregate.
	raw := device.PodSingleDevice{
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: refitPodUID, Name: refitPodName, Namespace: "default",
			Annotations: map[string]string{
				device.InRequestDevices[nvidia.NvidiaGPUDevice]: device.EncodePodSingleDevice(raw),
				device.SupportDevices[nvidia.NvidiaGPUDevice]:   device.EncodePodSingleDevice(raw),
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init-0"}},
			Containers:     []corev1.Container{{Name: "app-0"}, {Name: "app-1"}},
		},
	}

	collapsed := device.CollapseInitContainerUsage(pod, device.PodDevices{nvidia.NvidiaGPUDevice: raw})
	pods := device.NewPodManager()
	pods.AddPod(pod, refitNode, collapsed)

	s := &Scheduler{nodeManager: nodes, podManager: pods, quotaManager: device.NewQuotaManager()}
	oldQuotas := s.quotaManager.Quotas
	s.quotaManager.Quotas = map[string]*device.DeviceQuota{}
	t.Cleanup(func() { s.quotaManager.Quotas = oldQuotas })

	resourceNames := device.GetDevices()[nvidia.NvidiaGPUDevice].GetResourceNames()
	s.quotaManager.AddQuota(&corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourceName("limits." + resourceNames.ResourceMemoryName): *resource.NewQuantity(gpumemLimit, resource.DecimalSI),
		}},
	})
	// Seed the namespace usage with the pod's current effective total (10000),
	// as the scheduler cache does before a refit.
	s.quotaManager.AddUsage(pod, collapsed)
	setupRefitAuth(t, s)
	registerStubServerPod(pod)
	return s, pod, resourceNames.ResourceMemoryName
}

// TestRefitNumaAllocationInitContainerRefitRejectedOverQuota is the regression
// for the NUMA refit quota undercount. Moving the init container (index 0) off
// GPU-a leaves the two app containers summing to 10000 on GPU-a and adds 5000 on
// GPU-b, a positionally-correct effective total of 15000. Under a 12000 gpumem
// quota the refit must be refused. Before the fix, the restricted fit's quota
// gate evaluated a compacted device list that misclassified an app container as
// the init container, undercounted to 10000, admitted the refit, and recorded
// 15000 against the 12000 limit.
func TestRefitNumaAllocationInitContainerRefitRejectedOverQuota(t *testing.T) {
	resetQuotaManager(t)
	s, _, memoryResource := initRefitFixture(t, 12000)
	_, calls := stubRefitPatch(t, nil)

	// refitTestRequestFor targets ContainerIndex 0 - here the init container.
	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "quota"), "reason: %s", response.FailureReason)
	// A failed quota check changes neither the annotations (no patch)...
	assert.Equal(t, *calls, 0)
	// ...nor the in-memory reservation...
	assert.Equal(t, trackedUUID(t, s), "GPU-a")
	// ...nor the recorded namespace usage, which stays at the pre-refit total.
	dq := s.quotaManager.GetResourceQuota()["default"]
	assert.Equal(t, (*dq)[memoryResource].Used, int64(10000))
}

// TestRefitNumaAllocationInitContainerRefitRecordsCollapsedUsage is the positive
// counterpart: the same init-container refit fits under a 20000 quota, and the
// rebuilt reservation records the positionally-correct 15000 total - GPU-a keeps
// the two app containers (10000) and GPU-b carries the refitted init container
// (5000) - proving the added quota gate matches the usage AddUsage records.
func TestRefitNumaAllocationInitContainerRefitRecordsCollapsedUsage(t *testing.T) {
	resetQuotaManager(t)
	s, _, memoryResource := initRefitFixture(t, 20000)
	captured, calls := stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)

	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	assert.Equal(t, *calls, 1)
	// The moved init container records GPU-b in both annotations.
	for _, key := range []string{device.InRequestDevices[nvidia.NvidiaGPUDevice], device.SupportDevices[nvidia.NvidiaGPUDevice]} {
		assert.Assert(t, strings.Contains(captured[key], "GPU-b"), "annotation %s: %q", key, captured[key])
	}
	// Collapsed accounting: GPU-a holds the two app containers, GPU-b the init.
	pi, _ := s.podManager.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: refitPodUID}})
	collapsed := pi.Devices[nvidia.NvidiaGPUDevice]
	assert.Equal(t, len(collapsed), 1)
	byUUID := map[string]device.ContainerDevice{}
	for _, d := range collapsed[0] {
		byUUID[d.UUID] = d
	}
	assert.Equal(t, byUUID["GPU-a"].Usedmem, int64(10000))
	assert.Equal(t, byUUID["GPU-b"].Usedmem, int64(5000))
	// Namespace usage reflects the true 15000 total, not the undercounted 10000.
	dq := s.quotaManager.GetResourceQuota()["default"]
	assert.Equal(t, (*dq)[memoryResource].Used, int64(15000))
}

// standbyReplica returns a scheduler with its own caches that sees pods only
// through informer updates, like a standby replica.
func standbyReplica() *Scheduler {
	nodes := newNodeManager()
	nodes.addNode(refitNode, &device.NodeInfo{
		ID: refitNode, Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: refitNode}},
		Devices: map[string][]device.DeviceInfo{nvidia.NvidiaGPUDevice: {
			{ID: "GPU-a", Count: 10, Devmem: 40000, Devcore: 100, Numa: 1, Type: nvidia.NvidiaGPUDevice, Health: true},
			{ID: "GPU-b", Count: 10, Devmem: 40000, Devcore: 100, Numa: 0, Type: nvidia.NvidiaGPUDevice, Health: true},
		}},
	})
	// NewQuotaManager is shared by the whole process, so each replica needs
	// its own.
	quotas := &device.QuotaManager{Quotas: map[string]*device.DeviceQuota{}}
	return &Scheduler{nodeManager: nodes, podManager: device.NewPodManager(), quotaManager: quotas}
}

// informerUpdates returns the pod after Filter assigned it, and after patch
// landed.
func informerUpdates(pod *corev1.Pod, patch map[string]string) (assigned, patched *corev1.Pod) {
	assigned = pod.DeepCopy()
	assigned.Annotations[util.AssignedNodeAnnotations] = refitNode
	patched = assigned.DeepCopy()
	maps.Copy(patched.Annotations, patch)
	return assigned, patched
}

// nodeUsedmem returns the memory s accounts on each device of refitNode.
func nodeUsedmem(t *testing.T, s *Scheduler) map[string]int64 {
	t.Helper()
	task := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "usage-probe", Namespace: "default"}}
	usage, _, _, err := s.getNodesUsage(&[]string{refitNode}, task)
	assert.NilError(t, err)
	used := map[string]int64{}
	for _, deviceList := range (*usage)[refitNode].Devices.DeviceLists {
		used[deviceList.Device.ID] = deviceList.Device.Usedmem
	}
	return used
}

// TestOnUpdatePodFollowsRefitFromAnotherReplica is the regression test for
// #3366: a standby replica must follow a refit it only sees as a pod update.
func TestOnUpdatePodFollowsRefitFromAnotherReplica(t *testing.T) {
	leader, pod := refitFixture(t, 40000)
	patch, _ := stubRefitPatch(t, nil)
	response := leader.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	assert.Equal(t, len(leader.refitWrites), 1)

	created := pod.DeepCopy()
	created.Annotations = nil
	assigned, refitted := informerUpdates(pod, patch)

	standby := standbyReplica()
	standby.onAddPod(created)
	standby.onUpdatePod(created, assigned)
	assert.Equal(t, trackedUUID(t, standby), "GPU-a")

	standby.onUpdatePod(assigned, refitted)
	assert.Equal(t, trackedUUID(t, standby), "GPU-b")
	assert.DeepEqual(t, nodeUsedmem(t, standby), map[string]int64{"GPU-a": 0, "GPU-b": 20000})

	// The leader gets the same updates. Its own patch changes nothing and
	// ends the wait.
	leader.onUpdatePod(created, assigned)
	leader.onUpdatePod(assigned, refitted)
	assert.Equal(t, trackedUUID(t, leader), "GPU-b")
	assert.Equal(t, len(leader.refitWrites), 0)
	assert.DeepEqual(t, nodeUsedmem(t, leader), nodeUsedmem(t, standby))
}

// TestOnUpdatePodKeepsOwnRefitOverOlderUpdates checks that a late update for
// the first refit does not undo the second refit.
func TestOnUpdatePodKeepsOwnRefitOverOlderUpdates(t *testing.T) {
	reserved := device.PodSingleDevice{
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
	}
	leader, pod := phaseAwareRefitFixture(t, nil, []corev1.Container{{Name: "first"}, {Name: "second"}}, reserved, 40000, 0)
	patch, _ := stubRefitPatch(t, nil)

	first := refitTestRequestFor("GPU-b")
	first.ContainerName = "first"
	response := leader.RefitNumaAllocation(context.Background(), first, validRefitToken)
	assert.Equal(t, response.Succeeded, true, "first refit failed: %s", response.FailureReason)
	assigned, afterFirst := informerUpdates(pod, patch)

	second := refitTestRequestFor("GPU-b")
	second.ContainerIndex = 1
	second.ContainerName = "second"
	response = leader.RefitNumaAllocation(context.Background(), second, validRefitToken)
	assert.Equal(t, response.Succeeded, true, "second refit failed: %s", response.FailureReason)
	afterSecond := afterFirst.DeepCopy()
	maps.Copy(afterSecond.Annotations, patch)

	bothOnGPUB := map[string]int64{"GPU-a": 0, "GPU-b": 10000}
	assert.DeepEqual(t, nodeUsedmem(t, leader), bothOnGPUB)

	leader.onUpdatePod(assigned, afterFirst)
	assert.DeepEqual(t, nodeUsedmem(t, leader), bothOnGPUB)
	assert.Equal(t, len(leader.refitWrites), 1)

	leader.onUpdatePod(afterFirst, afterSecond)
	assert.DeepEqual(t, nodeUsedmem(t, leader), bothOnGPUB)
	assert.Equal(t, len(leader.refitWrites), 0)
}

// TestOnUpdatePodFollowsLaterRefitByAnotherReplica checks that a replica
// follows a newer refit by another replica, even if it never sees its own
// patch.
func TestOnUpdatePodFollowsLaterRefitByAnotherReplica(t *testing.T) {
	s, pod := refitFixture(t, 40000)
	stubRefitPatch(t, nil)
	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)

	onGPUC := device.EncodePodSingleDevice(device.PodSingleDevice{{{UUID: "GPU-c", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}})
	assigned, movedAgain := informerUpdates(pod, map[string]string{
		device.InRequestDevices[nvidia.NvidiaGPUDevice]: onGPUC,
		device.SupportDevices[nvidia.NvidiaGPUDevice]:   onGPUC,
	})
	s.onUpdatePod(assigned, movedAgain)
	assert.Equal(t, trackedUUID(t, s), "GPU-c")
	assert.Equal(t, len(s.refitWrites), 0)
	pi, _ := s.podManager.GetPod(pod)
	raw, err := device.DecodePodDevices(device.SupportDevices, movedAgain.Annotations)
	assert.NilError(t, err)
	assert.DeepEqual(t, pi.RawDevices, raw)
}

// TestOnUpdatePodEndsWaitWithoutRewrite checks that any update showing the
// patch ends the wait, even if it does not change the allocation.
func TestOnUpdatePodEndsWaitWithoutRewrite(t *testing.T) {
	s, pod := refitFixture(t, 40000)
	patch, _ := stubRefitPatch(t, nil)
	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)

	_, refitted := informerUpdates(pod, patch)
	s.onUpdatePod(refitted, refitted)
	assert.Equal(t, len(s.refitWrites), 0)
	assert.Equal(t, trackedUUID(t, s), "GPU-b")
}

// TestOnUpdatePodFollowsMoveBackAfterSettle checks that updates showing the
// old devices are skipped right after the refit, and followed after a
// minute, when another replica must have moved the container back.
func TestOnUpdatePodFollowsMoveBackAfterSettle(t *testing.T) {
	s, pod := refitFixture(t, 40000)
	stubRefitPatch(t, nil)
	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)

	movedBack, _ := informerUpdates(pod, nil)
	running := movedBack.DeepCopy()
	running.Status.Phase = corev1.PodRunning

	s.onUpdatePod(movedBack, running)
	assert.Equal(t, len(s.refitWrites), 1)
	assert.Equal(t, trackedUUID(t, s), "GPU-b")

	uid := k8stypes.UID(refitPodUID)
	write := s.refitWrites[uid]
	write.at = write.at.Add(-refitWriteSettle)
	s.refitWrites[uid] = write
	s.onUpdatePod(movedBack, running)
	assert.Equal(t, len(s.refitWrites), 0)
	assert.Equal(t, trackedUUID(t, s), "GPU-a")
	assert.DeepEqual(t, nodeUsedmem(t, s), map[string]int64{"GPU-a": 20000, "GPU-b": 0})
}

// TestOnUpdatePodPendingRefitDecodeFailureNotRepeated checks that a bad
// allocation is not reported again by updates that don't change it.
func TestOnUpdatePodPendingRefitDecodeFailureNotRepeated(t *testing.T) {
	s, pod := refitFixture(t, 40000)
	stubRefitPatch(t, nil)
	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)

	_, broken := informerUpdates(pod, map[string]string{
		device.SupportDevices[nvidia.NvidiaGPUDevice]: "GPU-b,NVIDIA,bad,30:;",
	})
	broken.Spec.NodeName = refitNode
	running := broken.DeepCopy()
	running.Status.Phase = corev1.PodRunning

	recorder := record.NewFakeRecorder(10)
	s.eventRecorder = recorder
	s.onUpdatePod(broken, running)
	assert.Equal(t, len(recorder.Events), 0)
	assert.Equal(t, len(s.refitWrites), 1)
}

// TestOnUpdatePodOlderUpdateSkipsInitRelease checks that an update older
// than the refit does not run the init release.
func TestOnUpdatePodOlderUpdateSkipsInitRelease(t *testing.T) {
	s, pod, _ := initRefitFixture(t, 20000)
	patch, _ := stubRefitPatch(t, nil)
	request := refitTestRequestFor("GPU-b")
	request.ContainerIndex = 1
	request.ContainerName = "app-0"
	response := s.RefitNumaAllocation(context.Background(), request, validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	afterRefit := map[string]int64{"GPU-a": 5000, "GPU-b": 5000}
	assert.DeepEqual(t, nodeUsedmem(t, s), afterRefit)

	initDone := func(p *corev1.Pod) *corev1.Pod {
		done := p.DeepCopy()
		done.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: "init-0", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
		}}
		return done
	}
	assigned, refitted := informerUpdates(pod, patch)

	s.onUpdatePod(assigned, initDone(assigned))
	pi, _ := s.podManager.GetPod(pod)
	assert.Equal(t, pi.InitContainerResourceReleased, false)
	assert.DeepEqual(t, nodeUsedmem(t, s), afterRefit)

	s.onUpdatePod(initDone(assigned), initDone(refitted))
	pi, _ = s.podManager.GetPod(pod)
	assert.Equal(t, pi.InitContainerResourceReleased, true)
	assert.DeepEqual(t, nodeUsedmem(t, s), afterRefit)
}

// TestOnUpdatePodFollowsInitContainerRefitQuota checks the quota on a
// standby replica: moving the init container off GPU-a raises usage from
// 10000 to 15000.
func TestOnUpdatePodFollowsInitContainerRefitQuota(t *testing.T) {
	resetQuotaManager(t)
	leader, pod, memoryResource := initRefitFixture(t, 20000)
	patch, _ := stubRefitPatch(t, nil)
	response := leader.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	assigned, refitted := informerUpdates(pod, patch)

	standby := standbyReplica()
	standby.onUpdatePod(pod, assigned)
	assert.Equal(t, (*standby.quotaManager.GetResourceQuota()["default"])[memoryResource].Used, int64(10000))

	standby.onUpdatePod(assigned, refitted)
	assert.Equal(t, (*standby.quotaManager.GetResourceQuota()["default"])[memoryResource].Used, int64(15000))
	assert.DeepEqual(t, nodeUsedmem(t, standby), nodeUsedmem(t, leader))
}

// TestOnUpdatePodKeepsDevicesOnUndecodableRewrite checks that an undecodable
// rewrite keeps the cached allocation.
func TestOnUpdatePodKeepsDevicesOnUndecodableRewrite(t *testing.T) {
	_, pod := refitFixture(t, 40000)
	assigned, broken := informerUpdates(pod, map[string]string{
		device.SupportDevices[nvidia.NvidiaGPUDevice]: "GPU-b,NVIDIA,bad,30:;",
	})

	standby := standbyReplica()
	standby.onUpdatePod(pod, assigned)
	standby.onUpdatePod(assigned, broken)
	assert.Equal(t, trackedUUID(t, standby), "GPU-a")
	assert.DeepEqual(t, nodeUsedmem(t, standby), map[string]int64{"GPU-a": 20000, "GPU-b": 0})
}

// TestRemovePodAllocationDropsPendingRefitWrite checks that removing a pod
// does not leave its pending refit write behind.
func TestRemovePodAllocationDropsPendingRefitWrite(t *testing.T) {
	s, pod := refitFixture(t, 40000)
	stubRefitPatch(t, nil)
	response := s.RefitNumaAllocation(context.Background(), refitTestRequestFor("GPU-b"), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	// Not fatal, so the removal below still clears the shared quota usage.
	assert.Check(t, len(s.refitWrites) == 1)

	s.removePodAllocation(pod)
	assert.Equal(t, len(s.refitWrites), 0)
}

func TestAllocationRewritten(t *testing.T) {
	allocated := device.SupportDevices[nvidia.NvidiaGPUDevice]
	pending := device.InRequestDevices[nvidia.NvidiaGPUDevice]
	onGPUA := device.EncodePodSingleDevice(device.PodSingleDevice{{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}})
	onGPUB := device.EncodePodSingleDevice(device.PodSingleDevice{{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 20000, Usedcores: 30}}})
	podOn := func(node string, annotations map[string]string) *corev1.Pod {
		all := map[string]string{}
		if node != "" {
			all[util.AssignedNodeAnnotations] = node
		}
		maps.Copy(all, annotations)
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: all}}
	}

	tests := []struct {
		name          string
		before, after *corev1.Pod
		want          bool
	}{
		{
			name:   "refit on the same node",
			before: podOn(refitNode, map[string]string{allocated: onGPUA}),
			after:  podOn(refitNode, map[string]string{allocated: onGPUB}),
			want:   true,
		},
		{
			name:   "first assignment",
			before: podOn("", nil),
			after:  podOn(refitNode, map[string]string{allocated: onGPUA}),
		},
		{
			name:   "assigned to another node",
			before: podOn(refitNode, map[string]string{allocated: onGPUA}),
			after:  podOn("node-2", map[string]string{allocated: onGPUB}),
		},
		{
			name:   "only the pending entry consumed",
			before: podOn(refitNode, map[string]string{allocated: onGPUA, pending: onGPUA}),
			after:  podOn(refitNode, map[string]string{allocated: onGPUA, pending: ""}),
		},
		{
			name:   "resync",
			before: podOn(refitNode, map[string]string{allocated: onGPUA}),
			after:  podOn(refitNode, map[string]string{allocated: onGPUA}),
		},
		{
			name:   "allocation removed",
			before: podOn(refitNode, map[string]string{allocated: onGPUA}),
			after:  podOn(refitNode, nil),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, allocationRewritten(test.before, test.after), test.want)
		})
	}
}

func TestRefitWritePredates(t *testing.T) {
	write := refitWrite{deviceType: nvidia.NvidiaGPUDevice, containerIndex: 1, replaced: []string{"GPU-a"}}
	on := func(uuid string) device.ContainerDevices {
		return device.ContainerDevices{{UUID: uuid, Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}}
	}

	tests := []struct {
		name      string
		allocated device.PodDevices
		want      bool
	}{
		{
			name:      "still on the replaced devices",
			allocated: device.PodDevices{nvidia.NvidiaGPUDevice: {on("GPU-b"), on("GPU-a")}},
			want:      true,
		},
		{
			name:      "carries the write",
			allocated: device.PodDevices{nvidia.NvidiaGPUDevice: {on("GPU-a"), on("GPU-b")}},
		},
		{
			name:      "moved again by another replica",
			allocated: device.PodDevices{nvidia.NvidiaGPUDevice: {on("GPU-a"), on("GPU-c")}},
		},
		{
			name:      "no entry for the container",
			allocated: device.PodDevices{nvidia.NvidiaGPUDevice: {on("GPU-a")}},
		},
		{
			name:      "no allocation for the device type",
			allocated: device.PodDevices{},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, write.predates(test.allocated), test.want)
		})
	}
}

// legacyRefitFixture tracks a pod whose annotation predates init container
// slots: one completed init and two apps reserving 5000 MiB each, on GPU-b and
// GPU-a. The cache holds the steady state rebuilt from the annotation, as the
// informer paths build it.
func legacyRefitFixture(t *testing.T, gpuBDevmem int64) (*Scheduler, *corev1.Pod) {
	t.Helper()
	reserved := device.PodSingleDevice{
		{{UUID: "GPU-b", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
		{{UUID: "GPU-a", Type: nvidia.NvidiaGPUDevice, Usedmem: 5000, Usedcores: 10}},
	}
	s, pod := phaseAwareRefitFixture(t, []corev1.Container{{Name: "setup"}},
		[]corev1.Container{{Name: "first"}, {Name: "second"}}, reserved, gpuBDevmem, 0)
	raw, err := device.DecodePodDevices(device.SupportDevices, pod.Annotations)
	assert.NilError(t, err)
	device.AlignLegacyInitSlots(pod, raw)
	_, ok := s.podManager.UpdatePodDevice(pod, device.SteadyStateDeviceUsage(pod, raw))
	assert.Equal(t, ok, true)
	assert.DeepEqual(t, nodeUsedmem(t, s), map[string]int64{"GPU-a": 5000, "GPU-b": 5000})
	return s, pod
}

// legacyRefitRequest moves annotation entry 1, the second app, onto GPU-b.
// The device plugin sends the annotation position and names it as if the
// annotation had init container slots.
func legacyRefitRequest() device.NumaRefitRequest {
	request := refitTestRequestFor("GPU-b")
	request.ContainerIndex = 1
	request.ContainerName = "first"
	return request
}

// A refit of a pod whose annotation predates init container slots keeps the
// app reservations after the init release, and a stale update still finds the
// refit by the position it recorded.
func TestRefitNumaAllocationLegacyInitLayout(t *testing.T) {
	s, pod := legacyRefitFixture(t, 40000)
	patch, _ := stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), legacyRefitRequest(), validRefitToken)
	assert.Equal(t, response.Succeeded, true, "refit failed: %s", response.FailureReason)
	entries := strings.Split(patch[device.SupportDevices[nvidia.NvidiaGPUDevice]], device.OnePodMultiContainerSplitSymbol)
	assert.Assert(t, strings.HasPrefix(entries[0], "GPU-b,"), entries[0])
	assert.Assert(t, strings.HasPrefix(entries[1], "GPU-b,"), entries[1])
	assert.DeepEqual(t, nodeUsedmem(t, s), map[string]int64{"GPU-a": 0, "GPU-b": 10000})

	stale, _ := informerUpdates(pod, patch)
	s.onUpdatePod(stale.DeepCopy(), stale)
	assert.Equal(t, len(s.refitWrites), 1)
	assert.DeepEqual(t, nodeUsedmem(t, s), map[string]int64{"GPU-a": 0, "GPU-b": 10000})
}

// The capacity check of a refit counts both app reservations of a legacy
// annotation, so a move that would put 10000 MiB on a 7000 MiB card is refused.
func TestRefitNumaAllocationLegacyInitLayoutCapacity(t *testing.T) {
	s, _ := legacyRefitFixture(t, 7000)
	_, calls := stubRefitPatch(t, nil)

	response := s.RefitNumaAllocation(context.Background(), legacyRefitRequest(), validRefitToken)
	assert.Equal(t, response.Succeeded, false)
	assert.Assert(t, strings.Contains(response.FailureReason, "no allowed device fits"), response.FailureReason)
	assert.Equal(t, *calls, 0)
	assert.DeepEqual(t, nodeUsedmem(t, s), map[string]int64{"GPU-a": 5000, "GPU-b": 5000})
}
