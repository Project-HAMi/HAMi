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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// gangCluster drives the real Filter and Bind against fake NVIDIA nodes.
type gangCluster struct {
	t         *testing.T
	s         *Scheduler
	api       *fake.Clientset
	pods      cache.Indexer
	nodes     []*corev1.Node
	nodeNames []string
}

func newGangCluster(t *testing.T, nodes []*corev1.Node, gpus int) *gangCluster {
	t.Helper()
	resetQuotaManager(t)
	require.NoError(t, initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
		ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
	}}))
	c := &gangCluster{
		t: t, s: topologyTestScheduler(t, nodes), api: fake.NewClientset(), nodes: nodes,
		pods: cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}),
	}
	oldClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = oldClient })
	client.KubeClient = c.api
	c.s.kubeClient = c.api
	c.s.eventRecorder = record.NewFakeRecorder(1000)
	c.s.podLister = corelisters.NewPodLister(c.pods)
	nodeIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c.s.nodeLister = corelisters.NewNodeLister(nodeIndexer)
	for _, node := range nodes {
		info := testNodeInfo(node.Name, gpus)
		info.Node = node
		c.s.addNode(node.Name, info)
		require.NoError(t, nodeIndexer.Add(node))
		_, err := c.api.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		require.NoError(t, err)
		c.nodeNames = append(c.nodeNames, node.Name)
	}
	return c
}

// pod creates one GPU Pod. A size of 0 makes it an ordinary Pod.
func (c *gangCluster) pod(name, group string, size, tier int, cores int64, mutate ...func(*corev1.Pod)) *corev1.Pod {
	c.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name)},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"hami.io/gpu":      *resource.NewQuantity(1, resource.DecimalSI),
				"hami.io/gpucores": *resource.NewQuantity(cores, resource.DecimalSI),
				"hami.io/gpumem":   *resource.NewQuantity(100, resource.DecimalSI),
			},
		}}}},
	}
	if size > 0 {
		pod.Annotations = map[string]string{
			util.TopologyGroupAnnotationKey:       group,
			util.TopologyModeAnnotationKey:        util.TopologyModeHard,
			util.TopologyHighestTierAnnotationKey: fmt.Sprint(tier),
			util.TopologyGangSizeAnnotationKey:    fmt.Sprint(size),
		}
	}
	for _, m := range mutate {
		m(pod)
	}
	_, err := c.api.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(c.t, err)
	require.NoError(c.t, c.pods.Add(pod))
	return pod
}

func (c *gangCluster) gang(group string, size, tier int, cores int64) []*corev1.Pod {
	c.t.Helper()
	pods := make([]*corev1.Pod, size)
	for i := range pods {
		pods[i] = c.pod(fmt.Sprintf("%s-%d", group, i), group, size, tier, cores)
	}
	return pods
}

// filter returns the chosen node, or "" when every node was rejected.
func (c *gangCluster) filter(pod *corev1.Pod, nodeNames ...string) string {
	c.t.Helper()
	if len(nodeNames) == 0 {
		nodeNames = c.nodeNames
	}
	res, err := c.s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &nodeNames})
	require.NoError(c.t, err)
	require.Empty(c.t, res.Error)
	if res.NodeNames == nil || len(*res.NodeNames) == 0 {
		return ""
	}
	return (*res.NodeNames)[0]
}

// sync stores the API copy of a Pod in the lister, after an optional change.
func (c *gangCluster) sync(name string, mutate func(*corev1.Pod)) *corev1.Pod {
	c.t.Helper()
	live, err := c.api.CoreV1().Pods("default").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(c.t, err)
	live = live.DeepCopy()
	if mutate != nil {
		mutate(live)
	}
	require.NoError(c.t, c.pods.Update(live))
	return live
}

func (c *gangCluster) bind(pod *corev1.Pod, node string) string {
	c.t.Helper()
	c.sync(pod.Name, nil)
	res, err := c.s.Bind(extenderv1.ExtenderBindingArgs{PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: pod.UID, Node: node})
	require.NoError(c.t, err)
	if res.Error != "" {
		return res.Error
	}
	// The device plugin frees the node lock and the informer sees the binding.
	_, err = c.api.CoreV1().Nodes().Update(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, metav1.UpdateOptions{})
	require.NoError(c.t, err)
	c.s.onUpdatePod(pod, c.sync(pod.Name, func(p *corev1.Pod) { p.Spec.NodeName = node }))
	return ""
}

func (c *gangCluster) place(pod *corev1.Pod, nodeNames ...string) string {
	c.t.Helper()
	node := c.filter(pod, nodeNames...)
	require.NotEmpty(c.t, node, "%s must fit", pod.Name)
	require.Empty(c.t, c.bind(pod, node))
	return node
}

func (c *gangCluster) finish(name string) {
	c.t.Helper()
	old, _, _ := c.pods.GetByKey("default/" + name)
	c.s.onUpdatePod(old, c.sync(name, func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }))
}

func (c *gangCluster) remove(name string) {
	c.t.Helper()
	old, _, _ := c.pods.GetByKey("default/" + name)
	require.NoError(c.t, c.pods.Delete(old))
	c.s.onDelPod(old)
}

// Four cards hold one gang of three. The second gang must not get any card
// until the first one is gone.
func TestGangFilterBindTwoGangsCompete(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a, b := c.gang("a", 3, 1, 100), c.gang("b", 3, 1, 100)

	first := c.filter(a[0])
	require.NotEmpty(t, first)
	assert.Empty(t, c.filter(b[0]), "the cards left are claimed by the first gang")
	require.Empty(t, c.bind(a[0], first))
	assert.Empty(t, c.filter(b[0]), "a bound member keeps the claim")
	c.place(a[1])
	c.place(a[2])
	assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])), "a complete gang releases its claim")

	for _, pod := range a {
		c.remove(pod.Name)
	}
	for _, pod := range b {
		c.place(pod)
	}
}

// A quota one member short fails every assignment. The search used to try all
// of them, over 90 seconds here, while Filter held allocLock.
func TestGangFilterQuotaTooSmall(t *testing.T) {
	nodes := make([]*corev1.Node, 8)
	for i := range nodes {
		nodes[i] = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("node%d", i), Labels: map[string]string{
			"test-tier-1": "rack", "test-tier-2": "row", "test-tier-3": "fabric",
		}}}
	}
	c := newGangCluster(t, nodes, 8)
	quota := func(cores int64) *corev1.ResourceQuota {
		return &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "default"}, Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{"limits.hami.io/gpucores": *resource.NewQuantity(cores, resource.DecimalSI)},
		}}
	}
	a := c.gang("a", 6, 1, 50)

	c.s.quotaManager.AddQuota(quota(299))
	start := time.Now()
	assert.Empty(t, c.filter(a[0]), "six members of 50 cores do not fit 299")
	assert.Less(t, time.Since(start), 20*time.Second)

	c.s.quotaManager.DelQuota(quota(299))
	c.s.quotaManager.AddQuota(quota(300))
	assert.NotEmpty(t, c.filter(a[0]))
}

func TestGangFilterRollsBackClaimWhenPatchFails(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	c.api.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("patch refused")
	})
	_, err := c.s.Filter(extenderv1.ExtenderArgs{Pod: a[0], NodeNames: &c.nodeNames})
	require.Error(t, err)
	assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])))
}

func TestGangBindRefusesExpiredClaim(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	node := c.filter(a[0])
	require.NotEmpty(t, node)
	c.s.topologyDomainLease.now = func() time.Time { return time.Now().Add(2 * defaultTopologyDomainLeaseTTL) }
	assert.Contains(t, c.bind(a[0], node), "lease expired")
}

// Ordinary Pods can take the cards a half placed gang needs. Its claim must not
// close the rack to other gangs for good.
func TestGangClaimOfStuckGangExpires(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	c.place(a[0])
	c.place(c.pod("plain-0", "", 0, 0, 100))
	c.place(c.pod("plain-1", "", 0, 0, 100))
	assert.Empty(t, c.filter(a[1]))

	b := c.gang("b", 2, 1, 50)
	assert.Empty(t, c.filter(b[0]))
	c.s.topologyDomainLease.now = func() time.Time { return time.Now().Add(2 * defaultTopologyDomainLeaseTTL) }
	assert.NotEmpty(t, c.filter(b[0]))
}

func TestGangClaimSurvivesNodeJoiningTheRack(t *testing.T) {
	nodes := cceTopologyNodes()[:2]
	c := newGangCluster(t, nodes, 2)
	a, b := c.gang("a", 3, 1, 100), c.gang("b", 2, 1, 100)
	node := c.filter(a[0])
	joined := nodes[0].DeepCopy()
	joined.Name = "joined"
	c.s.rebuildTopology([]*corev1.Node{nodes[0], nodes[1], joined})

	require.Empty(t, c.bind(a[0], node))
	assert.Empty(t, c.filter(b[0]))
	c.place(a[1])
	c.place(a[2])
}

func TestGangRecreatedMember(t *testing.T) {
	owned := func(uid string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			controller := true
			p.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: uid, UID: types.UID(uid), Controller: &controller}}
		}
	}
	t.Run("one sibling finished, one is running", func(t *testing.T) {
		c := newGangCluster(t, cceTopologyNodes()[:2], 2)
		a := c.gang("a", 3, 1, 100)
		for _, pod := range a {
			c.place(pod)
		}
		c.finish("a-0")
		c.remove("a-2")
		c.place(c.pod("a-2-new", "a", 3, 1, 100))
		assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])), "nobody else is missing")
	})
	for name, tt := range map[string]struct {
		job  string
		fits bool
	}{
		"every sibling of the Job finished": {"job-1", true},
		"finished Pods of an earlier Job":   {"job-2", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			c.pod("a-0", "a", 3, 1, 100, owned("job-1"))
			c.pod("a-1", "a", 3, 1, 100, owned("job-1"))
			c.finish("a-0")
			c.finish("a-1")
			pod := c.pod("a-2", "a", 3, 1, 100, owned(tt.job))
			res, err := c.s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &c.nodeNames})
			require.NoError(t, err)
			assert.Equal(t, tt.fits, res.Error == "", res.Error)
		})
	}
}

func TestGangWaitsForGatedSibling(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	first := c.pod("a-0", "a", 2, 1, 100)
	c.pod("a-1", "a", 2, 1, 100, func(p *corev1.Pod) {
		p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example.com/wait"}}
	})
	res, err := c.s.Filter(extenderv1.ExtenderArgs{Pod: first, NodeNames: &c.nodeNames})
	require.NoError(t, err)
	assert.Contains(t, res.Error, "have=1 need=2")

	c.sync("a-1", func(p *corev1.Pod) { p.Spec.SchedulingGates = nil })
	assert.NotEmpty(t, c.filter(first))
}

// The first gang loses its second node to an ordinary Pod. Its last member may
// use another rack, but not the one the second gang claimed.
func TestGangLastMemberRespectsForeignClaim(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:4], 1)
	a, b := c.gang("a", 2, 2, 100), c.gang("b", 2, 1, 100)
	c.place(a[0], "node0", "node1")
	c.place(c.pod("plain", "", 0, 0, 100), "node0", "node1")
	c.place(b[0])

	assert.Empty(t, c.filter(a[1]))
	c.place(b[1])
	for _, pod := range b {
		c.remove(pod.Name)
	}
	c.place(a[1])
}
