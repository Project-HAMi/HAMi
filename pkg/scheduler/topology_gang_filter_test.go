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
	"slices"
	"strings"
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
	policylisters "k8s.io/client-go/listers/policy/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/amd"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// gangCluster drives the real Filter and Bind against fake NVIDIA nodes.
type gangCluster struct {
	t         testing.TB
	s         *Scheduler
	api       *fake.Clientset
	pods      cache.Indexer
	nodes     []*corev1.Node
	nodeNames []string

	nodeIndexer cache.Indexer
}

func newGangCluster(t testing.TB, nodes []*corev1.Node, gpus int) *gangCluster {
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
	c.nodeIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c.s.nodeLister = corelisters.NewNodeLister(c.nodeIndexer)
	for _, node := range nodes {
		info := testNodeInfo(node.Name, gpus)
		info.Node = node
		c.s.addNode(node.Name, info)
		require.NoError(t, c.nodeIndexer.Add(node))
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

// occupy binds a Pod without Filter, so a test can fill a slot the gang hold
// would otherwise keep for a remaining member.
func (c *gangCluster) occupy(pod *corev1.Pod, node string) {
	c.t.Helper()
	pod.Spec.NodeName = node
	require.NoError(c.t, c.pods.Update(pod))
	require.True(c.t, c.s.podManager.AddPod(pod, node, device.PodDevices{
		nvidia.NvidiaGPUDevice: {{{UUID: node + "-gpu-0", Type: nvidia.NvidiaGPUDevice, Usedmem: 100, Usedcores: 100, Slots: 1}}},
	}))
}

// result returns the chosen node, or "" with the error of the Filter call.
func (c *gangCluster) result(pod *corev1.Pod) (string, string) {
	c.t.Helper()
	res, err := c.s.Filter(extenderv1.ExtenderArgs{Pod: pod, NodeNames: &c.nodeNames})
	require.NoError(c.t, err)
	if res.NodeNames == nil || len(*res.NodeNames) == 0 {
		return "", res.Error
	}
	return (*res.NodeNames)[0], res.Error
}

// updateNode changes the Node in the informer only, as a kubelet or an admin
// does between two device registrations.
func (c *gangCluster) updateNode(name string, mutate func(*corev1.Node)) {
	c.t.Helper()
	old, err := c.s.nodeLister.Get(name)
	require.NoError(c.t, err)
	node := old.DeepCopy()
	mutate(node)
	require.NoError(c.t, c.nodeIndexer.Update(node))
}

// rackNodes returns nodes of one rack with room for ordinary requests.
func rackNodes(n int) []*corev1.Node {
	nodes := make([]*corev1.Node, n)
	for i := range nodes {
		nodes[i] = &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("node%d", i), Labels: map[string]string{
				"test-tier-1": "rack", "test-tier-2": "row", "test-tier-3": "fabric",
			}},
			Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{"cpu": resource.MustParse("8"), "pods": resource.MustParse("110")}},
		}
	}
	return nodes
}

func ownedByJob(uid string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		controller := true
		p.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: uid, UID: types.UID(uid), Controller: &controller}}
	}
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
	c := newGangCluster(t, rackNodes(8), 8)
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

func TestGangBindKeepsClaimWhenBindOutlastsTTL(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	node := c.filter(a[0])
	require.NotEmpty(t, node)

	now := time.Now()
	c.s.topologyDomainLease.now = func() time.Time { return now }
	b := c.gang("b", 2, 1, 50)
	c.api.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "binding" {
			return false, nil, nil
		}
		now = now.Add(2 * defaultTopologyDomainLeaseTTL)
		assert.Empty(t, c.filter(b[0]), "another gang must not enter the domain while Bind is still running")
		assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])))
		return false, nil, nil
	})
	require.Empty(t, c.bind(a[0], node))
	assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])),
		"the half placed gang must keep its claim after a Bind that outlasted the TTL")
}

// Ordinary Pods may use surplus cards, but not the last cards a half placed
// gang still needs. After the claim expires the rack opens again.
func TestGangClaimOfStuckGangExpires(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	c.place(a[0])
	c.place(c.pod("plain-0", "", 0, 0, 100))
	assert.Empty(t, c.filter(c.pod("plain-1", "", 0, 0, 100)),
		"a plain Pod must not take a card the half placed gang still needs")
	assert.NotEmpty(t, c.filter(a[1]))

	b := c.gang("b", 2, 1, 50)
	assert.Empty(t, c.filter(b[0]))
	c.s.topologyDomainLease.now = func() time.Time { return time.Now().Add(2 * defaultTopologyDomainLeaseTTL) }
	assert.NotEmpty(t, c.filter(b[0]))
}

// A remaining member that needs two exclusive cards must keep both of them,
// even when the Domain Lease still counts that member as one slot.
func TestGangHoldKeepsMultiDeviceDemand(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	twoGPU := func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = *resource.NewQuantity(2, resource.DecimalSI)
	}
	first := c.pod("a-0", "a", 2, 1, 100)
	c.pod("a-1", "a", 2, 1, 100, twoGPU)
	c.place(first, "node0")
	occupyGPU(c, c.pod("plain-used", "", 0, 0, 100), "node1", 0)
	assert.Empty(t, c.filter(c.pod("plain-hold", "", 0, 0, 100)),
		"an ordinary Pod must not take a card the remaining two-GPU member still needs")
}

func TestGangHoldTreatsKnownZeroDemandAsAuthoritative(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 2, 1, 100)
	c.place(a[0])
	c.place(a[1])
	c.place(c.pod("plain-used", "", 0, 0, 100))
	group := topologyGroupKey(a[0])
	live, known := c.s.topologyClaimLiveDeviceDemand(group)
	require.True(t, known)
	assert.Zero(t, live)
	tree := c.s.topologySnapshot().tree
	domain := tree.Chain(c.nodeNames[0])[1].String()
	nodes := append([]string(nil), tree.Chain(c.nodeNames[0])[1].Nodes...)
	require.True(t, c.s.topologyDomainLease.TryClaim(domain, group, 1, nil, nodes),
		"the test restates a stale remaining count after the gang is complete")
	assert.NotEmpty(t, c.filter(c.pod("plain-after", "", 0, 0, 100)),
		"a known zero live demand must not keep the stale member count")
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
			c.pod("a-0", "a", 3, 1, 100, ownedByJob("job-1"))
			c.pod("a-1", "a", 3, 1, 100, ownedByJob("job-1"))
			c.finish("a-0")
			c.finish("a-1")
			pod := c.pod("a-2", "a", 3, 1, 100, ownedByJob(tt.job))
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
	node := c.place(a[0], "node0", "node1")
	other := "node0"
	if node == "node0" {
		other = "node1"
	}
	c.occupy(c.pod("plain", "", 0, 0, 100), other)
	c.place(b[0])

	assert.Empty(t, c.filter(a[1]))
	c.place(b[1])
	for _, pod := range b {
		c.remove(pod.Name)
	}
	c.place(a[1])
}

// kube-scheduler can reject a Pod after Filter, for example at Permit. The gang
// then holds no device, and its claim must not close the rack.
func TestGangClaimReleasedWhenSchedulingFails(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a, b := c.gang("a", 3, 1, 100), c.gang("b", 2, 1, 100)
	require.NotEmpty(t, c.filter(a[0]))
	reserved := c.sync("a-0", nil)
	assert.Empty(t, c.filter(b[0]))
	c.s.onUpdatePod(reserved, c.sync("a-0", func(p *corev1.Pod) {
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable}}
	}))
	assert.NotEmpty(t, c.filter(b[0]))
}

// 65 equal members need one slot more than the rack has. Trying every order of
// them took over 30 seconds, while Filter held allocLock.
func TestGangSearchSkipsEqualMembers(t *testing.T) {
	c := newGangCluster(t, rackNodes(2), 8)
	members := make([]topologyGangMember, 0, 65)
	for _, pod := range c.gang("a", 65, 1, 25) {
		members = append(members, topologyGangMember{pod: pod})
	}
	members[64].pod.Labels = map[string]string{"batch.kubernetes.io/job-completion-index": "64"}
	classes := topologyGangMemberClasses(members)
	assert.Equal(t, make([]int, 65), classes)
	members[64].pod.Spec.NodeSelector = map[string]string{"zone": "a"}
	assert.Equal(t, 1, topologyGangMemberClasses(members)[64], "a different node selector is a different member")

	budget := &topologyGangSearchBudget{classes: classes}
	candidates, fits := map[string]*NodeUsage{}, map[string]topologyGangNodeFit{}
	for _, node := range c.nodeNames {
		candidates[node], fits[node] = &NodeUsage{}, topologyGangNodeFit{capacity: 33}
		for i := range members {
			fits[node] = topologyGangNodeFit{capacity: 33, admits: append(fits[node].admits, i)}
		}
	}
	feasible, _ := topologyGangFeasibleNodes(c.s.topologySnapshot().tree, candidates, fits, nil, 1, 65, nil, budget,
		func(_ string, assigned []int) bool { return len(assigned) <= 32 })
	assert.Empty(t, feasible)
	assert.Less(t, budget.attempts, maxTopologyGangSearchStates, "the search must finish, not run out of attempts")

	budget = &topologyGangSearchBudget{deadline: time.Now()}
	assert.False(t, budget.spend(), "the search also ends when its time is up")
}

// Every case leaves room for one member only, for a reason that HAMi does not
// track itself. Placing the first member would strand the gang.
func TestGangFilterSeesWhatKubeSchedulerSees(t *testing.T) {
	antiAffinity := func(p *corev1.Pod) {
		p.Labels = map[string]string{"app": "db"}
		p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey: corev1.LabelHostname, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
			}},
		}}
	}
	hostPort := func(p *corev1.Pod) {
		p.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 29500, HostPort: 29500}}
	}
	rdma := func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"rdma/hca": resource.MustParse("1")}
	}
	occupied := func(mutate func(*corev1.Pod)) func(*gangCluster) {
		return func(c *gangCluster) {
			c.pod("old", "", 0, 0, 10, mutate, func(p *corev1.Pod) { p.Spec.NodeName = "node1" })
		}
	}
	for name, tt := range map[string]struct {
		member func(*corev1.Pod)
		setup  func(*gangCluster)
	}{
		"node cordoned after registration": {func(*corev1.Pod) {}, func(c *gangCluster) {
			c.updateNode("node1", func(n *corev1.Node) {
				n.Spec.Unschedulable = true
				n.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}}
			})
		}},
		"node lost the label a member needs": {func(p *corev1.Pod) {
			if p.Name == "a-1" {
				p.Spec.NodeSelector = map[string]string{"role": "worker"}
			}
		}, func(c *gangCluster) {
			c.updateNode("node1", func(n *corev1.Node) { delete(n.Labels, "role") })
		}},
		"resource only one node has": {rdma, func(c *gangCluster) {
			c.updateNode("node1", func(n *corev1.Node) { delete(n.Status.Allocatable, "rdma/hca") })
		}},
		"anti-affinity with a running Pod": {antiAffinity, occupied(antiAffinity)},
		"host port of a running Pod":       {hostPort, occupied(hostPort)},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := rackNodes(2)
			nodes[1].Labels["role"] = "worker"
			for _, n := range nodes {
				n.Status.Allocatable["rdma/hca"] = resource.MustParse("1")
			}
			c := newGangCluster(t, nodes, 1)
			c.pod("a-1", "a", 2, 1, 100, tt.member)
			first := c.pod("a-0", "a", 2, 1, 100, tt.member)
			require.NotEmpty(t, c.filter(first), "the gang fits an empty rack")
			c.remove("a-0")
			c.s.topologyDomainLease.Clear()

			first = c.pod("a-0b", "a", 2, 1, 100, tt.member)
			tt.setup(c)
			assert.Empty(t, c.filter(first, "node0"))
		})
	}
	t.Run("members share a host port", func(t *testing.T) {
		c := newGangCluster(t, rackNodes(1), 4)
		first := c.pod("a-0", "a", 2, 1, 100, hostPort)
		c.pod("a-1", "a", 2, 1, 100, hostPort)
		assert.Empty(t, c.filter(first))
	})
}

// With one card per node the search meets many assignments that exceed the
// quota before the one on the two small cards.
func TestGangFilterFindsTheAssignmentWithinQuota(t *testing.T) {
	nodes := rackNodes(12)
	c := newGangCluster(t, nodes, 1)
	require.NoError(t, initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem", ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
		ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
	}}))
	for _, node := range nodes[10:] {
		info := testNodeInfo(node.Name, 1)
		info.Node = node
		info.Devices[nvidia.NvidiaGPUDevice][0].Devmem = 1024
		c.s.rmNode(node.Name)
		c.s.addNode(node.Name, info)
	}
	c.s.quotaManager.AddQuota(&corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "default"}, Spec: corev1.ResourceQuotaSpec{
		Hard: corev1.ResourceList{"limits.hami.io/gpumem": resource.MustParse("8192")},
	}})
	wholeCard := func(p *corev1.Pod) {
		limits := p.Spec.Containers[0].Resources.Limits
		delete(limits, "hami.io/gpumem")
		limits["hami.io/gpumem-percentage"] = resource.MustParse("100")
	}
	first := c.pod("a-0", "a", 2, 1, 100, wholeCard)
	c.pod("a-1", "a", 2, 1, 100, wholeCard)
	assert.NotEmpty(t, c.filter(first))
}

func TestGangFinishedMembers(t *testing.T) {
	t.Run("second wave of a Job waits for its own members", func(t *testing.T) {
		c := newGangCluster(t, cceTopologyNodes()[:2], 2)
		for i := range 3 {
			c.pod(fmt.Sprintf("a-%d", i), "a", 3, 1, 100, ownedByJob("job"))
			c.finish(fmt.Sprintf("a-%d", i))
		}
		_, msg := c.result(c.pod("a-3", "a", 3, 1, 100, ownedByJob("job")))
		assert.Contains(t, msg, "have=1 need=3")
	})
	for name, tt := range map[string]struct {
		start time.Duration
		want  string
	}{
		"siblings ran while the last one waited": {time.Minute, ""},
		"siblings ran before it was created":     {-time.Minute, "have=1 need=3"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 2)
			created := time.Now()
			for i := range 2 {
				name := fmt.Sprintf("a-%d", i)
				c.pod(name, "a", 3, 1, 100)
				c.sync(name, func(p *corev1.Pod) {
					p.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, StartTime: &metav1.Time{Time: created.Add(tt.start)}}
				})
			}
			_, msg := c.result(c.pod("a-2", "a", 3, 1, 100, func(p *corev1.Pod) { p.CreationTimestamp = metav1.Time{Time: created} }))
			if tt.want == "" {
				assert.Empty(t, msg)
			} else {
				assert.Contains(t, msg, tt.want)
			}
		})
	}
}

// Without a tier limit the first member may run on a node outside the topology.
func TestGangLastMemberWithoutTierLimit(t *testing.T) {
	nodes := append(cceTopologyNodes()[:2:2], &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unlabeled"}})
	c := newGangCluster(t, nodes, 2)
	noTier := func(p *corev1.Pod) { delete(p.Annotations, util.TopologyHighestTierAnnotationKey) }
	first, last := c.pod("a-0", "a", 2, 1, 100, noTier), c.pod("a-1", "a", 2, 1, 100, noTier)
	c.place(first, "unlabeled")
	c.place(last)
}

// kube-scheduler asks whether the last member fits once the victim is gone. The
// CPU of the victim must not count against it.
func TestGangLastMemberCanPreempt(t *testing.T) {
	c := newGangCluster(t, rackNodes(2), 1)
	c.s.pdbLister = policylisters.NewPodDisruptionBudgetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	c.s.pdbSynced = func() bool { return true }
	cpu := func(value string, priority int32) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"cpu": resource.MustParse(value)}
			p.Spec.Priority = &priority
		}
	}
	first, last := c.pod("a-0", "a", 2, 1, 100, cpu("4", 100)), c.pod("a-1", "a", 2, 1, 100, cpu("4", 100))
	c.place(first, "node0")
	c.occupy(c.pod("low", "", 0, 0, 100, cpu("8", 0)), "node1")
	res, err := c.s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: last, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{
		"node1": {Pods: []*extenderv1.MetaPod{{UID: "low"}}},
	}})
	require.NoError(t, err)
	assert.Contains(t, res.NodeNameToMetaVictims, "node1")
}

// The first gang member must be able to preempt too. Gang feasibility used to
// keep the victim on the node, so the first member never saw the free CPU.
func TestGangFirstMemberCanPreempt(t *testing.T) {
	c := newGangCluster(t, rackNodes(2), 1)
	c.s.pdbLister = policylisters.NewPodDisruptionBudgetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	c.s.pdbSynced = func() bool { return true }
	cpu := func(value string, priority int32) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"cpu": resource.MustParse(value)}
			p.Spec.Priority = &priority
		}
	}
	first, last := c.pod("a-0", "a", 2, 1, 100, cpu("4", 100)), c.pod("a-1", "a", 2, 1, 100, cpu("4", 100))
	c.place(c.pod("low-0", "", 0, 0, 100, cpu("8", 0)), "node0")
	c.place(c.pod("low-1", "", 0, 0, 100, cpu("8", 0)), "node1")
	_ = last
	res, err := c.s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: first, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{
		"node0": {Pods: []*extenderv1.MetaPod{{UID: "low-0"}}},
		"node1": {Pods: []*extenderv1.MetaPod{{UID: "low-1"}}},
	}})
	require.NoError(t, err)
	assert.NotEmpty(t, res.NodeNameToMetaVictims)
}

// A sibling that cannot preempt its node must keep that occupant visible, or
// the first member would evict for a gang that still cannot fit.
func TestGangFirstMemberDoesNotIgnoreSiblingBlocker(t *testing.T) {
	c := newGangCluster(t, rackNodes(2), 1)
	c.s.pdbLister = policylisters.NewPodDisruptionBudgetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	c.s.pdbSynced = func() bool { return true }
	cpu := func(value string, priority int32) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"cpu": resource.MustParse(value)}
			p.Spec.Priority = &priority
		}
	}
	first := c.pod("a-0", "a", 2, 1, 100, cpu("4", 100))
	c.pod("a-1", "a", 2, 1, 100, cpu("4", 10))
	c.place(c.pod("mid-0", "", 0, 0, 100, cpu("8", 50)), "node0")
	c.place(c.pod("mid-1", "", 0, 0, 100, cpu("8", 50)), "node1")
	res, err := c.s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: first, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{
		"node0": {Pods: []*extenderv1.MetaPod{{UID: "mid-0"}}},
		"node1": {Pods: []*extenderv1.MetaPod{{UID: "mid-1"}}},
	}})
	require.NoError(t, err)
	assert.Empty(t, res.NodeNameToMetaVictims, "the sibling cannot preempt the occupant on the other node")
}

// A sibling with PreemptionPolicy Never cannot evict, so its node stays blocked.
func TestGangSiblingPreemptNeverKeepsOccupantVisible(t *testing.T) {
	c := newGangCluster(t, rackNodes(2), 1)
	c.s.pdbLister = policylisters.NewPodDisruptionBudgetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	c.s.pdbSynced = func() bool { return true }
	cpu := func(value string, priority int32) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"cpu": resource.MustParse(value)}
			p.Spec.Priority = &priority
		}
	}
	never := corev1.PreemptNever
	first := c.pod("a-0", "a", 2, 1, 100, cpu("4", 100))
	c.pod("a-1", "a", 2, 1, 100, cpu("4", 100), func(p *corev1.Pod) { p.Spec.PreemptionPolicy = &never })
	c.place(c.pod("low-0", "", 0, 0, 100, cpu("8", 0)), "node0")
	c.place(c.pod("low-1", "", 0, 0, 100, cpu("8", 0)), "node1")
	res, err := c.s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: first, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{
		"node0": {Pods: []*extenderv1.MetaPod{{UID: "low-0"}}},
		"node1": {Pods: []*extenderv1.MetaPod{{UID: "low-1"}}},
	}})
	require.NoError(t, err)
	assert.Empty(t, res.NodeNameToMetaVictims, "a Never sibling must not hide the occupant on the other node")
}

// Occupants of the candidate node stay visible unless this plan already
// selected them. Hiding one the sibling could evict would return a victim set
// that live Filter later rejects.
func TestGangPreemptKeepsCandidateNodeOccupantVisible(t *testing.T) {
	c := newGangCluster(t, rackNodes(2), 1)
	c.s.pdbLister = policylisters.NewPodDisruptionBudgetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	c.s.pdbSynced = func() bool { return true }
	cpu := func(value string, priority int32) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"cpu": resource.MustParse(value)}
			p.Spec.Priority = &priority
		}
	}
	first := c.pod("a-0", "a", 2, 1, 100, cpu("4", 50))
	c.pod("a-1", "a", 2, 1, 100, cpu("4", 100))
	c.place(c.pod("mid-0", "", 0, 0, 100, cpu("8", 80)), "node0")
	c.place(c.pod("low-1", "", 0, 0, 100, cpu("8", 0)), "node1")
	res, err := c.s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: first, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{
		"node0": {},
		"node1": {Pods: []*extenderv1.MetaPod{{UID: "low-1"}}},
	}})
	require.NoError(t, err)
	assert.NotContains(t, res.NodeNameToMetaVictims, "node0",
		"the candidate node occupant must stay visible when this plan did not select it")
	require.Contains(t, res.NodeNameToMetaVictims, "node1")
	victims := res.NodeNameToMetaVictims["node1"]
	require.NotNil(t, victims)
	found := false
	for _, victim := range victims.Pods {
		if victim != nil && victim.UID == "low-1" {
			found = true
			break
		}
	}
	assert.True(t, found, "node1 must keep victim low-1")
}

// A launcher shares the job label with the workers, but is not in the gang.
func TestGangIgnoresLauncherWithoutGangSize(t *testing.T) {
	const label = "training.kubeflow.org/job-name"
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	inJob := func(p *corev1.Pod) {
		p.Labels = map[string]string{label: "mpi"}
		delete(p.Annotations, util.TopologyGroupAnnotationKey)
	}
	c.pod("launcher", "", 0, 0, 0, inJob, func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		p.Spec.NodeName = "node0"
	})
	worker := c.pod("w-0", "", 2, 1, 100, inJob)
	_, msg := c.result(worker)
	assert.Contains(t, msg, "have=1 need=2")
	c.pod("w-1", "", 2, 1, 100, inJob)
	assert.NotEmpty(t, c.filter(worker))
}

// A hard group without a gang size still has to ignore a CPU launcher that
// landed on a node with no topology labels.
func TestHardGroupIgnoresLauncherWithoutGangSize(t *testing.T) {
	nodes := append(cceTopologyNodes()[:2], &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unlabeled"}})
	c := newGangCluster(t, nodes, 2)
	inJob := func(p *corev1.Pod) {
		p.Labels = map[string]string{"job-name": "mpi"}
		p.Annotations = map[string]string{
			util.TopologyModeAnnotationKey:        util.TopologyModeHard,
			util.TopologyHighestTierAnnotationKey: "1",
		}
	}
	c.pod("launcher", "", 0, 0, 0, func(p *corev1.Pod) {
		p.Labels = map[string]string{"job-name": "mpi"}
		p.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		p.Spec.NodeName = "unlabeled"
	})
	worker := c.pod("w-0", "", 0, 0, 100, inJob)
	assert.NotEmpty(t, c.filter(worker), "the launcher must not pin the hard group to the unlabeled node")
}

// Claims live in memory. A new leader must not give the rack of a half placed
// gang to the gang that happens to ask first.
func TestGangClaimSurvivesRestart(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a, b := c.gang("a", 3, 1, 100), c.gang("b", 2, 1, 100)
	c.place(a[0])
	topologyView := c.s.topology.Load()
	c.s.onStoppedLeading()
	c.s.topologyDomainLease.Clear()
	c.s.topology.Store(topologyView)
	c.s.synced.Store(true)

	assert.Empty(t, c.filter(b[0]))
	c.place(a[1])
	c.place(a[2])
}

// A lost leadership can leave an admission behind. It must not refuse a Pod
// that needs no claim, because its gang is already complete.
func TestGangExtraPodIgnoresOldAdmission(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 2, 1, 100)
	extra := c.pod("a-2", "a", 2, 1, 100)
	c.place(a[0])
	c.place(a[1])
	c.s.topologyGangLeaseAdmitted[extra.UID] = topologyGroupKey(extra)
	c.place(extra)
}

// Deleting a waiting member must not give the rack away before a replacement
// can bind.
func TestGangKeepsClaimWhenWaitingMemberDeleted(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 1)
	a, b := c.gang("a", 2, 1, 100), c.gang("b", 2, 1, 100)
	c.place(a[0])
	c.remove(a[1].Name)
	assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])),
		"deleting the waiter must keep the claim")
	assert.Empty(t, c.filter(b[0]), "the half placed gang still owns the rack")
	replacement := c.pod("a-1-new", "a", 2, 1, 100)
	c.place(replacement)
}

// A finished gang that loses one member must keep that place for the replacement.
func TestGangKeepsPlaceForReplacement(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 1)
	a, b := c.gang("a", 2, 1, 100), c.gang("b", 2, 1, 100)
	c.place(a[0])
	c.place(a[1])
	c.remove(a[1].Name)
	assert.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])),
		"the replacement still needs the claimed rack")
	assert.Empty(t, c.filter(b[0]), "the replacement still needs the claimed rack")
	c.place(c.pod("a-1-new", "a", 2, 1, 100))
}

// A sharing Pod that can join a card already in use does not take a free
// exclusive card the remaining gang member still needs.
func TestGangHoldLetsSharingPodUseOccupiedCard(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 3, 1, 100)
	c.place(a[0])
	info, ok := c.s.podManager.GetPod(a[0])
	require.True(t, ok)
	require.NotEmpty(t, info.Devices[nvidia.NvidiaGPUDevice])
	require.NotEmpty(t, info.Devices[nvidia.NvidiaGPUDevice][0])
	taken := info.Devices[nvidia.NvidiaGPUDevice][0][0].UUID
	shareNode, shareGPU := c.nodeNames[0], 0
	if taken == shareNode+"-gpu-0" {
		shareGPU = 1
	}
	shareUUID := fmt.Sprintf("%s-gpu-%d", shareNode, shareGPU)
	shareUsed := c.pod("share-used", "", 0, 0, 50)
	shareUsed.Spec.NodeName = shareNode
	require.NoError(t, c.pods.Update(shareUsed))
	require.True(t, c.s.podManager.AddPod(shareUsed, shareNode, device.PodDevices{
		nvidia.NvidiaGPUDevice: {{{UUID: shareUUID, Type: nvidia.NvidiaGPUDevice, Usedmem: 100, Usedcores: 50, Slots: 1}}},
	}))
	assert.Empty(t, c.filter(c.pod("plain-exclusive", "", 0, 0, 100)),
		"an exclusive Pod must not take a free card the gang still needs")
	shareNodeFit := c.filter(c.pod("plain-share-uuid", "", 0, 0, 50, func(p *corev1.Pod) {
		p.Annotations = map[string]string{nvidia.GPUUseUUID: shareUUID}
	}))
	assert.Equal(t, shareNode, shareNodeFit, "a sharing Pod restricted to the occupied card may join it")
}

// An unrestricted sharing Pod must not be admitted onto a node that still has
// a free exclusive card the remaining gang member needs. Default spread would
// otherwise place it on that free card.
func TestGangHoldRejectsSharingPodThatCanTakeReservedCard(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 1)
	a := c.gang("a", 2, 1, 100)
	c.place(a[0], "node0")
	assert.Empty(t, c.filter(c.pod("plain-share", "", 0, 0, 50), "node1"),
		"sharing can still take the last free card on the other node")
}

// Init and app containers do not run together, so the remaining member needs
// one card rather than the sum of both requests.
func TestGangHoldCountsConcurrentInitAndAppDemand(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	initAndApp := func(p *corev1.Pod) {
		p.Spec.InitContainers = []corev1.Container{{
			Name: "init",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"hami.io/gpu":      *resource.NewQuantity(1, resource.DecimalSI),
				"hami.io/gpucores": *resource.NewQuantity(100, resource.DecimalSI),
				"hami.io/gpumem":   *resource.NewQuantity(100, resource.DecimalSI),
			}},
		}}
	}
	first := c.pod("a-0", "a", 2, 1, 100)
	c.pod("a-1", "a", 2, 1, 100, initAndApp)
	c.place(first, "node0")
	c.place(c.pod("plain-used", "", 0, 0, 100))
	live, known := c.s.topologyClaimLiveDeviceDemand(topologyGroupKey(first))
	require.True(t, known)
	assert.Equal(t, 1, live)
	assert.NotEmpty(t, c.filter(c.pod("plain-after", "", 0, 0, 100)),
		"one leftover card is enough when the remaining member needs one concurrent device")
}

// Extra pending Pods beyond the remaining quorum must not inflate the hold.
func TestGangHoldLimitsDemandToRemainingQuorum(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	a := c.gang("a", 2, 1, 100)
	c.place(a[0])
	c.place(c.pod("plain-used", "", 0, 0, 100))
	c.pod("a-extra", "a", 2, 1, 100)
	live, known := c.s.topologyClaimLiveDeviceDemand(topologyGroupKey(a[0]))
	require.True(t, known)
	assert.Equal(t, 1, live)
	assert.NotEmpty(t, c.filter(c.pod("plain-after", "", 0, 0, 100)),
		"only the remaining quorum slot is protected")
}

// A succeeded member already filled its slot, so the claim is released.
func TestGangSucceededMemberReleasesClaim(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 1)
	a := c.gang("a", 2, 1, 100)
	c.place(a[0])
	c.place(a[1])
	c.finish(a[1].Name)
	assert.False(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])))
	assert.NotEmpty(t, c.filter(c.pod("plain-after", "", 0, 0, 100)))
}

func TestTopologyGangHoldProtectsMatchingDeviceType(t *testing.T) {
	require.NoError(t, initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
		ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
	}}))
	tree := topologyTestScheduler(t, cceTopologyNodes()[:2]).topologySnapshot().tree
	usage := map[string]*NodeUsage{
		"node0": {Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
			{Device: &device.DeviceUsage{ID: "node0-gpu-0", Type: "NVIDIA A100-SXM4-40GB", DeviceVendor: nvidia.NvidiaGPUDevice, Health: true, Count: 10, Totalcore: 100, Totalmem: 8192}},
			{Device: &device.DeviceUsage{ID: "node0-other-0", Type: "OTHER", DeviceVendor: "OTHER", Health: true, Count: 10, Totalcore: 100, Totalmem: 8192}},
		}}},
		"node1": {Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
			{Device: &device.DeviceUsage{ID: "node1-other-0", Type: "OTHER", DeviceVendor: "OTHER", Health: true, Used: 1, Usedcores: 50, Usedmem: 100, Count: 10, Totalcore: 100, Totalmem: 8192}},
		}}},
	}
	claim := topologyForeignClaim{gangKey: "a", nodes: []string{"node0", "node1"}, remaining: 1}
	live := map[string]topologyGangHoldDemand{"a": {known: true, byType: map[string]int{nvidia.NvidiaGPUDevice: 1}}}
	task := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "c",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"hami.io/gpu":      *resource.NewQuantity(1, resource.DecimalSI),
			"hami.io/gpucores": *resource.NewQuantity(100, resource.DecimalSI),
			"hami.io/gpumem":   *resource.NewQuantity(100, resource.DecimalSI),
		}},
	}}}}
	s := &Scheduler{}
	assert.False(t, s.topologyGangHoldAllows(tree, usage, []topologyForeignClaim{claim}, live, task, "node0"),
		"taking the last NVIDIA card must fail even when another device type is free")
}

func TestTopologyGangHoldCountsModelNamedNVIDIADevices(t *testing.T) {
	require.NoError(t, initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
		ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem",
		ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1,
	}}))
	tree := topologyTestScheduler(t, cceTopologyNodes()[:2]).topologySnapshot().tree
	usage := map[string]*NodeUsage{
		"node0": {Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
			{Device: &device.DeviceUsage{ID: "node0-gpu-0", Type: "NVIDIA A100-SXM4-40GB", DeviceVendor: nvidia.NvidiaGPUDevice, Health: true, Count: 10, Totalcore: 100, Totalmem: 8192}},
			{Device: &device.DeviceUsage{ID: "node0-gpu-1", Type: "NVIDIA A100-SXM4-40GB", DeviceVendor: nvidia.NvidiaGPUDevice, Health: true, Count: 10, Totalcore: 100, Totalmem: 8192}},
		}}},
		"node1": {Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
			{Device: &device.DeviceUsage{ID: "node1-gpu-0", Type: "NVIDIA A100-SXM4-40GB", DeviceVendor: nvidia.NvidiaGPUDevice, Health: true, Used: 1, Usedcores: 100, Usedmem: 100, Count: 10, Totalcore: 100, Totalmem: 8192}},
		}}},
	}
	claim := topologyForeignClaim{gangKey: "a", nodes: []string{"node0", "node1"}, remaining: 1}
	live := map[string]topologyGangHoldDemand{"a": {known: true, byType: map[string]int{nvidia.NvidiaGPUDevice: 1}}}
	task := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "c",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"hami.io/gpu":      *resource.NewQuantity(1, resource.DecimalSI),
			"hami.io/gpucores": *resource.NewQuantity(100, resource.DecimalSI),
			"hami.io/gpumem":   *resource.NewQuantity(100, resource.DecimalSI),
		}},
	}}}}
	s := &Scheduler{}
	assert.True(t, s.topologyGangHoldAllows(tree, usage, []topologyForeignClaim{claim}, live, task, "node0"),
		"a surplus model-named NVIDIA card must stay usable by an ordinary Pod")
}

func TestGangFilterPodLevelRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		cpu  string
		fits bool
	}{
		{name: "exceeds node capacity", cpu: "5"},
		{name: "fits node capacity", cpu: "4", fits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := cceTopologyNodes()[:1]
			nodes[0].Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}
			c := newGangCluster(t, nodes, 2)
			podResources := func(p *corev1.Pod) {
				p.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(tc.cpu)}}
				p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
			}
			first := c.pod("first", "pod-level", 2, 1, 50, podResources)
			c.pod("second", "pod-level", 2, 1, 50, podResources)
			assert.Equal(t, tc.fits, c.filter(first) != "")
		})
	}
}

func TestGangFilterRejectsMissingHugepages(t *testing.T) {
	nodes := cceTopologyNodes()[:1]
	nodes[0].Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("8Gi")}
	c := newGangCluster(t, nodes, 2)
	first := c.pod("first", "hugepages", 2, 1, 50)
	c.pod("second", "hugepages", 2, 1, 50, func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceName("hugepages-2Mi"): resource.MustParse("2Mi"),
		}
		p.Spec.Containers[0].Resources.Limits[corev1.ResourceName("hugepages-2Mi")] = resource.MustParse("2Mi")
	})
	assert.Empty(t, c.filter(first), "gang must not start when its sibling needs unavailable hugepages")
	node := nodes[0].DeepCopy()
	node.Status.Allocatable[corev1.ResourceName("hugepages-2Mi")] = resource.MustParse("2Mi")
	require.NoError(t, c.nodeIndexer.Update(node))
	assert.NotEmpty(t, c.filter(first), "gang can fit after the node advertises the requested hugepages")
}

// An extended resource such as RDMA is no different from hugepages here: a
// node that does not advertise it cannot run the sibling the gang waits for.
func TestGangFilterRejectsMissingExtendedResource(t *testing.T) {
	nodes := cceTopologyNodes()[:1]
	nodes[0].Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("8Gi")}
	c := newGangCluster(t, nodes, 2)
	first := c.pod("first", "extended-resource", 2, 1, 50)
	c.pod("second", "extended-resource", 2, 1, 50, func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceName("rdma/hca"): resource.MustParse("1"),
		}
		p.Spec.Containers[0].Resources.Limits[corev1.ResourceName("rdma/hca")] = resource.MustParse("1")
	})
	assert.Empty(t, c.filter(first), "gang must not start when its sibling needs an extended resource the node does not advertise")
	node := nodes[0].DeepCopy()
	node.Status.Allocatable[corev1.ResourceName("rdma/hca")] = resource.MustParse("1")
	require.NoError(t, c.nodeIndexer.Update(node))
	assert.NotEmpty(t, c.filter(first), "gang can fit after the node advertises the requested extended resource")
}

// HAMi backend resources that are not advertised in node allocatable must not
// be mistaken for a missing extended resource. The device fit decides them.
func TestGangFilterAllowsHAMIBackendResources(t *testing.T) {
	for name, tc := range map[string]struct {
		resource corev1.ResourceName
		value    string
	}{
		"nvidia memory percentage": {resource: "hami.io/gpumem-percentage", value: "50"},
		"nvidia priority":          {resource: "hami.io/priority", value: "5"},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := cceTopologyNodes()[:1]
			nodes[0].Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("8Gi")}
			c := newGangCluster(t, nodes, 2)
			require.NoError(t, initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
				ResourceCountName:            "hami.io/gpu",
				ResourceMemoryName:           "hami.io/gpumem",
				ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
				ResourcePriority:             "hami.io/priority",
				ResourceCoreName:             "hami.io/gpucores",
				DefaultGPUNum:                1,
			}}))
			requestBackendResource := func(p *corev1.Pod) {
				limits := p.Spec.Containers[0].Resources.Limits
				if tc.resource == "hami.io/gpumem-percentage" {
					delete(limits, "hami.io/gpumem")
				}
				limits[tc.resource] = resource.MustParse(tc.value)
				p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{tc.resource: resource.MustParse(tc.value)}
			}
			first := c.pod("first", "backend-res", 2, 1, 50, requestBackendResource)
			c.pod("second", "backend-res", 2, 1, 50, requestBackendResource)
			assert.NotEmpty(t, c.filter(first), "a node need not advertise HAMi backend resources in its allocatable")
		})
	}
}

func TestDeviceResourceNamesCoverBackendManagedResources(t *testing.T) {
	require.NoError(t, initTestDevices(t, &config.Config{
		NvidiaConfig: nvidia.NvidiaConfig{
			ResourceCountName:            "hami.io/gpu",
			ResourceMemoryName:           "hami.io/gpumem",
			ResourceMemoryPercentageName: "hami.io/gpumem-percentage",
			ResourcePriority:             "hami.io/priority",
			ResourceCoreName:             "hami.io/gpucores",
		},
		AMDGPUConfig: amd.AMDConfig{
			ResourceCountName:            "amd.com/gpu",
			ResourceMemoryName:           "amd.com/gpumem",
			ResourceMemoryPercentageName: "amd.com/gpumem-percentage",
			ResourceCoreName:             "amd.com/gpucores",
		},
	}))
	names := deviceResourceNames()
	for _, name := range []corev1.ResourceName{
		"hami.io/gpu", "hami.io/gpumem", "hami.io/gpucores",
		"hami.io/gpumem-percentage", "hami.io/priority",
		"amd.com/gpu", "amd.com/gpumem", "amd.com/gpucores", "amd.com/gpumem-percentage",
	} {
		assert.True(t, names[string(name)], "%s should be owned by a HAMi backend", name)
	}
	for _, name := range []corev1.ResourceName{"rdma/hca", "example.com/foo"} {
		assert.False(t, names[string(name)], "%s is not a HAMi backend resource", name)
	}
}

// Pod-level hugepages are still a request for a page size the node must
// advertise; a missing size must not be treated as unconstrained.
func TestGangFilterRejectsMissingPodLevelHugepages(t *testing.T) {
	for name, podResources := range map[string]func() *corev1.ResourceRequirements{
		"request and limit": func() *corev1.ResourceRequirements {
			return &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"hugepages-2Mi": resource.MustParse("2Mi")},
				Limits:   corev1.ResourceList{"hugepages-2Mi": resource.MustParse("2Mi")},
			}
		},
		"request only": func() *corev1.ResourceRequirements {
			return &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"hugepages-2Mi": resource.MustParse("2Mi")},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := cceTopologyNodes()[:1]
			nodes[0].Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("8Gi")}
			c := newGangCluster(t, nodes, 2)
			first := c.pod("first", "pod-hugepages", 2, 1, 50)
			c.pod("second", "pod-hugepages", 2, 1, 50, func(p *corev1.Pod) {
				p.Spec.Resources = podResources()
			})
			assert.Empty(t, c.filter(first), "gang must not start when a sibling needs pod-level hugepages the node does not advertise")
			node := nodes[0].DeepCopy()
			node.Status.Allocatable[corev1.ResourceName("hugepages-2Mi")] = resource.MustParse("2Mi")
			require.NoError(t, c.nodeIndexer.Update(node))
			assert.NotEmpty(t, c.filter(first), "gang can fit after the node advertises the requested hugepages")
		})
	}
}

func TestGangFilterInitBeforeSidecarFits(t *testing.T) {
	nodes := cceTopologyNodes()[:1]
	nodes[0].Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("5"), corev1.ResourceMemory: resource.MustParse("8Gi")}
	c := newGangCluster(t, nodes, 2)
	first := c.pod("first", "init-order", 2, 1, 50)
	c.pod("second", "init-order", 2, 1, 50, func(p *corev1.Pod) {
		always := corev1.ContainerRestartPolicyAlways
		cpu := func(q string) corev1.ResourceRequirements {
			return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(q)}}
		}
		p.Spec.InitContainers = []corev1.Container{{Name: "init", Resources: cpu("4")}, {Name: "sidecar", RestartPolicy: &always, Resources: cpu("4")}}
		p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	})
	assert.NotEmpty(t, c.filter(first), "the later sidecar does not overlap the first init container")
}

// Members that share a card need no free card, only room on a used one.
func TestGangHoldLeavesRoomForFractionalMembers(t *testing.T) {
	for _, tt := range []struct {
		name          string
		gpus          int
		member, plain int64
		deleteWaiter  bool
		fits          bool
	}{
		{name: "one card with room for both", gpus: 1, member: 30, plain: 10, fits: true},
		{name: "one card without room for both", gpus: 1, member: 50, plain: 10},
		{name: "a second card takes the member", gpus: 2, member: 30, plain: 10, fits: true},
		{name: "the deleted member is still counted", gpus: 1, member: 50, plain: 10, deleteWaiter: true},
		{name: "the replacement still has room", gpus: 1, member: 30, plain: 10, deleteWaiter: true, fits: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:1], tt.gpus)
			a := c.gang("a", 2, 1, tt.member)
			c.place(a[0])
			if tt.deleteWaiter {
				c.remove(a[1].Name)
				a[1] = nil
			}
			assert.Equal(t, tt.fits, c.filter(c.pod("plain", "", 0, 0, tt.plain)) != "")
			if a[1] != nil {
				c.place(a[1])
			}
		})
	}
}

// The rack has enough free cards for both, but not on a node the member can use.
func TestGangHoldKeepsANodeTheMemberCanUse(t *testing.T) {
	gpus := func(n int64) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = *resource.NewQuantity(n, resource.DecimalSI)
		}
	}
	annotate := func(key, value string) func(*corev1.Pod) {
		return func(p *corev1.Pod) { metav1.SetMetaDataAnnotation(&p.ObjectMeta, key, value) }
	}
	spread := annotate(util.NodeSchedulerPolicyAnnotationKey, util.NodeSchedulerPolicySpread.String())
	h100 := annotate(nvidia.GPUInUse, "H100")
	onePerNode := func(p *corev1.Pod) {
		p.Labels = map[string]string{"job": "a"}
		p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey: corev1.LabelHostname, LabelSelector: &metav1.LabelSelector{MatchLabels: p.Labels},
			}},
		}}
	}
	for _, tt := range []struct {
		name string
		// used is how many of the 4 cards are taken on node1 and node2.
		used     [2]int
		a100     string
		member   []func(*corev1.Pod)
		ordinary []func(*corev1.Pod)
		// want is how many of 6 ordinary Pods the nodes take, in any order.
		want []int
	}{
		{name: "one node stays whole", member: []func(*corev1.Pod){gpus(4)}, ordinary: []func(*corev1.Pod){spread}, want: []int{4}},
		{name: "a partly used node stays usable", used: [2]int{0, 2}, member: []func(*corev1.Pod){gpus(4)}, ordinary: []func(*corev1.Pod){spread}, want: []int{2}},
		{name: "cards of another type are no replacement", a100: "node2", member: []func(*corev1.Pod){gpus(4), h100}, ordinary: []func(*corev1.Pod){h100}, want: nil},
		{name: "cards of another type stay usable", a100: "node2", member: []func(*corev1.Pod){gpus(4), h100}, ordinary: []func(*corev1.Pod){spread}, want: []int{4}},
		{name: "one member per node", used: [2]int{3, 4}, member: []func(*corev1.Pod){onePerNode}, ordinary: []func(*corev1.Pod){spread}, want: []int{3}},
	} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, late member %t", tt.name, late), func(t *testing.T) {
				c := newGangCluster(t, rackNodes(3), 4)
				for i, name := range c.nodeNames {
					info, err := c.s.GetNode(name)
					require.NoError(t, err)
					for j := range info.Devices[nvidia.NvidiaGPUDevice] {
						info.Devices[nvidia.NvidiaGPUDevice][j].Type = "NVIDIA-H100"
						if name == tt.a100 {
							info.Devices[nvidia.NvidiaGPUDevice][j].Type = "NVIDIA-A100"
						}
					}
					c.s.addNode(name, info)
					for gpu := 0; i > 0 && gpu < tt.used[i-1]; gpu++ {
						occupyGPU(c, c.pod(fmt.Sprintf("used-%s-%d", name, gpu), "", 0, 0, 100), name, gpu)
					}
				}
				first, second := c.pod("a-0", "a", 2, 1, 100, tt.member...), c.pod("a-1", "a", 2, 1, 100, tt.member...)
				c.place(first, "node0")
				if late {
					c.remove(second.Name)
				}
				got := make(map[string]int)
				for i := range 6 {
					pod := c.pod(fmt.Sprintf("ordinary-%d", i), "", 0, 0, 100, tt.ordinary...)
					if node := c.filter(pod); node != "" {
						require.Empty(t, c.bind(pod, node))
						got[node]++
					}
				}
				assert.Equal(t, tt.want, slices.Sorted(maps.Values(got)))
				if late {
					second = c.pod("a-1-new", "a", 2, 1, 100, tt.member...)
				}
				c.place(second)
			})
		}
	}
}

// The trial placement has to see what kube-scheduler and Filter see.
func TestGangHoldTrialMatchesTheRealPlacement(t *testing.T) {
	const index = "batch.kubernetes.io/job-completion-index"
	request := func(gpus, cpus int64) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Limits["hami.io/gpu"] = *resource.NewQuantity(gpus, resource.DecimalSI)
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"cpu": *resource.NewQuantity(cpus, resource.DecimalSI)}
		}
	}
	indexed := func(i string) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.Labels = map[string]string{index: i} }
	}
	port := func(p *corev1.Pod) { p.Spec.Containers[0].Ports = []corev1.ContainerPort{{HostPort: 8080}} }
	amdCard := func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"amd.com/gpu": resource.MustParse("1"), "amd.com/gpumem": resource.MustParse("100")}
	}
	remoteCard := func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"hami.io/remote-gpu": resource.MustParse("1")}
	}
	remoteServer := func(c *gangCluster) {
		server := lupineServerNode("server", "10.0.0.5", []*device.DeviceInfo{fleetGPU("GPU-remote", 8192)})
		_, err := c.api.CoreV1().Nodes().Create(t.Context(), server, metav1.CreateOptions{})
		require.NoError(t, err)
		info, err := c.s.GetNode("node1")
		require.NoError(t, err)
		remote, err := device.GetDevices()[remotegpu.RemoteGPUCommonWord].GetNodeDevices(*info.Node)
		require.NoError(t, err)
		require.Len(t, remote, 1)
		info.Devices[remotegpu.RemoteGPUCommonWord] = []device.DeviceInfo{*remote[0]}
		c.s.addNode("node1", info)
	}
	cpu := func(n string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"cpu": resource.MustParse(n)}
		}
	}
	lowCPU := func(names ...string) func(*gangCluster) {
		return func(c *gangCluster) {
			for _, name := range names {
				c.updateNode(name, func(n *corev1.Node) { n.Status.Allocatable["cpu"] = resource.MustParse("2") })
			}
		}
	}
	// resident is a Pod on node1 without a device.
	resident := func(mutate func(*corev1.Pod)) func(*gangCluster) {
		return func(c *gangCluster) {
			c.pod("resident", "", 0, 0, 0, mutate, func(p *corev1.Pod) {
				p.Spec.NodeName, p.Spec.Containers[0].Resources.Limits = "node1", nil
			})
		}
	}
	type mutate = []func(*corev1.Pod)
	for _, tt := range []struct {
		name         string
		gpus         int
		member, core int64
		change       func(*gangCluster)
		waiting      [2]mutate
		ordinary     mutate
		node         string
		fits         bool
	}{
		{name: "same host port on another device type", gpus: 1, member: 100, waiting: [2]mutate{{port}, {port}}, ordinary: mutate{amdCard, port}, node: "node1"},
		{name: "another device type", gpus: 1, member: 100, waiting: [2]mutate{{port}, {port}}, ordinary: mutate{amdCard}, node: "node1", fits: true},
		{name: "a resident uses the CPU of the other node", gpus: 4, member: 100, core: 100, change: resident(request(0, 6)), waiting: [2]mutate{{request(4, 4)}}, node: "node2"},
		{name: "the other node has too little CPU", gpus: 4, member: 100, core: 100, change: lowCPU("node1"), waiting: [2]mutate{{request(4, 4)}}, node: "node2"},
		{name: "another device type takes the CPU", gpus: 1, member: 100, change: lowCPU("node2"), waiting: [2]mutate{{request(1, 6)}}, ordinary: mutate{amdCard, cpu("4")}, node: "node1"},
		{name: "another device type leaves enough CPU", gpus: 1, member: 100, change: lowCPU("node2"), waiting: [2]mutate{{request(1, 6)}}, ordinary: mutate{amdCard, cpu("1")}, node: "node1", fits: true},
		{name: "same host port on a remote card", gpus: 1, member: 100, change: remoteServer, waiting: [2]mutate{{port}, {port}}, ordinary: mutate{remoteCard, port}, node: "node1"},
		{name: "the member with that port fits elsewhere", gpus: 1, member: 100, change: remoteServer, waiting: [2]mutate{{port}}, ordinary: mutate{remoteCard, port}, node: "node1", fits: true},
		{name: "the quota stops the gang anyway", gpus: 3, member: 100, change: func(c *gangCluster) {
			occupyGPU(c, c.pod("used", "", 0, 0, 100), "node2", 0)
			c.s.quotaManager.AddQuota(&corev1.ResourceQuota{
				ObjectMeta: metav1.ObjectMeta{Name: "cores", Namespace: "default"},
				Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits.hami.io/gpucores": resource.MustParse("600")}},
			})
		}, waiting: [2]mutate{{request(2, 0)}, {request(2, 0)}}, node: "node2", fits: true},
		{name: "no node has the CPU", gpus: 4, member: 100, core: 100, change: func(c *gangCluster) {
			lowCPU("node1", "node2")(c)
			occupyGPU(c, c.pod("used", "", 0, 0, 100), "node2", 0)
		}, waiting: [2]mutate{{request(4, 4)}}, node: "node1", fits: true},
		{name: "two members swap nodes", gpus: 4, member: 100, core: 100, waiting: [2]mutate{{request(4, 0)}, {request(1, 0)}}, node: "node1", fits: true},
		{name: "the index decides the node", gpus: 1, member: 70, core: 10, change: resident(func(p *corev1.Pod) {
			p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
					TopologyKey: corev1.LabelHostname, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{index: "0"}},
				}},
			}}
		}), waiting: [2]mutate{{indexed("0")}, {indexed("1")}}, node: "node1", fits: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newGangCluster(t, rackNodes(3), tt.gpus)
			require.NoError(t, initTestDevices(t, &config.Config{
				NvidiaConfig:    nvidia.NvidiaConfig{ResourceCountName: "hami.io/gpu", ResourceMemoryName: "hami.io/gpumem", ResourceCoreName: "hami.io/gpucores", DefaultGPUNum: 1},
				AMDGPUConfig:    amd.AMDConfig{ResourceCountName: "amd.com/gpu", ResourceMemoryName: "amd.com/gpumem", ResourceMemoryPercentageName: "amd.com/gpumem-percentage", ResourceCoreName: "amd.com/gpucores"},
				RemoteGPUConfig: remotegpu.RemoteGPUConfig{ResourceCountName: "hami.io/remote-gpu", ResourceMemoryName: "hami.io/remote-gpu-memory"},
			}))
			info, err := c.s.GetNode("node1")
			require.NoError(t, err)
			info.Devices[amd.AMDDevice] = []device.DeviceInfo{{ID: "amd-0", Count: 10, Devmem: 8192, Devcore: 100, Type: amd.AMDDevice, Health: true, DeviceVendor: amd.AMDDevice}}
			c.s.addNode("node1", info)
			size := 1
			for _, waiting := range tt.waiting {
				if waiting != nil {
					size++
				}
			}
			first := c.pod("a-0", "a", size, 1, tt.member, request(int64(tt.gpus), 0))
			for i := range size - 1 {
				c.pod(fmt.Sprintf("a-%d", i+1), "a", size, 1, tt.member, tt.waiting[i]...)
			}
			c.place(first, "node0")
			if tt.change != nil {
				tt.change(c)
			}
			assert.Equal(t, tt.fits, c.filter(c.pod("ordinary", "", 0, 0, tt.core, tt.ordinary...), tt.node) != "")
		})
	}
}

// A sidecar keeps its card while a later init container runs.
func TestTopologyPodDeviceDemandByPhase(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:1], 1)
	always := corev1.ContainerRestartPolicyAlways
	container := func(gpus int64, restart *corev1.ContainerRestartPolicy) corev1.Container {
		return corev1.Container{RestartPolicy: restart, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"hami.io/gpu": *resource.NewQuantity(gpus, resource.DecimalSI),
		}}}
	}
	sidecar, init := container(1, &always), container(2, nil)
	for name, tt := range map[string]struct {
		inits []corev1.Container
		want  int
	}{
		"app":              {want: 1},
		"init":             {inits: []corev1.Container{init}, want: 2},
		"sidecar":          {inits: []corev1.Container{sidecar}, want: 2},
		"sidecar and init": {inits: []corev1.Container{sidecar, init}, want: 3},
		"init and sidecar": {inits: []corev1.Container{init, sidecar}, want: 2},
	} {
		pod := c.pod(strings.ReplaceAll(name, " ", "-"), "", 0, 0, 100, func(p *corev1.Pod) { p.Spec.InitContainers = tt.inits })
		assert.Equal(t, tt.want, topologyPodDeviceNums(pod), name)
	}
}

// The gang waits for an NVIDIA card. A Pod for another vendor does not take one.
func TestTopologyGangHoldIgnoresOtherDeviceTypes(t *testing.T) {
	newGangCluster(t, cceTopologyNodes()[:1], 1)
	usage := map[string]*NodeUsage{"node0": {Devices: policy.DeviceUsageList{DeviceLists: []*policy.DeviceListsScore{
		{Device: &device.DeviceUsage{ID: "gpu-0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Health: true, Used: 1, Count: 1}},
		{Device: &device.DeviceUsage{ID: "other-0", Type: "OTHER", DeviceVendor: "OTHER", Health: true, Count: 1}},
	}}}}
	claims := []topologyForeignClaim{{gangKey: "a", nodes: []string{"node0"}, remaining: 1}}
	live := map[string]topologyGangHoldDemand{"a": {known: true, byType: map[string]int{nvidia.NvidiaGPUDevice: 1}}}
	assert.True(t, (&Scheduler{}).topologyGangHoldAllows(nil, usage, claims, live, &corev1.Pod{}, "node0"))
}

// The victims give back the quota that the whole gang needs, also on the node
// of the sibling.
func TestGangPreemptReclaimsVictimQuota(t *testing.T) {
	for _, tt := range []struct {
		quota int64
		fits  bool
	}{{quota: 200, fits: true}, {quota: 199}} {
		t.Run(fmt.Sprint(tt.quota), func(t *testing.T) {
			c := newGangCluster(t, rackNodes(2), 1)
			c.s.pdbLister = policylisters.NewPodDisruptionBudgetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
			c.s.pdbSynced = func() bool { return true }
			priority := func(value int32) func(*corev1.Pod) { return func(p *corev1.Pod) { p.Spec.Priority = &value } }
			first := c.pod("a-0", "a", 2, 1, 100, priority(100))
			c.pod("a-1", "a", 2, 1, 100, priority(100))
			c.place(c.pod("low-0", "", 0, 0, 100, priority(0)), "node0")
			c.place(c.pod("low-1", "", 0, 0, 100, priority(0)), "node1")
			c.s.quotaManager.AddQuota(&corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "default"}, Spec: corev1.ResourceQuotaSpec{
				Hard: corev1.ResourceList{"limits.hami.io/gpucores": *resource.NewQuantity(tt.quota, resource.DecimalSI)},
			}})
			res, err := c.s.Preempt(extenderv1.ExtenderPreemptionArgs{Pod: first, NodeNameToMetaVictims: map[string]*extenderv1.MetaVictims{"node0": {}, "node1": {}}})
			require.NoError(t, err)
			assert.Equal(t, tt.fits, len(res.NodeNameToMetaVictims) > 0)
			assert.False(t, c.s.quotaManager.FitQuotaForPod(first, 0, 100, nvidia.NvidiaGPUDevice), "live quota must stay charged")
		})
	}
}

// After a restart no waiting member is left to rebuild the claim from, so the
// bound members have to keep the place of the deleted one.
func TestGangClaimSurvivesRestartWithoutWaitingMember(t *testing.T) {
	for _, tt := range []struct {
		name string
		drop func(*gangCluster, *corev1.Pod)
		held bool
	}{
		{name: "deleted", drop: func(c *gangCluster, p *corev1.Pod) { c.remove(p.Name) }, held: true},
		{name: "succeeded", drop: func(c *gangCluster, p *corev1.Pod) { c.finish(p.Name) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:2], 1)
			a := c.gang("a", 2, 1, 100)
			c.place(a[0])
			c.place(a[1])
			tt.drop(c, a[1])
			topologyView := c.s.topology.Load()
			c.s.onStoppedLeading()
			c.s.topologyDomainLease.Clear()
			c.s.topology.Store(topologyView)
			c.s.synced.Store(true)

			assert.Equal(t, tt.held, c.filter(c.pod("plain", "", 0, 0, 100)) == "")
			if tt.held {
				c.place(c.pod("a-new", "a", 2, 1, 100))
			}
		})
	}
}

// What cannot be placed for sure keeps the hold.
func TestTopologyGangTryPlaceRefusesWhatItCannotPlace(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:1], 1)
	usage := map[string]*NodeUsage{}
	plain := c.pod("plain", "", 0, 0, 10)
	assert.Nil(t, c.s.topologyGangTryPlace([]string{"node0"}, usage, topologyGangHoldDemand{}, nil, plain, "node0"), "no known member")
	assert.Nil(t, c.s.topologyGangTryPlace([]string{"node0"}, usage, topologyGangHoldDemand{members: []*corev1.Pod{plain}}, nil, plain, "node0"), "no usage for the node")
	invalid := c.pod("invalid", "", 0, 0, 10, func(p *corev1.Pod) {
		p.Annotations = map[string]string{util.DeviceScoringWeightsAnnotationKey: "invalid"}
	})
	assert.Nil(t, c.s.topologyGangTryPlace([]string{"node0"}, usage, topologyGangHoldDemand{members: []*corev1.Pod{invalid}}, nil, nil, ""), "unreadable weights")
}

// The claim of a one-node rack moves to that node when the rack joins another
// one. Neither gang may then block the other until the TTL.
func TestGangsRecoverAfterRacksMerge(t *testing.T) {
	nodes := rackNodes(3)
	nodes[2].Labels["test-tier-1"] = "other"
	c := newGangCluster(t, nodes, 1)
	x, y := c.gang("x", 2, 1, 100), c.gang("y", 2, 1, 50)
	c.place(x[0], "node0")
	c.place(x[1], "node1")
	c.place(y[0], "node2")
	c.place(y[1], "node2")
	c.remove(x[1].Name)
	c.remove(y[1].Name)

	merged := rackNodes(3)
	for _, node := range merged {
		require.NoError(t, c.nodeIndexer.Update(node))
	}
	c.s.rebuildTopology(merged)
	c.place(c.pod("x-new", "x", 2, 1, 100))
	c.place(c.pod("y-new", "y", 2, 1, 50))
}
