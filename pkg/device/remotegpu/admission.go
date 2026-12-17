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
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
)

// admissionWebhookName is the webhook of HAMi's MutatingWebhookConfiguration
// that admits pods.
const admissionWebhookName = "vgpu.hami.io"

var errNoAdmissionWebhook = errors.New("no " + admissionWebhookName + " admission webhook found")

// webhookSelectors holds which pods one admission webhook sees.
type webhookSelectors struct {
	namespaces labels.Selector
	objects    labels.Selector
}

// admissionScope tells which pods HAMi's admission webhook sees. A pod it does
// not see set its own allocation and card list, since admission is what
// guards them, so no Lupine server is started for it. The selectors are read
// from the live webhook configuration, so namespaces left out by label, by
// whitelistNamespaces or by any other selector are all covered.
type admissionScope struct {
	c        kubernetes.Interface
	webhooks []webhookSelectors
	nsLabels map[string]labels.Set
}

func loadAdmissionScope(ctx context.Context, c kubernetes.Interface) (*admissionScope, error) {
	configs, err := c.AdmissionregistrationV1().MutatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	s := &admissionScope{c: c, nsLabels: map[string]labels.Set{}}
	for _, cfg := range configs.Items {
		for _, w := range cfg.Webhooks {
			if w.Name != admissionWebhookName {
				continue
			}
			sel := webhookSelectors{namespaces: labels.Everything(), objects: labels.Everything()}
			if w.NamespaceSelector != nil {
				if sel.namespaces, err = metav1.LabelSelectorAsSelector(w.NamespaceSelector); err != nil {
					return nil, fmt.Errorf("webhook %s in %s: %w", w.Name, cfg.Name, err)
				}
			}
			if w.ObjectSelector != nil {
				if sel.objects, err = metav1.LabelSelectorAsSelector(w.ObjectSelector); err != nil {
					return nil, fmt.Errorf("webhook %s in %s: %w", w.Name, cfg.Name, err)
				}
			}
			s.webhooks = append(s.webhooks, sel)
		}
	}
	if len(s.webhooks) == 0 {
		return nil, errNoAdmissionWebhook
	}
	return s, nil
}

// admits reports whether HAMi's admission webhook sees pod.
func (s *admissionScope) admits(ctx context.Context, pod *corev1.Pod) (bool, error) {
	for _, w := range s.webhooks {
		if !w.objects.Matches(labels.Set(pod.Labels)) {
			continue
		}
		if w.namespaces.Empty() {
			return true, nil
		}
		set, ok := s.nsLabels[pod.Namespace]
		if !ok {
			ns, err := s.c.CoreV1().Namespaces().Get(ctx, pod.Namespace, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			set = labels.Set(ns.Labels)
			s.nsLabels[pod.Namespace] = set
		}
		if w.namespaces.Matches(set) {
			return true, nil
		}
	}
	return false, nil
}
