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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/common"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// These tests check that hami.io/device-cordon reaches Fit() when it changes
// after the node's GPUs were registered.
//
// Fit() reads the annotation from the Node stored in the scheduler's own node
// cache. register() replaces that Node only when the vendor's CheckHealth()
// reports needUpdate, and for NVIDIA that happens only when the allocatable GPU
// count or the hami.io/node-nvidia-register value changes. The device plugin
// does not rewrite the register annotation while its device list is unchanged,
// so on a steady node a cordon (or uncordon) may never reach the cache.
//
// The node lister is seeded directly through its indexer and the informer is
// never started, so register() sees exactly the Node the test puts there.

const cordonTestNodeName = "cordon-node"

// cordonTestNode returns a node with two registered NVIDIA GPUs, GPU-0 and
// GPU-1. An empty cordon leaves the annotation off. The register annotation and
// allocatable are the same in every call, as on a node whose GPUs are steady.
func cordonTestNode(cordon string) *corev1.Node {
	var devs string
	for i := range 2 {
		if i > 0 {
			devs += ","
		}
		devs += fmt.Sprintf(`{"id":"GPU-%d","count":10,"devmem":40960,"devcore":100,"type":"NVIDIA","health":true,"mode":"hami-core","numa":0,"index":%d,"devicevendor":"NVIDIA"}`, i, i)
	}
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cordonTestNodeName,
			Annotations: map[string]string{nvidia.RegisterAnnos: "[" + devs + "]"},
		},
	}
	if cordon != "" {
		n.Annotations[common.DeviceCordonAnnotation] = cordon
	}
	n.Status.Allocatable = corev1.ResourceList{"hami.io/gpu": resource.MustParse("2")}
	return n
}

func newCordonTestScheduler(t *testing.T) (*Scheduler, cache.Indexer) {
	t.Helper()

	previousClient := client.KubeClient
	client.KubeClient = fake.NewClientset()
	t.Cleanup(func() { client.KubeClient = previousClient })
	previousDevices := device.DevicesMap
	t.Cleanup(func() { device.DevicesMap = previousDevices })

	s := NewScheduler()
	s.kubeClient = client.KubeClient
	informerFactory := informers.NewSharedInformerFactoryWithOptions(client.KubeClient, time.Hour)
	s.nodeLister = informerFactory.Core().V1().Nodes().Lister()
	s.podLister = informerFactory.Core().V1().Pods().Lister()
	indexer := informerFactory.Core().V1().Nodes().Informer().GetIndexer()

	require.NoError(t, initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourceCoreName:             "hami.io/gpucores",
			DefaultGPUNum:                1,
		},
	}))
	// Only the NVIDIA backend, so no other vendor reconciles the fake node.
	device.DevicesMap = map[string]device.Devices{
		nvidia.NvidiaGPUDevice: device.GetDevices()[nvidia.NvidiaGPUDevice],
	}
	return s, indexer
}

// fitsOneGPU reports whether a pod asking for one whole GPU fits on the test
// node, and the failure reason when it does not. It runs the same node usage
// and scoring path Filter uses, without recording events.
func fitsOneGPU(t *testing.T, s *Scheduler) (bool, string) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cordon-probe", Namespace: "default", UID: "cordon-probe"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "probe",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"hami.io/gpu": resource.MustParse("1"),
				}},
			}},
		},
	}
	reqs, err := device.Resourcereqs(pod)
	require.NoError(t, err)

	names := []string{cordonTestNodeName}
	usage, _, failed, err := s.getNodesUsage(&names, pod)
	require.NoError(t, err)
	scores, err := s.calcScoreWithOptions(usage, reqs, pod, failed, false, true)
	require.NoError(t, err)
	if len(scores.NodeList) == 1 {
		return true, ""
	}
	return false, failed[cordonTestNodeName]
}

func cachedCordon(t *testing.T, s *Scheduler) string {
	t.Helper()
	info, err := s.GetNode(cordonTestNodeName)
	require.NoError(t, err)
	require.NotNil(t, info.Node)
	return info.Node.Annotations[common.DeviceCordonAnnotation]
}

// A cordon written after the GPUs were registered must stop new allocations on
// the next register pass.
func Test_register_CordonAfterRegistrationReachesFit(t *testing.T) {
	s, indexer := newCordonTestScheduler(t)

	require.NoError(t, indexer.Add(cordonTestNode("")))
	s.register(labels.Everything())
	fit, reason := fitsOneGPU(t, s)
	require.True(t, fit, "before any cordon a one-GPU pod must fit; reason %q", reason)

	// Cordon both GPUs. Only the cordon annotation changes.
	require.NoError(t, indexer.Update(cordonTestNode("GPU-0,GPU-1")))
	s.register(labels.Everything())

	require.Equal(t, "GPU-0,GPU-1", cachedCordon(t, s),
		"the scheduler cache still holds the Node from before the cordon")
	fit, reason = fitsOneGPU(t, s)
	require.False(t, fit, "both GPUs are cordoned, so the pod must not fit")
	require.Contains(t, reason, common.CardCordoned)
}

// Removing a cordon must make the GPUs schedulable again on the next register
// pass, even when the cordon was already present at registration time.
func Test_register_UncordonAfterRegistrationReachesFit(t *testing.T) {
	s, indexer := newCordonTestScheduler(t)

	require.NoError(t, indexer.Add(cordonTestNode("GPU-0,GPU-1")))
	s.register(labels.Everything())
	fit, reason := fitsOneGPU(t, s)
	require.False(t, fit, "both GPUs are cordoned at registration, so the pod must not fit")
	require.Contains(t, reason, common.CardCordoned)

	require.NoError(t, indexer.Update(cordonTestNode("")))
	s.register(labels.Everything())

	require.Empty(t, cachedCordon(t, s),
		"the scheduler cache still holds the Node from before the uncordon")
	fit, reason = fitsOneGPU(t, s)
	require.True(t, fit, "the cordon was removed, so the pod must fit; reason %q", reason)
}

// The metrics collector reads InspectAllNodesUsage, not the node cache, so a
// cordon change must reach that snapshot on the next register pass too.
func Test_register_CordonChangeReachesMetricsSnapshot(t *testing.T) {
	s, indexer := newCordonTestScheduler(t)
	require.NoError(t, indexer.Add(cordonTestNode("")))
	s.register(labels.Everything())

	for _, cordon := range []string{"GPU-0", "GPU-0,GPU-1", ""} {
		require.NoError(t, indexer.Update(cordonTestNode(cordon)))
		s.register(labels.Everything())

		usage := (*s.InspectAllNodesUsage())[cordonTestNodeName]
		require.NotNil(t, usage)
		require.NotNil(t, usage.Node)
		require.Equal(t, cordon, usage.Node.Annotations[common.DeviceCordonAnnotation])
	}
}

// The tests below exercise onUpdateNode, refreshNodeAnnotation and
// refreshCordonAnnotation directly. The two tests above seed the node
// lister's indexer without starting the informer, so the informer's own
// UpdateFunc is never invoked by them, and they only ever call
// refreshCordonAnnotation/refreshNodeAnnotation on a node already in the
// cache.

// onUpdateNode must request a register pass when the cordon annotation
// changes, so the change reaches Fit() without waiting for the ticker.
func Test_onUpdateNode_NotifiesOnCordonChange(t *testing.T) {
	s, _ := newCordonTestScheduler(t)

	s.onUpdateNode(cordonTestNode(""), cordonTestNode("GPU-0,GPU-1"))

	select {
	case <-s.nodeNotify:
	default:
		t.Fatal("expected a node notification when the cordon annotation changed")
	}
}

// onUpdateNode must not request a register pass for a node update that
// leaves the cordon annotation alone, so it doesn't flood the notify
// channel on every unrelated node change.
func Test_onUpdateNode_NoNotifyWhenCordonUnchanged(t *testing.T) {
	s, _ := newCordonTestScheduler(t)

	s.onUpdateNode(cordonTestNode("GPU-0,GPU-1"), cordonTestNode("GPU-0,GPU-1"))

	select {
	case <-s.nodeNotify:
		t.Fatal("did not expect a node notification when the cordon annotation did not change")
	default:
	}
}

// onUpdateNode receives informer callback objects as `any`; a cache
// DeletedFinalStateUnknown or similar on either side must be ignored rather
// than panicking.
func Test_onUpdateNode_IgnoresNonNodeObjects(t *testing.T) {
	s, _ := newCordonTestScheduler(t)

	require.NotPanics(t, func() { s.onUpdateNode("not-a-node", cordonTestNode("")) })
	require.NotPanics(t, func() { s.onUpdateNode(cordonTestNode(""), "not-a-node") })

	select {
	case <-s.nodeNotify:
		t.Fatal("did not expect a node notification from a malformed old or new object")
	default:
	}
}

// refreshNodeAnnotation must do nothing for a nil Node rather than panic or
// clear the cached one.
func Test_refreshNodeAnnotation_NilNodeIsNoop(t *testing.T) {
	s, indexer := newCordonTestScheduler(t)
	require.NoError(t, indexer.Add(cordonTestNode("GPU-0,GPU-1")))
	s.register(labels.Everything())

	before := cachedCordon(t, s)
	require.NotPanics(t, func() {
		s.refreshNodeAnnotation(cordonTestNodeName, common.DeviceCordonAnnotation, nil)
	})
	require.Equal(t, before, cachedCordon(t, s), "a nil node must leave the cache untouched")
}

// refreshNodeAnnotation must not create a cache entry for a node that was
// never registered; only addNode does that.
func Test_refreshNodeAnnotation_UnknownNodeIsNoop(t *testing.T) {
	s, _ := newCordonTestScheduler(t)

	require.NotPanics(t, func() {
		s.refreshNodeAnnotation("node-never-registered", common.DeviceCordonAnnotation, cordonTestNode("GPU-0"))
	})
	_, err := s.GetNode("node-never-registered")
	require.Error(t, err, "refreshNodeAnnotation must not create a cache entry for an unregistered node")
}

// refreshNodeAnnotation must leave every other annotation on the cached Node
// exactly as it was, even when the live Node's value for it has already
// changed. This is the behavior Shouren asked for in review: Ascend and
// MetaX read other annotations directly off the cached Node, so copying the
// whole live Node here (as an earlier version of this fix did) would surface
// an unrelated annotation change to them ahead of the vendor's own
// CheckHealth-driven refresh cycle.
func Test_refreshNodeAnnotation_LeavesOtherAnnotationsUntouched(t *testing.T) {
	s, indexer := newCordonTestScheduler(t)

	node := cordonTestNode("")
	node.Annotations["some.vendor/other-annotation"] = "untouched-value"
	require.NoError(t, indexer.Add(node))
	s.register(labels.Everything())

	live := cordonTestNode("GPU-0,GPU-1")
	live.Annotations["some.vendor/other-annotation"] = "changed-on-live-node"
	s.refreshNodeAnnotation(cordonTestNodeName, common.DeviceCordonAnnotation, live)

	require.Equal(t, "GPU-0,GPU-1", cachedCordon(t, s), "the cordon annotation must still be refreshed")
	info, err := s.GetNode(cordonTestNodeName)
	require.NoError(t, err)
	require.Equal(t, "untouched-value", info.Node.Annotations["some.vendor/other-annotation"],
		"refreshNodeAnnotation must not let an unrelated annotation change leak into the cache")
}

// A register pass on an unchanged node must not copy the whole Node for every
// vendor the node does not have. Each Node copy allocates once per image, so
// the allocations that 50 images add show how many copies one pass makes.
func Test_register_DoesNotCopyNodePerVendor(t *testing.T) {
	const images = 50
	allocsPerPass := func(n int) float64 {
		s, indexer := newCordonTestScheduler(t)
		require.NoError(t, initTestDevices(t, defaultTestDeviceConfig()))
		node := cordonTestNode("")
		for range n {
			node.Status.Images = append(node.Status.Images, corev1.ContainerImage{Names: []string{"image"}})
		}
		require.NoError(t, indexer.Add(node))
		s.register(labels.Everything())
		_, err := s.GetNode(node.Name)
		require.NoError(t, err)
		return testing.AllocsPerRun(10, func() { s.register(labels.Everything()) })
	}

	copies := (allocsPerPass(images) - allocsPerPass(0)) / images
	// register calls ListNodes twice, and each call copies every node.
	require.Less(t, copies, 2.5, "Node copies in one register pass")
}
