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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

func TestGangNamespaceSelectorAntiAffinity(t *testing.T) {
	for _, tc := range []struct {
		name, namespaceTeam string
		wantFit, absent     bool
		unsynced            bool
		explicitNamespace   bool
	}{
		{name: "selected namespace", namespaceTeam: "ml"},
		{name: "unselected namespace", namespaceTeam: "other", wantFit: true},
		{name: "namespace not yet observed", absent: true, wantFit: true},
		{name: "namespace cache not yet synced", namespaceTeam: "ml", unsynced: true, wantFit: true},
		{name: "explicit namespace union", namespaceTeam: "other", explicitNamespace: true},
		{name: "explicit namespace while unsynced", namespaceTeam: "ml", unsynced: true, explicitNamespace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newGangCluster(t, cceTopologyNodes()[:1], 2)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", Labels: map[string]string{"team": tc.namespaceTeam}}}
			_, err := c.api.CoreV1().Namespaces().Create(context.Background(), ns, metav1.CreateOptions{})
			require.NoError(t, err)
			factory := informers.NewSharedInformerFactory(c.api, 0)
			if !tc.absent {
				require.NoError(t, factory.Core().V1().Namespaces().Informer().GetIndexer().Add(ns))
			}
			c.s.informerFactory = factory
			c.s.namespaceLister = factory.Core().V1().Namespaces().Lister()
			if tc.unsynced {
				c.s.namespaceSynced = func() bool { return false }
			}
			affinity := func(p *corev1.Pod) {
				p.Labels = map[string]string{"job": "train"}
				p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
						TopologyKey:       corev1.LabelHostname,
						LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"job": "train"}},
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "ml"}},
					}},
				}}
				if tc.explicitNamespace {
					p.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution[0].Namespaces = []string{"default"}
				}
			}
			first := c.pod("first", "train", 2, 1, 50, affinity)
			c.pod("second", "train", 2, 1, 50, affinity)
			got := len(c.filter(first)) > 0
			if got != tc.wantFit {
				t.Fatalf("gang fit = %t, want %t", got, tc.wantFit)
			}
		})
	}
}

func TestStartTopologyNamespaceInformer(t *testing.T) {
	oldClient, oldTiers, oldLeader := client.KubeClient, config.TopologyTierLabels, config.LeaderElect
	t.Cleanup(func() {
		client.KubeClient, config.TopologyTierLabels, config.LeaderElect = oldClient, oldTiers, oldLeader
	})
	client.KubeClient = fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "team", Labels: map[string]string{"team": "ml"},
	}})
	config.TopologyTierLabels, config.LeaderElect = "example.com/rack", false
	s := NewScheduler()
	require.NoError(t, s.Start())
	t.Cleanup(s.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, cache.WaitForCacheSync(ctx.Done(), s.namespaceSynced), "namespace cache did not sync")
	ns, err := s.namespaceLister.Get("team")
	require.NoError(t, err)
	require.Equal(t, "ml", ns.Labels["team"])
}

func TestGangClaimRestorationWithoutNamespaceCache(t *testing.T) {
	c := newGangCluster(t, cceTopologyNodes()[:2], 2)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", Labels: map[string]string{"team": "other"}}}
	factory := informers.NewSharedInformerFactory(c.api, 0)
	require.NoError(t, factory.Core().V1().Namespaces().Informer().GetIndexer().Add(ns))
	c.s.namespaceLister = factory.Core().V1().Namespaces().Lister()
	synced := true
	c.s.namespaceSynced = func() bool { return synced }
	affinity := func(p *corev1.Pod) {
		p.Labels = map[string]string{"job": "a"}
		p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:       corev1.LabelHostname,
				LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"job": "a"}},
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "ml"}},
			}},
		}}
	}
	a := []*corev1.Pod{c.pod("a-0", "a", 3, 1, 100, affinity), c.pod("a-1", "a", 3, 1, 100, affinity), c.pod("a-2", "a", 3, 1, 100, affinity)}
	b := c.gang("b", 2, 1, 100)
	c.place(a[0])
	view := c.s.topology.Load()
	c.s.onStoppedLeading()
	c.s.topology.Store(view)
	c.s.synced.Store(true)
	synced = false
	c.s.allocLock.Lock()
	c.s.restoreTopologyGangClaims()
	c.s.allocLock.Unlock()
	require.True(t, c.s.topologyClaimsRestored.Load())
	require.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])), "restoration must reconstruct gang A's claim")
	assertNode, msg := c.result(b[0])
	require.Empty(t, msg)
	require.Empty(t, assertNode, "restored gang must protect its domain")
	require.True(t, c.s.topologyDomainLease.Owns(topologyGroupKey(a[0])))
	synced = true
	c.place(a[1])
	c.place(a[2])
}

func TestGangInvalidNamespaceSelectorFailsClosed(t *testing.T) {
	s := &Scheduler{namespaceLister: informers.NewSharedInformerFactory(fake.NewClientset(), 0).Core().V1().Namespaces().Lister()}
	term := corev1.PodAffinityTerm{NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "team", Operator: "invalid"}}}}
	require.True(t, s.topologyGangAntiAffinityTermApplies(term, "default", "default"))
	s.namespaceLister = nil
	require.False(t, s.topologyGangAntiAffinityTermApplies(term, "default", "default"))
	term.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "ml"}}
	require.False(t, s.topologyGangAntiAffinityTermApplies(term, "default", "default"), "missing namespace cache must not match")
}

func TestGangNamespaceSelectorCacheRecovery(t *testing.T) {
	factory := informers.NewSharedInformerFactory(fake.NewClientset(), 0)
	namespaces := factory.Core().V1().Namespaces()
	require.NoError(t, namespaces.Informer().GetIndexer().Add(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "team", Labels: map[string]string{"team": "ml"}},
	}))
	synced := false
	s := &Scheduler{namespaceLister: namespaces.Lister(), namespaceSynced: func() bool { return synced }}
	term := corev1.PodAffinityTerm{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "ml"}}}
	require.False(t, s.topologyGangAntiAffinityTermApplies(term, "default", "team"))
	synced = true
	require.True(t, s.topologyGangAntiAffinityTermApplies(term, "default", "team"))
	require.False(t, s.topologyGangAntiAffinityTermApplies(term, "default", "missing"))
	term.NamespaceSelector = &metav1.LabelSelector{}
	require.True(t, s.topologyGangAntiAffinityTermApplies(term, "default", "team"))
	synced = false
	require.True(t, s.topologyGangAntiAffinityTermApplies(term, "default", "team"))
	s.namespaceLister = nil
	require.True(t, s.topologyGangAntiAffinityTermApplies(term, "default", "team"))
	term.Namespaces = []string{"team"}
	require.True(t, s.topologyGangAntiAffinityTermApplies(term, "default", "team"))
}
