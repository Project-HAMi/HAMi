/*
Copyright 2025 The HAMi Authors.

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
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Bind starts the pod's own Lupine server on the node serving its card, and
// gives it back when the binding fails.
func TestRemoteGPU_BindStartsThePodsServer(t *testing.T) {
	gpuA := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	clientNode := gpulessNode("cpu-1")
	pod := remoteGPUPod("worker", 1, 0)
	failing := remoteGPUPod("failing", 1, 0)
	setupRemoteGPUScheduler(t, gpuA, clientNode, pod, failing)
	t.Setenv("POD_NAMESPACE", "hami")
	s := remoteGPUBindScheduler(t, []*corev1.Node{gpuA, clientNode}, pod, failing)
	servers := func(p *corev1.Pod) []corev1.Pod {
		list, err := client.KubeClient.CoreV1().Pods("hami").List(t.Context(), metav1.ListOptions{LabelSelector: remotegpu.ServerClientLabel + "=" + string(p.UID)})
		assert.NilError(t, err)
		return list.Items
	}

	_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	bound, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name})
	assert.NilError(t, err)
	assert.Equal(t, bound.Error, "")
	started := servers(pod)
	assert.Equal(t, len(started), 1)
	assert.Equal(t, started[0].Spec.NodeName, "gpu-a")
	assert.Equal(t, started[0].Annotations[remotegpu.LupineServerAnno], "10.0.0.5:14834")
	assert.DeepEqual(t, started[0].Spec.Containers[0].Env[0], corev1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "GPU-a"})

	fakeClient, ok := client.KubeClient.(*fake.Clientset)
	assert.Assert(t, ok)
	fakeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "binding" {
			return true, nil, fmt.Errorf("binding refused")
		}
		return false, nil, nil
	})
	_, err = s.Filter(extenderv1.ExtenderArgs{Pod: failing, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	bound, err = s.Bind(extenderv1.ExtenderBindingArgs{PodName: failing.Name, PodNamespace: failing.Namespace, PodUID: failing.UID, Node: clientNode.Name})
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(bound.Error, "binding refused"), bound.Error)
	assert.Equal(t, len(servers(failing)), 0, "the failed bind's server is removed")
}

// With RemoteGPU enabled, a pod that asks for local GPUs only is bound
// without a Lupine server.
func TestRemoteGPU_BindLeavesLocalGPUPodsAlone(t *testing.T) {
	node := gpulessNode("gpu-1")
	pod := remoteGPUPod("local", 0, 0)
	setupRemoteGPUScheduler(t, node, pod)
	t.Setenv("POD_NAMESPACE", "hami")
	s := remoteGPUBindScheduler(t, []*corev1.Node{node}, pod)
	devices := device.PodDevices{
		nvidia.NvidiaGPUDevice:        {{{UUID: "GPU-local", Type: nvidia.NvidiaGPUDevice, Usedmem: 1000}}},
		remotegpu.RemoteGPUCommonWord: {{}},
	}
	s.podManager.AddPodWithRawDevices(pod, node.Name, devices, devices)

	bound, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: node.Name})
	assert.NilError(t, err)
	assert.Equal(t, bound.Error, "")
	servers, err := client.KubeClient.CoreV1().Pods("hami").List(t.Context(), metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(servers.Items), 0)
}

// A pod stored with allocation annotations of its own, say while the webhook
// was down, still has Filter write its allocation, endpoint and card list over
// them, so the server Bind starts uses only what the scheduler allocated.
func TestRemoteGPU_BindIgnoresAllocationThePodWrote(t *testing.T) {
	gpuA := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	clientNode := gpulessNode("cpu-1")
	pod := remoteGPUPod("forged", 1, 0)
	pod.Annotations = map[string]string{
		remotegpu.AllocatedAnnos: device.EncodePodSingleDevice(device.PodSingleDevice{
			{{UUID: "gpu-a/GPU-b", Type: remotegpu.RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100}},
		}),
		remotegpu.LupineServerAnno:  "10.0.0.5:14999",
		remotegpu.ServerDevicesAnno: "GPU-b",
	}
	setupRemoteGPUScheduler(t, gpuA, clientNode, pod)
	t.Setenv("POD_NAMESPACE", "hami")
	s := remoteGPUBindScheduler(t, []*corev1.Node{gpuA, clientNode}, pod)

	_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	bound, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name})
	assert.NilError(t, err)
	assert.Equal(t, bound.Error, "")

	list, err := client.KubeClient.CoreV1().Pods("hami").List(t.Context(), metav1.ListOptions{LabelSelector: remotegpu.ServerClientLabel + "=" + string(pod.UID)})
	assert.NilError(t, err)
	assert.Equal(t, len(list.Items), 1)
	server := list.Items[0]
	assert.Equal(t, server.Annotations[remotegpu.LupineServerAnno], "10.0.0.5:14834")
	assert.DeepEqual(t, server.Spec.Containers[0].Env[0], corev1.EnvVar{Name: "NVIDIA_VISIBLE_DEVICES", Value: "GPU-a"})
}

// A pod that skipped admission can rewrite its annotations after Filter wrote
// them. Bind then starts no server, and the pod is not bound.
func TestRemoteGPU_BindRefusesAnnotationsRewrittenAfterFilter(t *testing.T) {
	gpuA := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000), fleetGPU("GPU-b", 40000)})
	clientNode := gpulessNode("cpu-1")
	pod := remoteGPUPod("rewritten", 1, 0)
	setupRemoteGPUScheduler(t, gpuA, clientNode, pod)
	t.Setenv("POD_NAMESPACE", "hami")
	s := remoteGPUBindScheduler(t, []*corev1.Node{gpuA, clientNode}, pod)

	_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	live, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Get(t.Context(), pod.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Assert(t, live.Annotations[remotegpu.ServerDevicesAnno] != "")
	// Both cards, as if the pod had been given the whole server.
	live.Annotations[remotegpu.AllocatedAnnos] = device.EncodePodSingleDevice(device.PodSingleDevice{{
		{UUID: "gpu-a/GPU-a", Type: remotegpu.RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100},
		{UUID: "gpu-a/GPU-b", Type: remotegpu.RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100},
	}})
	live.Annotations[remotegpu.ServerDevicesAnno] = "GPU-a,GPU-b"
	_, err = client.KubeClient.CoreV1().Pods(pod.Namespace).Update(t.Context(), live, metav1.UpdateOptions{})
	assert.NilError(t, err)

	bound, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name})
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(bound.Error, "no longer holds what the scheduler wrote"), bound.Error)
	list, err := client.KubeClient.CoreV1().Pods("hami").List(t.Context(), metav1.ListOptions{LabelSelector: remotegpu.ServerClientLabel})
	assert.NilError(t, err)
	assert.Equal(t, len(list.Items), 0)
}

// A failed intermediate lock attempt must not discard the Filter booking;
// only the final Bind failure may do that.
func TestRemoteGPU_BindLockRollbackKeepsBookingUntilFinalFailure(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "hami")
	gpuNode := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	clientNode := gpulessNode("cpu-1")
	pod := remoteGPUPod("retry", 1, 0)
	dev := setupRemoteGPUScheduler(t, gpuNode, clientNode, pod)
	s := remoteGPUBindScheduler(t, []*corev1.Node{gpuNode, clientNode}, pod)
	oldRetry := config.NodeLockRetryTimeout
	config.NodeLockRetryTimeout = time.Second
	t.Cleanup(func() { config.NodeLockRetryTimeout = oldRetry })
	mock := &bindLockMockDevice{lockErr: errContention, lockErrOnce: true}
	device.DevicesMap["zz-lock-mock"] = mock

	_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	assert.Check(t, dev.Inspect()[0].Reserved)
	pod.Labels = map[string]string{util.PodGroupLabel: "retry-group"}
	bound, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name})
	assert.NilError(t, err)
	assert.Equal(t, bound.Error, "")
	assert.Check(t, mock.lockCalls.Load() >= 2)
	assert.Check(t, dev.Inspect()[0].Reserved, "the successful retry keeps the GPU booked")
}

func TestRemoteGPU_FinalBindFailureReleasesBooking(t *testing.T) {
	gpuNode := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	clientNode := gpulessNode("cpu-1")
	pod := remoteGPUPod("fail", 1, 0)
	next := remoteGPUPod("next", 1, 0)
	dev := setupRemoteGPUScheduler(t, gpuNode, clientNode, pod, next)
	s := remoteGPUBindScheduler(t, []*corev1.Node{gpuNode, clientNode}, pod, next)
	mock := &bindLockMockDevice{lockErr: errContention}
	device.DevicesMap["zz-lock-mock"] = mock
	_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	first, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Get(t.Context(), pod.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	endpoint := first.Annotations[remotegpu.LupineServerAnno]
	assert.Assert(t, endpoint != "")
	assert.Check(t, dev.Inspect()[0].Reserved)
	result, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name})
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(result.Error, "node lock contention"), result.Error)
	assert.Check(t, !dev.Inspect()[0].Reserved, "terminal failure frees GPU capacity")
	s.removePodAllocation(pod) // Simulate the informer dropping the failed attempt.
	mock.lockErr = nil
	filtered, err := s.Filter(extenderv1.ExtenderArgs{Pod: next, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	assert.DeepEqual(t, *filtered.NodeNames, []string{clientNode.Name})
	other, err := client.KubeClient.CoreV1().Pods(next.Namespace).Get(t.Context(), next.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, other.Annotations[remotegpu.LupineServerAnno], endpoint, "the failed Pod's endpoint is reusable")
}

// Start hands the pool the scheduler's Pod informer. From then on a placed pod
// keeps its card and a deleted one gives it back through that cache alone: a
// refresh forced by a refused pod must not list pods from the API server.
func TestRemoteGPU_PoolReadsTheSchedulersPodInformer(t *testing.T) {
	gpuNode := lupineServerNode("gpu-a", "127.0.0.1", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	clientNode := gpulessNode("cpu-1")
	pod := remoteGPUPod("first", 1, 0)
	next := remoteGPUPod("next", 1, 0)
	setupRemoteGPUScheduler(t, gpuNode, clientNode, pod, next)
	previousLeaderElect := config.LeaderElect
	config.LeaderElect = false
	t.Cleanup(func() { config.LeaderElect = previousLeaderElect })
	s := NewScheduler()
	assert.NilError(t, s.Start())
	t.Cleanup(s.Stop)
	s.register(labels.Everything())

	fakeClient, ok := client.KubeClient.(*fake.Clientset)
	assert.Assert(t, ok)
	fakeClient.ClearActions()
	fits := func(p *corev1.Pod) bool {
		res, err := s.Filter(extenderv1.ExtenderArgs{Pod: p, NodeNames: &[]string{clientNode.Name}})
		assert.NilError(t, err)
		return res.NodeNames != nil && len(*res.NodeNames) == 1
	}

	assert.Assert(t, fits(pod))
	pods := client.KubeClient.CoreV1().Pods(pod.Namespace)
	placed, err := pods.Get(t.Context(), pod.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	placed.Spec.NodeName = clientNode.Name
	_, err = pods.Update(t.Context(), placed, metav1.UpdateOptions{})
	assert.NilError(t, err)
	// Past the pool's rate limit, so that the refusal reads a cache that has
	// the placement, and drops the booking for it.
	time.Sleep(1100 * time.Millisecond)
	assert.Assert(t, !fits(next), "the placed pod holds the only card")

	assert.NilError(t, pods.Delete(t.Context(), pod.Name, metav1.DeleteOptions{}))
	deadline := time.Now().Add(20 * time.Second)
	for !fits(next) {
		assert.Assert(t, time.Now().Before(deadline), "the deleted pod still holds the card")
		time.Sleep(100 * time.Millisecond)
	}
	for _, action := range fakeClient.Actions() {
		assert.Assert(t, !action.Matches("list", "pods"), "the pool listed pods from the API server")
	}
}

// A failed Bind call does not prove the pod is unbound: the binding can be
// stored and only the response lost. The booking is then what keeps the card,
// since a stalled informer may never show the pod placed.
func TestRemoteGPU_FailedBindCallKeepsTheCardOfABoundPod(t *testing.T) {
	for _, stored := range []bool{true, false} {
		t.Run(fmt.Sprintf("binding stored=%v", stored), func(t *testing.T) {
			t.Setenv("POD_NAMESPACE", "hami")
			gpuNode := lupineServerNode("gpu-a", "127.0.0.1", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
			clientNode := gpulessNode("cpu-1")
			pod := remoteGPUPod("lost", 1, 0)
			dev := setupRemoteGPUScheduler(t, gpuNode, clientNode, pod)
			s := remoteGPUBindScheduler(t, []*corev1.Node{gpuNode, clientNode}, pod)
			fakeClient, ok := client.KubeClient.(*fake.Clientset)
			assert.Assert(t, ok)
			fakeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetSubresource() != "binding" {
					return false, nil, nil
				}
				if stored {
					resource := corev1.SchemeGroupVersion.WithResource("pods")
					obj, err := fakeClient.Tracker().Get(resource, pod.Namespace, pod.Name)
					assert.NilError(t, err)
					bound, ok := obj.(*corev1.Pod)
					assert.Assert(t, ok)
					bound.Spec.NodeName = clientNode.Name
					assert.NilError(t, fakeClient.Tracker().Update(resource, bound, pod.Namespace))
				}
				return true, nil, errors.New("connection reset")
			})

			_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
			assert.NilError(t, err)
			result, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name})
			assert.NilError(t, err)
			assert.Assert(t, result.Error != "")
			assert.Equal(t, dev.Inspect()[0].Reserved, stored)
		})
	}
}

// slowLockDevice makes Bind wait on its node lock past heldTTL.
type slowLockDevice struct{ bindLockMockDevice }

func (*slowLockDevice) LockNode(_ *corev1.Node, _ *corev1.Pod) error {
	time.Sleep(time.Minute)
	return nil
}

// A pod whose Bind outlasted heldTTL keeps its card until the pod list shows
// it bound, so the next pod is not given the same card.
func TestRemoteGPU_SlowBindKeepsTheCard(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "hami")
	synctest.Test(t, func(t *testing.T) {
		gpuNode := lupineServerNode("gpu-a", "127.0.0.1", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
		clientNode := gpulessNode("cpu-1")
		pod := remoteGPUPod("slow", 1, 0)
		next := remoteGPUPod("next", 1, 0)
		setupRemoteGPUScheduler(t, gpuNode, clientNode, pod, next)
		s := remoteGPUBindScheduler(t, []*corev1.Node{gpuNode, clientNode}, pod, next)
		device.DevicesMap["zz-slow-lock"] = &slowLockDevice{}
		fakeClient, ok := client.KubeClient.(*fake.Clientset)
		assert.Assert(t, ok)
		// The binding succeeds, but the pod list has not caught up with it.
		fakeClient.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return action.GetSubresource() == "binding", nil, nil
		})

		_, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
		assert.NilError(t, err)
		bound, err := s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name})
		assert.NilError(t, err)
		assert.Equal(t, bound.Error, "")
		s.removePodAllocation(pod) // Leave the booking as the only holder of the card.

		filtered, err := s.Filter(extenderv1.ExtenderArgs{Pod: next, NodeNames: &[]string{clientNode.Name}})
		assert.NilError(t, err)
		assert.Assert(t, filtered.NodeNames == nil || len(*filtered.NodeNames) == 0, "the bound pod keeps its card")
	})
}

// These tests drive the real scoring path (buildNodeUsage -> calcScore ->
// fitInDevices -> Fit -> AddResourceUsage) with only the apiserver faked, so
// they cover the seams a package-local unit test cannot: DeviceVendor keying,
// request-type matching in getNodeResources, the DevicesMap lookup in
// fitInDevices, and the device-ID round trip after Fit.

func setupRemoteGPUScheduler(t *testing.T, objects ...runtime.Object) *remotegpu.RemoteGPUDevices {
	t.Helper()

	prevClient := client.KubeClient
	prevMap := device.DevicesMap
	prevPolicy := device.GPUSchedulerPolicy
	prevInReq := device.InRequestDevices
	prevSupport := device.SupportDevices
	prevHandshake := util.HandshakeAnnos
	prevCount, prevMemory := remotegpu.RemoteGPUResourceCount, remotegpu.RemoteGPUResourceMemory
	prevLib, prevClientImage := remotegpu.RemoteGPULibImage, remotegpu.RemoteGPUClientImage
	prevSession := remotegpu.RemoteGPUSessionImage
	prevSecrets := remotegpu.RemoteGPUSessionImagePullSecrets
	t.Cleanup(func() {
		client.KubeClient = prevClient
		device.DevicesMap = prevMap
		device.GPUSchedulerPolicy = prevPolicy
		device.InRequestDevices = prevInReq
		device.SupportDevices = prevSupport
		util.HandshakeAnnos = prevHandshake
		remotegpu.RemoteGPUResourceCount, remotegpu.RemoteGPUResourceMemory = prevCount, prevMemory
		remotegpu.RemoteGPULibImage, remotegpu.RemoteGPUClientImage = prevLib, prevClientImage
		remotegpu.RemoteGPUSessionImage = prevSession
		remotegpu.RemoteGPUSessionImagePullSecrets = prevSecrets
	})

	client.KubeClient = fake.NewClientset(objects...)
	device.InRequestDevices = map[string]string{}
	device.SupportDevices = map[string]string{}
	util.HandshakeAnnos = map[string]string{}
	device.GPUSchedulerPolicy = util.GPUSchedulerPolicyBinpack.String()

	dev := remotegpu.InitRemoteGPUDevice(remotegpu.RemoteGPUConfig{
		ResourceCountName:  "nvidia.com/remote-gpu",
		ResourceMemoryName: "nvidia.com/remote-gpu-memory",
		DefaultPort:        remotegpu.DefaultLupinePort,
		Server:             remotegpu.ServerConfig{Image: "lupine-server:test"},
	})
	device.DevicesMap = map[string]device.Devices{dev.CommonWord(): dev}
	return dev
}

func lupineServerNode(name, ip string, gpus []*device.DeviceInfo) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      map[string]string{remotegpu.LupineServerLabel: ""},
			Annotations: map[string]string{"hami.io/node-nvidia-register": device.MarshalNodeDevices(gpus)},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
			Conditions: []corev1.NodeCondition{{
				Type:   corev1.NodeReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func gpulessNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

// A lupine node's device plugin registers in remote mode, which is what tells
// both backends the card belongs to the fleet rather than to the node.
func fleetGPU(uuid string, mem int64) *device.DeviceInfo {
	return &device.DeviceInfo{
		ID: uuid, Count: 10, Devmem: mem, Devcore: 100,
		Type: "NVIDIA-A100-SXM4-40GB", Health: true, Mode: nvidia.RemoteMode,
	}
}

func remoteGPUContainer(name string, cards, mem int64) corev1.Container {
	limits := corev1.ResourceList{
		"nvidia.com/remote-gpu": *resource.NewQuantity(cards, resource.DecimalSI),
	}
	if mem > 0 {
		limits["nvidia.com/remote-gpu-memory"] = *resource.NewQuantity(mem, resource.DecimalSI)
	}
	return corev1.Container{
		Name:      name,
		Resources: corev1.ResourceRequirements{Limits: limits},
	}
}

func remoteGPUPod(name string, cards, mem int64) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: k8stypes.UID("uid-" + name)},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{remoteGPUContainer("app", cards, mem)},
		},
	}
}

// nodeUsageFor builds the scheduler's per-node view exactly the way register()
// does, so the DeviceVendor key the backend sets is the one scoring reads back.
func nodeUsageFor(t *testing.T, dev *remotegpu.RemoteGPUDevices, node *corev1.Node, task *corev1.Pod) *NodeUsage {
	t.Helper()
	infos, err := dev.GetNodeDevices(*node)
	assert.NilError(t, err)
	nodeInfo := &device.NodeInfo{ID: node.Name, Node: node, Devices: map[string][]device.DeviceInfo{}}
	for _, info := range infos {
		nodeInfo.Devices[info.DeviceVendor] = append(nodeInfo.Devices[info.DeviceVendor], *info)
	}
	return buildNodeUsage(nodeInfo, task)
}

// remoteGPUBindScheduler wires the same caches Bind uses in production. The
// informer stores are deliberately populated directly: these tests exercise
// scheduling logic, not informer delivery.
func remoteGPUBindScheduler(t *testing.T, nodes []*corev1.Node, pods ...*corev1.Pod) *Scheduler {
	t.Helper()

	s := NewScheduler()
	s.kubeClient = client.KubeClient
	factory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	s.eventRecorder = record.NewFakeRecorder(20)
	nodeIndexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	podIndexer := factory.Core().V1().Pods().Informer().GetIndexer()
	for _, node := range nodes {
		assert.NilError(t, nodeIndexer.Add(node))
	}
	for _, pod := range pods {
		assert.NilError(t, podIndexer.Add(pod))
	}
	s.register(labels.Everything())
	return s
}

// A pod asking for a remote GPU must be placeable on a node that owns no GPU,
// and the lupine server node must not be offered as a host for it.
func TestRemoteGPU_GPUlessNodeFitsAndLupineNodeDoesNot(t *testing.T) {
	lupine := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{
		fleetGPU("GPU-aaa", 40000), fleetGPU("GPU-bbb", 40000),
	})
	dev := setupRemoteGPUScheduler(t, lupine, gpulessNode("cpu-1"), gpulessNode("cpu-2"))

	// Zero devices rather than an error: register() prunes a stale cache entry
	// only on a successful empty result, so a node that becomes a lupine server
	// stops offering the pool instead of keeping whatever it last advertised.
	served, err := dev.GetNodeDevices(*lupine)
	assert.NilError(t, err)
	assert.Equal(t, len(served), 0, "the lupine server node must not host client pods")

	task := remoteGPUPod("client", 2, 2000)
	nodes := map[string]*NodeUsage{
		"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task),
		"cpu-2": nodeUsageFor(t, dev, gpulessNode("cpu-2"), task),
	}
	// Both GPU-less nodes see the same fleet.
	assert.Equal(t, len(nodes["cpu-1"].Devices.DeviceLists), 2)

	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	assert.Equal(t, reqs[0]["RemoteGPU"].Nums, int64(2), "GenerateResourceRequests must reach Resourcereqs")

	s := NewScheduler()
	failed := map[string]string{}
	scores, err := s.calcScore(&nodes, reqs, task, failed)
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 2, "every GPU-less node is a candidate")

	best := scores.NodeList[0]
	allocated := best.Devices["RemoteGPU"]
	assert.Equal(t, len(allocated), 1, "one container")
	assert.Equal(t, len(allocated[0]), 2, "two whole cards")
	assert.Equal(t, allocated[0][0].UUID, "gpu-a/GPU-aaa")
	assert.Equal(t, allocated[0][0].Usedmem, int64(40000), "whole card, not the 2000 requested")

	annos := map[string]string{}
	dev.PatchAnnotations(task, &annos, best.Devices)
	assert.Equal(t, annos["hami.io/lupine-endpoint"], "10.0.0.5:14834")
	assert.Assert(t, annos["hami.io/remote-gpu-devices-allocated"] != "")
}

func TestRemoteGPU_ServerPoolSelectorFiltersLupineServers(t *testing.T) {
	training := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	inference := lupineServerNode("gpu-b", "10.0.0.6", []*device.DeviceInfo{fleetGPU("GPU-b", 40000)})
	training.Labels["gpu-pool"] = "training"
	inference.Labels["gpu-pool"] = "inference"
	dev := setupRemoteGPUScheduler(t, training, inference, gpulessNode("cpu-1"))

	task := remoteGPUPod("client", 1, 0)
	task.Annotations = map[string]string{remotegpu.LupineServerSelectorAnno: "gpu-pool=inference"}
	nodes := map[string]*NodeUsage{"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task)}
	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	scores, err := NewScheduler().calcScore(&nodes, reqs, task, map[string]string{})
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 1)
	allocated := scores.NodeList[0].Devices[remotegpu.RemoteGPUCommonWord]
	assert.Equal(t, allocated[0][0].UUID, "gpu-b/GPU-b")

	task.Annotations[remotegpu.LupineServerSelectorAnno] = "gpu-pool=missing"
	failed := map[string]string{}
	scores, err = NewScheduler().calcScore(&nodes, reqs, task, failed)
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 0)
	assert.Assert(t, strings.Contains(failed["cpu-1"], "no Lupine server matches"), failed["cpu-1"])
}

// A server can leave a selected pool after Filter has reserved it. Bind must
// reject that stale reservation and return only that Pod's booking, otherwise
// its whole Lupine server remains unavailable until the held-booking TTL.
func TestRemoteGPU_BindSelectorMismatchReleasesOnlyRejectedPodsBooking(t *testing.T) {
	gpuA := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	gpuB := lupineServerNode("gpu-b", "10.0.0.6", []*device.DeviceInfo{fleetGPU("GPU-b", 40000)})
	gpuA.Labels["gpu-pool"] = "inference"
	gpuB.Labels["gpu-pool"] = "other"
	clientNode := gpulessNode("cpu-1")
	pod := remoteGPUPod("selected", 1, 0)
	pod.Annotations = map[string]string{remotegpu.LupineServerSelectorAnno: "gpu-pool=inference"}
	dev := setupRemoteGPUScheduler(t, gpuA, gpuB, clientNode, pod)
	s := remoteGPUBindScheduler(t, []*corev1.Node{gpuA, gpuB, clientNode}, pod)

	filtered, err := s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	assert.DeepEqual(t, *filtered.NodeNames, []string{clientNode.Name})

	// Keep a different Pod's booking on gpu-b. Bind must not release it while
	// rolling back the rejected Pod's gpu-a reservation.
	other := remoteGPUPod("other", 1, 0)
	otherAllocation := device.PodDevices{remotegpu.RemoteGPUCommonWord: device.PodSingleDevice{
		device.ContainerDevices{{UUID: "gpu-b/GPU-b", Type: remotegpu.RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100}},
	}}
	dev.PatchAnnotations(other, &map[string]string{}, otherAllocation)

	// A normal booking-conflict retry forces a pool refresh without waiting for
	// its 15-second TTL. It observes gpu-a's label change just as production
	// does after a refresh.
	changed := gpuA.DeepCopy()
	changed.Labels["gpu-pool"] = "changed"
	_, err = client.KubeClient.CoreV1().Nodes().Update(t.Context(), changed, metav1.UpdateOptions{})
	assert.NilError(t, err)
	refresher := remoteGPUPod("refresher", 1, 0)
	refreshNodes := map[string]*NodeUsage{clientNode.Name: nodeUsageFor(t, dev, clientNode, refresher)}
	refreshReqs, err := device.Resourcereqs(refresher)
	assert.NilError(t, err)
	_, err = s.calcScore(&refreshNodes, refreshReqs, refresher, map[string]string{})
	assert.NilError(t, err)

	bound, err := s.Bind(extenderv1.ExtenderBindingArgs{
		PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: clientNode.Name,
	})
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(bound.Error, "reserved Lupine server"), bound.Error)

	// gpu-a is immediately available to a matching new request, proving the
	// rejected Pod's booking was released.
	available := remoteGPUPod("available", 1, 0)
	available.Annotations = map[string]string{remotegpu.LupineServerSelectorAnno: "gpu-pool=changed"}
	availableNodes := map[string]*NodeUsage{clientNode.Name: nodeUsageFor(t, dev, clientNode, available)}
	availableReqs, err := device.Resourcereqs(available)
	assert.NilError(t, err)
	availableScores, err := s.calcScore(&availableNodes, availableReqs, available, map[string]string{})
	assert.NilError(t, err)
	assert.Equal(t, len(availableScores.NodeList), 1)

	// gpu-b remains unavailable because it belongs to the other Pod, not the
	// rejected one.
	reserved := remoteGPUPod("reserved", 1, 0)
	reserved.Annotations = map[string]string{remotegpu.LupineServerSelectorAnno: "gpu-pool=other"}
	reservedNodes := map[string]*NodeUsage{clientNode.Name: nodeUsageFor(t, dev, clientNode, reserved)}
	reservedReqs, err := device.Resourcereqs(reserved)
	assert.NilError(t, err)
	reservedScores, err := s.calcScore(&reservedNodes, reservedReqs, reserved, map[string]string{})
	assert.NilError(t, err)
	assert.Equal(t, len(reservedScores.NodeList), 0)
}

// When Filter fails to patch pod annotations, any RemoteGPU reservation made
// for that pod must be rolled back immediately so that another pod can acquire
// the server's cards without waiting for heldTTL.
func TestRemoteGPU_FilterAnnotationPatchFailureReleasesReservation(t *testing.T) {
	gpuA := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	gpuB := lupineServerNode("gpu-b", "10.0.0.6", []*device.DeviceInfo{fleetGPU("GPU-b", 40000)})
	clientNode := gpulessNode("cpu-1")
	podA := remoteGPUPod("pod-a", 1, 0)
	podB := remoteGPUPod("pod-b", 1, 0)
	other := remoteGPUPod("other", 1, 0)

	dev := setupRemoteGPUScheduler(t, gpuA, gpuB, clientNode, podA, podB, other)
	s := remoteGPUBindScheduler(t, []*corev1.Node{gpuA, gpuB, clientNode}, podA, podB, other)

	// Hold gpu-b for other pod to verify targeted cleanup does not release
	// reservations of other pods.
	otherAllocation := device.PodDevices{remotegpu.RemoteGPUCommonWord: device.PodSingleDevice{
		device.ContainerDevices{{UUID: "gpu-b/GPU-b", Type: remotegpu.RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100}},
	}}
	dev.PatchAnnotations(other, &map[string]string{}, otherAllocation)

	fakeClient, ok := client.KubeClient.(*fake.Clientset)
	assert.Assert(t, ok)
	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchAction, ok := action.(k8stesting.PatchAction)
		if !ok {
			return false, nil, nil
		}
		if patchAction.GetName() == podA.Name {
			return true, nil, fmt.Errorf("injected annotation patch error")
		}
		return false, nil, nil
	})

	filtered, err := s.Filter(extenderv1.ExtenderArgs{Pod: podA, NodeNames: &[]string{clientNode.Name}})
	assert.Assert(t, err != nil, "Filter must fail when annotation patch fails")
	assert.Assert(t, filtered == nil)

	// gpu-a must NOT remain reserved by the failed podA.
	for _, pDev := range dev.Inspect() {
		if pDev.Device.ID == "gpu-a/GPU-a" {
			assert.Assert(t, !pDev.Reserved, "failed Filter patch must not leave card reserved")
		}
		if pDev.Device.ID == "gpu-b/GPU-b" {
			assert.Assert(t, pDev.Reserved, "other pod's reservation on gpu-b must remain intact")
		}
	}

	// podB must be able to immediately acquire gpu-a during Filter.
	filteredB, errB := s.Filter(extenderv1.ExtenderArgs{Pod: podB, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, errB)
	assert.DeepEqual(t, *filteredB.NodeNames, []string{clientNode.Name})
}

// Two lupine servers with one free card each must not satisfy a two-card
// request: the client holds a single connection to a single server.
func TestRemoteGPU_AllocationNeverSpansTwoServers(t *testing.T) {
	dev := setupRemoteGPUScheduler(t,
		lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)}),
		lupineServerNode("gpu-b", "10.0.0.6", []*device.DeviceInfo{fleetGPU("GPU-bbb", 40000)}),
		gpulessNode("cpu-1"),
	)

	task := remoteGPUPod("client", 2, 2000)
	nodes := map[string]*NodeUsage{"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task)}
	assert.Equal(t, len(nodes["cpu-1"].Devices.DeviceLists), 2, "fleet has two free cards overall")

	s := NewScheduler()
	failed := map[string]string{}
	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	scores, err := s.calcScore(&nodes, reqs, task, failed)
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 0, "two cards on two servers must not be combined")
	assert.Assert(t, failed["cpu-1"] != "")
}

// A multi-container pod owns one whole lupine server. Later containers reuse
// that ownership rather than moving to another otherwise-free server.
func TestRemoteGPU_MultiContainerAllocationNeverSpansTwoServers(t *testing.T) {
	dev := setupRemoteGPUScheduler(t,
		lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)}),
		lupineServerNode("gpu-b", "10.0.0.6", []*device.DeviceInfo{fleetGPU("GPU-bbb", 40000)}),
		gpulessNode("cpu-1"),
	)

	task := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: "default", UID: k8stypes.UID("uid-client")},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app1",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"nvidia.com/remote-gpu": *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
				{
					Name: "app2",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"nvidia.com/remote-gpu": *resource.NewQuantity(1, resource.DecimalSI),
						},
					},
				},
			},
		},
	}
	nodes := map[string]*NodeUsage{"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task)}
	assert.Equal(t, len(nodes["cpu-1"].Devices.DeviceLists), 2, "fleet has two free cards overall")

	s := NewScheduler()
	failed := map[string]string{}
	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	scores, err := s.calcScore(&nodes, reqs, task, failed)
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 1)
	allocated := scores.NodeList[0].Devices[remotegpu.RemoteGPUCommonWord]
	assert.Equal(t, len(allocated), 2, "two containers")
	assert.Equal(t, allocated[0][0].UUID, "gpu-a/GPU-aaa")
	assert.Equal(t, allocated[1][0].UUID, "gpu-a/GPU-aaa")
}

// The first request fits gpu-a, but the pod as a whole only fits gpu-b. Both
// orders must select gpu-b rather than making placement depend on list order.
func TestRemoteGPU_ServerSelectionIsContainerOrderIndependent(t *testing.T) {
	orders := []struct {
		name       string
		containers []corev1.Container
	}{
		{
			name: "unconstrained first",
			containers: []corev1.Container{
				remoteGPUContainer("small", 1, 0),
				remoteGPUContainer("large", 1, 60000),
			},
		},
		{
			name: "memory constrained first",
			containers: []corev1.Container{
				remoteGPUContainer("large", 1, 60000),
				remoteGPUContainer("small", 1, 0),
			},
		},
	}

	for _, tt := range orders {
		t.Run(tt.name, func(t *testing.T) {
			dev := setupRemoteGPUScheduler(t,
				lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)}),
				lupineServerNode("gpu-b", "10.0.0.6", []*device.DeviceInfo{fleetGPU("GPU-bbb", 80000)}),
				gpulessNode("cpu-1"),
			)
			task := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: "default", UID: k8stypes.UID("uid-client")},
				Spec:       corev1.PodSpec{Containers: tt.containers},
			}
			nodes := map[string]*NodeUsage{"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task)}
			reqs, err := device.Resourcereqs(task)
			assert.NilError(t, err)
			scores, err := NewScheduler().calcScore(&nodes, reqs, task, map[string]string{})
			assert.NilError(t, err)
			if len(scores.NodeList) != 1 {
				t.Fatalf("got %d fitting nodes, want 1", len(scores.NodeList))
			}
			for _, ctrDevices := range scores.NodeList[0].Devices[remotegpu.RemoteGPUCommonWord] {
				if len(ctrDevices) == 0 {
					t.Fatal("requesting container received no RemoteGPU allocation")
				}
				assert.Equal(t, ctrDevices[0].UUID, "gpu-b/GPU-bbb")
			}
		})
	}
}

// An ordinary init container, a native sidecar, and an app container each rule
// out a different server. Only gpu-d satisfies every request independently.
func TestRemoteGPU_ServerSelectionIncludesInitSidecarAndAppContainers(t *testing.T) {
	dev := setupRemoteGPUScheduler(t,
		lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{
			fleetGPU("GPU-a1", 80000), fleetGPU("GPU-a2", 40000),
		}),
		lupineServerNode("gpu-b", "10.0.0.6", []*device.DeviceInfo{
			fleetGPU("GPU-b1", 80000), fleetGPU("GPU-b2", 20000), fleetGPU("GPU-b3", 20000),
		}),
		lupineServerNode("gpu-c", "10.0.0.7", []*device.DeviceInfo{
			fleetGPU("GPU-c1", 50000), fleetGPU("GPU-c2", 40000), fleetGPU("GPU-c3", 20000),
		}),
		lupineServerNode("gpu-d", "10.0.0.8", []*device.DeviceInfo{
			fleetGPU("GPU-d1", 80000), fleetGPU("GPU-d2", 40000), fleetGPU("GPU-d3", 20000),
		}),
		gpulessNode("cpu-1"),
	)
	always := corev1.ContainerRestartPolicyAlways
	task := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: "default", UID: k8stypes.UID("uid-client")},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				remoteGPUContainer("first-init", 1, 0),
				remoteGPUContainer("later-init", 3, 10000),
				remoteGPUContainer("sidecar", 2, 30000),
			},
			Containers: []corev1.Container{remoteGPUContainer("app", 1, 60000)},
		},
	}
	task.Spec.InitContainers[2].RestartPolicy = &always
	nodes := map[string]*NodeUsage{"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task)}
	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	scores, err := NewScheduler().calcScore(&nodes, reqs, task, map[string]string{})
	assert.NilError(t, err)
	if len(scores.NodeList) != 1 {
		t.Fatalf("got %d fitting nodes, want 1", len(scores.NodeList))
	}
	allocated := scores.NodeList[0].Devices[remotegpu.RemoteGPUCommonWord]
	assert.Equal(t, len(allocated), 4)
	for i, ctrDevices := range allocated {
		assert.Equal(t, len(ctrDevices), []int{1, 3, 2, 1}[i], "each container gets the cards it asked for")
		for _, d := range ctrDevices {
			assert.Assert(t, strings.HasPrefix(d.UUID, "gpu-d/"))
		}
	}
}

// The card held by a pod that landed on another client node is invisible to
// this node's usage view. Without the cluster-wide reservation read, both
// nodes would hand out the same card.
func TestRemoteGPU_ReservationBlocksSecondClientNode(t *testing.T) {
	held := device.EncodePodSingleDevice(device.PodSingleDevice{
		device.ContainerDevices{{
			UUID: "gpu-a/GPU-aaa", Type: "RemoteGPU", Usedmem: 40000, Usedcores: 100,
		}},
	})
	running := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "first", Namespace: "default",
			Annotations: map[string]string{"hami.io/remote-gpu-devices-allocated": held},
		},
		Spec:   corev1.PodSpec{NodeName: "cpu-1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	dev := setupRemoteGPUScheduler(t,
		lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)}),
		gpulessNode("cpu-1"), gpulessNode("cpu-2"), running,
	)

	task := remoteGPUPod("second", 1, 2000)
	nodes := map[string]*NodeUsage{
		"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task),
		"cpu-2": nodeUsageFor(t, dev, gpulessNode("cpu-2"), task),
	}

	s := NewScheduler()
	failed := map[string]string{}
	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	scores, err := s.calcScore(&nodes, reqs, task, failed)
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 0, "the only card is already held by another pod")
	assert.Assert(t, failed["cpu-2"] != "", "the holder landed on cpu-1, yet cpu-2 must also be refused")
}

// A finished pod releases its card back to the fleet.
func TestRemoteGPU_FinishedPodReleasesCard(t *testing.T) {
	held := device.EncodePodSingleDevice(device.PodSingleDevice{
		device.ContainerDevices{{UUID: "gpu-a/GPU-aaa", Type: "RemoteGPU", Usedmem: 40000, Usedcores: 100}},
	})
	done := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "first", Namespace: "default",
			Annotations: map[string]string{"hami.io/remote-gpu-devices-allocated": held},
		},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
	}
	dev := setupRemoteGPUScheduler(t,
		lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)}),
		gpulessNode("cpu-1"), done,
	)

	task := remoteGPUPod("second", 1, 2000)
	nodes := map[string]*NodeUsage{"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task)}

	s := NewScheduler()
	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	scores, err := s.calcScore(&nodes, reqs, task, map[string]string{})
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 1)
}

// register() is what actually populates the scheduler cache in production.
// Run it rather than hand-building NodeInfo, so the DeviceVendor key and the
// CheckHealth contract are exercised on the real path.
func TestRemoteGPU_RegisterPopulatesClientNodesOnly(t *testing.T) {
	lupine := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{
		fleetGPU("GPU-aaa", 40000), fleetGPU("GPU-bbb", 40000),
	})
	cpu1, cpu2 := gpulessNode("cpu-1"), gpulessNode("cpu-2")
	setupRemoteGPUScheduler(t, lupine, cpu1, cpu2)

	s := NewScheduler()
	s.kubeClient = client.KubeClient
	factory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	for _, n := range []*corev1.Node{lupine, cpu1, cpu2} {
		assert.NilError(t, indexer.Add(n))
	}

	s.register(labels.Everything())

	for _, name := range []string{"cpu-1", "cpu-2"} {
		info, err := s.GetNode(name)
		assert.NilError(t, err, "GPU-less node must be registered as a remote-gpu host")
		assert.Equal(t, len(info.Devices["RemoteGPU"]), 2, "node %s sees the whole fleet", name)
		assert.Equal(t, info.Devices["RemoteGPU"][0].ID, "gpu-a/GPU-aaa")
	}

	_, err := s.GetNode("gpu-a")
	assert.Assert(t, err != nil, "the lupine server node must not enter the cache as a client host")
}

func TestRemoteGPU_PendingBookingUsesInitPeak(t *testing.T) {
	resetQuotaManager(t)
	server := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)})
	a, b := gpulessNode("cpu-1"), gpulessNode("cpu-2")
	first := remoteGPUPod("first", 1, 5000)
	first.Spec.InitContainers = []corev1.Container{remoteGPUContainer("warmup", 1, 30000)}
	large, exact := remoteGPUPod("large", 1, 10001), remoteGPUPod("exact", 1, 10000)
	setupRemoteGPUScheduler(t, server, a, b, first, large, exact)
	remotegpu.RemoteGPULibImage = "projecthami/hami:test"
	s := remoteGPUBindScheduler(t, []*corev1.Node{server, a, b}, first, large, exact)

	// Before Bind, the other client must see 40000 - max(30000, 5000) MiB free.
	assert.Assert(t, filterOn(t, s, first, a.Name))
	assert.Assert(t, !filterOn(t, s, large, b.Name))
	assert.Assert(t, filterOn(t, s, exact, b.Name))
}

// A Lupine server pod is created on the server's node directly, so
// kube-scheduler never checks that node for the client pod and a cordon there
// has to be applied by the fleet.
func TestRemoteGPU_CordonedServerGetsNoNewPods(t *testing.T) {
	cordoned := lupineServerNode("gpu-a", "127.0.0.1", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	cordoned.Spec.Unschedulable = true
	open := lupineServerNode("gpu-b", "127.0.0.1", []*device.DeviceInfo{fleetGPU("GPU-b", 40000)})
	clientNode := gpulessNode("cpu-1")
	first, second := remoteGPUPod("first", 1, 0), remoteGPUPod("second", 1, 0)
	setupRemoteGPUScheduler(t, cordoned, open, clientNode, first, second)
	s := remoteGPUBindScheduler(t, []*corev1.Node{cordoned, open, clientNode}, first, second)

	res, err := s.Filter(extenderv1.ExtenderArgs{Pod: first, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	assert.Assert(t, res.NodeNames != nil, "%v", res.FailedNodes)
	placed, err := client.KubeClient.CoreV1().Pods(first.Namespace).Get(t.Context(), first.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(placed.Annotations[remotegpu.AllocatedAnnos], "gpu-b/GPU-b"),
		"the pod must go to the open server, got %s", placed.Annotations[remotegpu.AllocatedAnnos])

	res, err = s.Filter(extenderv1.ExtenderArgs{Pod: second, NodeNames: &[]string{clientNode.Name}})
	assert.NilError(t, err)
	assert.Assert(t, res.NodeNames == nil, "only the cordoned server has a free card")
}

// A card too small for the request is filtered out even though allocation is
// whole-card.
func TestRemoteGPU_MemoryRequestFiltersCards(t *testing.T) {
	dev := setupRemoteGPUScheduler(t,
		lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-small", 1000)}),
		gpulessNode("cpu-1"),
	)

	task := remoteGPUPod("client", 1, 40000)
	nodes := map[string]*NodeUsage{"cpu-1": nodeUsageFor(t, dev, gpulessNode("cpu-1"), task)}

	s := NewScheduler()
	failed := map[string]string{}
	reqs, err := device.Resourcereqs(task)
	assert.NilError(t, err)
	scores, err := s.calcScore(&nodes, reqs, task, failed)
	assert.NilError(t, err)
	assert.Equal(t, len(scores.NodeList), 0)
	assert.Assert(t, failed["cpu-1"] != "")
}

func TestRequestsDevice(t *testing.T) {
	reqs := device.PodDeviceRequests{
		{"NVIDIA": device.ContainerDeviceRequest{Nums: 1}},
		{remotegpu.RemoteGPUCommonWord: device.ContainerDeviceRequest{Nums: 1}},
	}
	assert.Assert(t, requestsDevice(reqs, remotegpu.RemoteGPUCommonWord))
	assert.Assert(t, !requestsDevice(reqs[:1], remotegpu.RemoteGPUCommonWord))
	assert.Assert(t, !requestsDevice(nil, remotegpu.RemoteGPUCommonWord))
}

// A pod on one client node shares a card by memory, and a second pod on
// another client node is placed on the same card for the memory left.
func TestRemoteGPU_PodsOnTwoClientNodesShareACard(t *testing.T) {
	held := device.EncodePodSingleDevice(device.PodSingleDevice{
		device.ContainerDevices{{UUID: "gpu-a/GPU-aaa", Type: "RemoteGPU", Usedmem: 30000}},
	})
	running := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "first", Namespace: "default", UID: k8stypes.UID("uid-first"),
			Annotations: map[string]string{"hami.io/remote-gpu-devices-allocated": held},
		},
		Spec:   corev1.PodSpec{NodeName: "cpu-1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	dev := setupRemoteGPUScheduler(t,
		lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)}),
		gpulessNode("cpu-1"), gpulessNode("cpu-2"), running,
	)
	// HAMi-core is delivered, so a memory request shares a card.
	remotegpu.RemoteGPULibImage = "projecthami/hami:test"
	t.Cleanup(func() { remotegpu.RemoteGPULibImage = "" })

	for _, tc := range []struct {
		mem  int64
		fits bool
	}{{8000, true}, {12000, false}} {
		task := remoteGPUPod("second", 1, tc.mem)
		nodes := map[string]*NodeUsage{"cpu-2": nodeUsageFor(t, dev, gpulessNode("cpu-2"), task)}
		reqs, err := device.Resourcereqs(task)
		assert.NilError(t, err)
		scores, err := NewScheduler().calcScore(&nodes, reqs, task, map[string]string{})
		assert.NilError(t, err)
		assert.Equal(t, len(scores.NodeList) == 1, tc.fits, "request %d MiB next to 30000 MiB on a 40000 MiB card", tc.mem)
	}
}

func TestRemoteGPU_PermitTimeoutReleasesBooking(t *testing.T) {
	resetQuotaManager(t)
	server := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)})
	a, b := gpulessNode("cpu-1"), gpulessNode("cpu-2")
	first, next := remoteGPUPod("first", 1, 0), remoteGPUPod("next", 1, 0)
	setupRemoteGPUScheduler(t, server, a, b, first, next)
	s := remoteGPUBindScheduler(t, []*corev1.Node{server, a, b}, first, next)

	assert.Assert(t, filterOn(t, s, first, a.Name))
	patched, err := s.kubeClient.CoreV1().Pods(first.Namespace).Get(t.Context(), first.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	s.onUpdatePod(first, patched)
	assert.Assert(t, !filterOn(t, s, next, b.Name))

	// Permit rejected the first pod before Bind. The other client should
	// immediately be able to reserve the same card.
	s.onUpdatePod(patched, withSchedulingFailure(patched, "timed out waiting 10s at plugin Coscheduling"))
	_, held := s.podManager.GetPod(first)
	assert.Assert(t, !held)
	assert.Assert(t, filterOn(t, s, next, b.Name))
	pi, held := s.podManager.GetPod(next)
	assert.Assert(t, held)
	assert.Equal(t, pi.Devices[remotegpu.RemoteGPUCommonWord][0][0].UUID, "gpu-a/GPU-aaa")
}

func TestRemoteGPU_CoalescedPermitFailureKeepsRetry(t *testing.T) {
	resetQuotaManager(t)
	server := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)})
	a, b := gpulessNode("cpu-1"), gpulessNode("cpu-2")
	pod, other := remoteGPUPod("first", 1, 0), remoteGPUPod("other", 1, 0)
	setupRemoteGPUScheduler(t, server, a, b, pod, other)
	s := remoteGPUBindScheduler(t, []*corev1.Node{server, a, b}, pod, other)
	pods := s.kubeClient.CoreV1().Pods(pod.Namespace)

	assert.Assert(t, filterOn(t, s, pod, a.Name))
	first, err := pods.Get(t.Context(), pod.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	s.onUpdatePod(pod, first)

	// Filter sees A's failure before the informer does. A relist then shows
	// A's failure and B's allocation in a single update.
	failed, err := pods.UpdateStatus(t.Context(), withSchedulingFailure(first, "Permit timeout A"), metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.Assert(t, filterOn(t, s, failed, a.Name))
	retry, err := pods.Get(t.Context(), pod.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Assert(t, first.Annotations[util.AllocationIDAnnotation] != retry.Annotations[util.AllocationIDAnnotation])
	s.onUpdatePod(first, retry)
	pi, held := s.podManager.GetPod(pod)
	assert.Assert(t, held)
	assert.Equal(t, pi.Annotations[util.AllocationIDAnnotation], retry.Annotations[util.AllocationIDAnnotation])
	assert.Assert(t, !filterOn(t, s, other, b.Name))

	s.onUpdatePod(retry, withSchedulingFailure(retry, "Permit timeout B"))
	_, held = s.podManager.GetPod(pod)
	assert.Assert(t, !held)
	assert.Assert(t, filterOn(t, s, other, b.Name))
}

// A replacement client node can reuse its predecessor's name while the remote
// GPU fleet stays unchanged. It must be registered after the delete event.
func TestRemoteGPU_RecreatedClientNodeIsRegistered(t *testing.T) {
	server := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)})
	clientNode := gpulessNode("cpu-1")
	clientNode.UID = "old-node"
	setupRemoteGPUScheduler(t, server, clientNode)
	s := NewScheduler()
	factory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	assert.NilError(t, indexer.Add(server))
	assert.NilError(t, indexer.Add(clientNode))
	s.register(labels.Everything())
	info, err := s.GetNode(clientNode.Name)
	assert.NilError(t, err)
	assert.Equal(t, len(info.Devices[remotegpu.RemoteGPUCommonWord]), 1)

	assert.NilError(t, indexer.Delete(clientNode))
	s.onDelNode(clientNode)
	replacement := gpulessNode(clientNode.Name)
	replacement.UID = "new-node"
	assert.NilError(t, indexer.Add(replacement))
	s.register(labels.Everything())
	info, err = s.GetNode(replacement.Name)
	assert.NilError(t, err, "replacement client node must see the unchanged fleet")
	assert.Equal(t, len(info.Devices[remotegpu.RemoteGPUCommonWord]), 1)
	assert.Equal(t, info.Node.UID, replacement.UID)
}

// A client can become a server without adding GPUs to the fleet, then become
// a client again while the fleet revision stays unchanged.
func TestRemoteGPU_ClientServerClientWithUnchangedFleet(t *testing.T) {
	server := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-a", 40000)})
	changing := gpulessNode("changing")
	stableClient := gpulessNode("stable-client")
	setupRemoteGPUScheduler(t, server, changing, stableClient)
	s := NewScheduler()
	s.kubeClient = client.KubeClient
	factory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = factory.Core().V1().Nodes().Lister()
	s.podLister = factory.Core().V1().Pods().Lister()
	indexer := factory.Core().V1().Nodes().Informer().GetIndexer()
	assert.NilError(t, indexer.Add(server))
	assert.NilError(t, indexer.Add(changing))
	assert.NilError(t, indexer.Add(stableClient))
	s.register(labels.Everything())
	s.register(labels.Everything())
	info, err := s.GetNode(changing.Name)
	assert.NilError(t, err)
	assert.Equal(t, len(info.Devices[remotegpu.RemoteGPUDevice]), 1)

	serverNode := changing.DeepCopy()
	serverNode.Labels = map[string]string{remotegpu.LupineServerLabel: ""}
	_, err = client.KubeClient.CoreV1().Nodes().Update(context.Background(), serverNode, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, indexer.Update(serverNode))
	s.register(labels.Everything())
	_, err = s.GetNode(changing.Name)
	assert.Assert(t, err != nil, "a server must not be a client host")

	clientNode := serverNode.DeepCopy()
	delete(clientNode.Labels, remotegpu.LupineServerLabel)
	_, err = client.KubeClient.CoreV1().Nodes().Update(context.Background(), clientNode, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, indexer.Update(clientNode))
	s.register(labels.Everything())
	info, err = s.GetNode(changing.Name)
	assert.NilError(t, err, "the node must become a remote GPU client host again")
	assert.Equal(t, len(info.Devices[remotegpu.RemoteGPUDevice]), 1)
	assert.Equal(t, info.Devices[remotegpu.RemoteGPUDevice][0].ID, "gpu-a/GPU-a")
}

// A failure of an earlier attempt can arrive while Bind works with a newer
// booking, which must keep its card.
func TestRemoteGPU_LateFailureKeepsBookingOfRunningBind(t *testing.T) {
	resetQuotaManager(t)
	server := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)})
	a, b := gpulessNode("cpu-1"), gpulessNode("cpu-2")
	first, next := remoteGPUPod("first", 1, 0), remoteGPUPod("next", 1, 0)
	setupRemoteGPUScheduler(t, server, a, b, first, next)
	s := remoteGPUBindScheduler(t, []*corev1.Node{server, a, b}, first, next)

	assert.Assert(t, filterOn(t, s, first, a.Name))
	patched, err := s.kubeClient.CoreV1().Pods(first.Namespace).Get(t.Context(), first.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	s.onUpdatePod(first, patched)
	pi, held := s.podManager.GetPod(first)
	assert.Assert(t, held)
	remote, ok := device.GetDevices()[remotegpu.RemoteGPUCommonWord].(*remotegpu.RemoteGPUDevices)
	assert.Assert(t, ok)
	assert.NilError(t, remote.ValidateReservedServer(patched, pi.Devices)) // Bind pins the booking

	s.onUpdatePod(patched, withSchedulingFailure(patched, "timed out waiting 10s at plugin Coscheduling"))
	assert.Assert(t, !filterOn(t, s, next, b.Name), "the card belongs to the running Bind")
	remote.UnpinReservation(patched, false)
}

func TestTopologyGangRemoteInitPeak(t *testing.T) {
	resetQuotaManager(t)
	server := lupineServerNode("gpu-a", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-aaa", 40000)})
	a, b := gpulessNode("cpu-1"), gpulessNode("cpu-2")
	dev := setupRemoteGPUScheduler(t, server, a, b)
	remotegpu.RemoteGPULibImage = "projecthami/hami:test"
	first := remoteGPUPod("first", 1, 5000)
	first.Spec.InitContainers = []corev1.Container{remoteGPUContainer("warmup", 1, 30000)}
	s := NewScheduler()
	usages := map[string]*NodeUsage{a.Name: nodeUsageFor(t, dev, a, first), b.Name: nodeUsageFor(t, dev, b, first)}
	reqs, err := device.Resourcereqs(first)
	assert.NilError(t, err)
	for _, tc := range []struct {
		mem  int64
		fits bool
	}{{10001, false}, {10000, true}} {
		second := remoteGPUPod("second", 1, tc.mem)
		members, err := s.topologyGangMembers(first, reqs, []*corev1.Pod{second}, 2)
		assert.NilError(t, err)
		got := s.topologyGangJointFits(usages, members, map[string][]int{a.Name: {0}, b.Name: {1}}, nil)
		assert.Equal(t, got, tc.fits, "second client requests %d MiB beside a 30000 MiB peak", tc.mem)
	}
}
