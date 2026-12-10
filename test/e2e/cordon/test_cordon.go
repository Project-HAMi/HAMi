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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/Project-HAMi/HAMi/test/utils"
)

const cordonAnnotation = "hami.io/device-cordon"

// vendor names the annotations and resource prefix of one backend that honors the cordon.
type vendor struct {
	name, register, allocated, prefix string
}

// The specs run for every vendor some node registered GPUs for, real or mocked
// (hack/e2e-nvidia-mock.sh, hack/e2e-amd-mock.sh), and skip the others. They read
// the scheduler's decision from the pod, so no container has to start.
var vendors = []vendor{
	{"nvidia", "hami.io/node-nvidia-register", "hami.io/vgpu-devices-allocated", "nvidia.com"},
	{"amd", "hami.io/node-amd-register", "hami.io/amd-devices-allocated", "amd.com"},
}

var _ = ginkgo.Describe("device cordon", func() {
	for _, v := range vendors {
		ginkgo.Describe(v.name, ginkgo.Ordered, func() {
			namespace := "hami-cordon-e2e-" + v.name
			var (
				clientSet *kubernetes.Clientset
				nodeName  string
				ids       []string
				// the cordon an operator had set on the node before the run
				previous string
			)

			ginkgo.BeforeAll(func() {
				clientSet = utils.GetClientSet()
				nodes, err := clientSet.CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				for _, n := range nodes.Items {
					var devices []struct {
						ID string `json:"id"`
					}
					if raw, ok := n.Annotations[v.register]; !ok || json.Unmarshal([]byte(raw), &devices) != nil || len(devices) == 0 {
						continue
					}
					nodeName = n.Name
					previous = n.Annotations[cordonAnnotation]
					for _, d := range devices {
						ids = append(ids, d.ID)
					}
					break
				}
				if nodeName == "" {
					ginkgo.Skip("no node registered GPUs in " + v.register)
				}
				fmt.Printf("Cordoning %s GPUs %v on node %s\n", v.name, ids, nodeName)

				_, err = clientSet.CoreV1().Namespaces().Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
				if !apierrors.IsAlreadyExists(err) {
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
				}
				ginkgo.DeferCleanup(func() {
					cordon(clientSet, nodeName, previous)
					_ = clientSet.CoreV1().Namespaces().Delete(context.TODO(), namespace, metav1.DeleteOptions{})
				})
			})

			// remove deletes a pod the spec placed, if it still exists.
			remove := func(name string) {
				err := clientSet.CoreV1().Pods(namespace).Delete(context.TODO(), name, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
				}
			}

			// place creates a pod with a small share of one GPU, so pods other specs
			// left behind cannot crowd it out, and waits until the scheduler allocates
			// it or rejects it for CardCordoned. It returns the allocation, or "".
			// Node affinity keeps the pod on the cordoned node; spec.nodeName would
			// skip the scheduler.
			place := func(name string) string {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
					Spec: corev1.PodSpec{
						SchedulerName: envOr("HAMI_SCHEDULER_NAME", utils.HamiScheduler),
						RestartPolicy: corev1.RestartPolicyNever,
						Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
							RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{{
									MatchFields: []corev1.NodeSelectorRequirement{{
										Key:      "metadata.name",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{nodeName},
									}},
								}},
							},
						}},
						Containers: []corev1.Container{{
							Name:  "pause",
							Image: envOr("CORDON_E2E_IMAGE", "registry.k8s.io/pause:3.10"),
							Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
								corev1.ResourceName(v.prefix + "/gpu"):      resource.MustParse("1"),
								corev1.ResourceName(v.prefix + "/gpumem"):   resource.MustParse("100"),
								corev1.ResourceName(v.prefix + "/gpucores"): resource.MustParse("10"),
							}},
						}},
					},
				}
				_, err := utils.CreatePod(clientSet, pod, namespace)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				ginkgo.DeferCleanup(func() { remove(name) })

				var allocated string
				gomega.Eventually(func() bool {
					p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					if allocated = p.Annotations[v.allocated]; allocated != "" {
						return true
					}
					events, err := clientSet.CoreV1().Events(namespace).List(context.TODO(), metav1.ListOptions{FieldSelector: "involvedObject.name=" + name})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					for _, e := range events.Items {
						if strings.Contains(e.Message, "CardCordoned") {
							return true
						}
					}
					return false
				}, 2*time.Minute, 2*time.Second).Should(gomega.BeTrue(), "the scheduler neither allocated nor rejected %s", name)
				if allocated == "" {
					// A rejected pod stays pending and the scheduler retries it, so once
					// the next step lifts part of the cordon it would take a share of the
					// free GPU and could crowd out the pod that step places.
					remove(name)
				}
				return allocated
			}
			// until places new pods until want accepts the allocation. The scheduler
			// learns of a cordon from a node watch, so a pod created right after the
			// patch may still see the old state; a few attempts absorb that delay.
			until := func(prefix string, want func(allocated string) bool) string {
				for i := 1; ; i++ {
					allocated := place(fmt.Sprintf("%s-%d", prefix, i))
					if want(allocated) {
						return allocated
					}
					gomega.Expect(i).To(gomega.BeNumerically("<", 5), "the scheduler still ignores the cordon after %d pods", i)
					remove(fmt.Sprintf("%s-%d", prefix, i))
				}
			}

			ginkgo.It("keeps pods off cordoned GPUs and back on uncordoned ones", func() {
				// stray spaces and empty entries, as an operator may write them by hand
				cordon(clientSet, nodeName, " "+strings.Join(ids, " , ,")+" ,")
				until("all-cordoned", func(allocated string) bool { return allocated == "" })

				free := ids[len(ids)-1]
				cordon(clientSet, nodeName, strings.Join(ids[:len(ids)-1], ","))
				got := until("one-free", func(allocated string) bool { return allocated != "" })
				gomega.Expect(got).To(gomega.HavePrefix(free + ","))
			})
		})
	}
})

// cordon sets the node's cordon annotation, or removes it when value is empty.
func cordon(clientSet *kubernetes.Clientset, node, value string) {
	encoded := "null"
	if value != "" {
		raw, err := json.Marshal(value)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		encoded = string(raw)
	}
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%s}}}`, cordonAnnotation, encoded)
	_, err := clientSet.CoreV1().Nodes().Patch(context.TODO(), node, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
