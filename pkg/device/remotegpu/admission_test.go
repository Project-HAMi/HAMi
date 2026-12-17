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

package remotegpu

import (
	"context"
	"maps"
	"sort"
	"testing"

	"gotest.tools/v3/assert"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// chartWebhook is the webhook configuration the chart installs, leaving out
// pods and namespaces labeled hami.io/webhook=ignore and the namespaces in
// whitelistNamespaces.
func chartWebhook(whitelist ...string) *admissionregistrationv1.MutatingWebhookConfiguration {
	skip := metav1.LabelSelectorRequirement{Key: "hami.io/webhook", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"ignore"}}
	namespaces := []metav1.LabelSelectorRequirement{skip}
	if len(whitelist) > 0 {
		namespaces = append(namespaces, metav1.LabelSelectorRequirement{Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpNotIn, Values: whitelist})
	}
	return &admissionregistrationv1.MutatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "hami-webhook"},
		Webhooks: []admissionregistrationv1.MutatingWebhook{{
			Name:              admissionWebhookName,
			NamespaceSelector: &metav1.LabelSelector{MatchExpressions: namespaces},
			ObjectSelector:    &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{skip}},
		}},
	}
}

func testNamespace(name string, labels map[string]string) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelMetadataName: name}}}
	maps.Copy(ns.Labels, labels)
	return ns
}

// A namespace the webhook leaves out lets a pod carry an allocation and card
// list it wrote itself, the same as a pod labeled to skip admission. Neither
// Bind nor reconciliation starts a server for it, and a server it already has
// is removed.
func TestServers_SkipClientsAdmissionDoesNotSee(t *testing.T) {
	for name, tc := range map[string]struct {
		webhook   *admissionregistrationv1.MutatingWebhookConfiguration
		namespace *corev1.Namespace
		podLabel  bool
	}{
		"pod labeled to skip admission":       {webhook: chartWebhook(), namespace: testNamespace("team", nil), podLabel: true},
		"namespace labeled to skip admission": {webhook: chartWebhook(), namespace: testNamespace("team", map[string]string{"hami.io/webhook": "ignore"})},
		"namespace in whitelistNamespaces":    {webhook: chartWebhook("team"), namespace: testNamespace("team", nil)},
	} {
		t.Run(name, func(t *testing.T) {
			bypassed := placedPod("bypassed")
			if tc.podLabel {
				bypassed.Labels["hami.io/webhook"] = "ignore"
			}
			pending := bypassed.DeepCopy()
			pending.Name, pending.UID, pending.Spec.NodeName = "pending", "uid-pending", ""
			dev, c := admissionScene(t, tc.webhook, tc.namespace, bypassed, pending, mustServer(t, bypassed))

			assert.ErrorContains(t, dev.StartServer(context.Background(), pending), "skipped admission")
			dev.ReconcileServers(context.Background())
			assert.Equal(t, len(serverNames(t, c)), 0)
		})
	}
}

// Without the webhook configuration nothing tells which clients were
// admitted, so no server is started and none is removed.
func TestServers_NeedTheAdmissionWebhook(t *testing.T) {
	client := placedPod("uid-a")
	server := mustServer(t, client)
	stale := mustServer(t, placedPod("deleted"))
	dev, c := admissionScene(t, nil, testNamespace("team", nil), client, server, stale)

	assert.ErrorIs(t, dev.StartServer(context.Background(), client), errNoAdmissionWebhook)
	dev.ReconcileServers(context.Background())
	assert.Equal(t, len(serverNames(t, c)), 2)
}

// admissionScene is serverScene with the given webhook configuration and
// client namespace in place of the chart's defaults.
func admissionScene(t *testing.T, webhook *admissionregistrationv1.MutatingWebhookConfiguration, namespace *corev1.Namespace, pods ...*corev1.Pod) (*RemoteGPUDevices, *fake.Clientset) {
	t.Helper()
	dev, c := serverScene(t)
	ctx := context.Background()
	assert.NilError(t, c.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(ctx, "hami-webhook", metav1.DeleteOptions{}))
	if webhook != nil {
		_, err := c.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(ctx, webhook, metav1.CreateOptions{})
		assert.NilError(t, err)
	}
	_, err := c.CoreV1().Namespaces().Update(ctx, namespace, metav1.UpdateOptions{})
	assert.NilError(t, err)
	for _, pod := range pods {
		_, err := c.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
		assert.NilError(t, err)
	}
	return dev, c
}

// A client whose namespace cannot be read keeps its server, and the rest of
// the pass still starts and removes the others.
func TestReconcileServers_UnreadableNamespaceOnlyHoldsItsOwnClient(t *testing.T) {
	unreadable := placedPod("unreadable")
	unreadable.Namespace = "missing"
	kept := mustServer(t, unreadable)
	running := placedPod("running")
	orphan := mustServer(t, placedPod("deleted"))
	dev, c := serverScene(t, unreadable, kept, running, orphan)

	dev.ReconcileServers(context.Background())
	want := []string{kept.Name, mustServer(t, running).Name}
	sort.Strings(want)
	assert.DeepEqual(t, serverNames(t, c), want)
}
