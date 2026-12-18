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

const (
	cordonAnnotation = "hami.io/device-cordon"
	recoveryKey      = "hami.io/e2e-cordon"
)

// vendor is one GPU backend that honors the cordon.
type vendor struct {
	name, register, allocated, prefix string
}

// Specs run for each vendor with GPUs on some node, real or mocked, and skip
// the rest. They read the scheduler decision off the pod, only the running pod
// spec starts a container.
var vendors = []vendor{
	{"nvidia", "hami.io/node-nvidia-register", "hami.io/vgpu-devices-allocated", "nvidia.com"},
	{"amd", "hami.io/node-amd-register", "hami.io/amd-devices-allocated", "amd.com"},
}

var _ = ginkgo.Describe("device cordon", func() {
	for _, v := range vendors {
		ginkgo.Describe(v.name, ginkgo.Ordered, func() {
			namespace := "hami-cordon-e2e-" + v.name
			run := os.Getenv("HAMI_E2E_RUN")
			sharedRunner := run != ""
			var (
				clientSet *kubernetes.Clientset
				nodeName  string
				ids       []string
				// cordon value from before the run, put back at the end
				previous *string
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
					if value, ok := n.Annotations[cordonAnnotation]; ok {
						previous = &value
					}
					for _, d := range devices {
						ids = append(ids, d.ID)
					}
					break
				}
				if nodeName == "" {
					ginkgo.Skip("no node registered GPUs in " + v.register)
				}
				fmt.Printf("Cordoning %s GPUs %v on node %s\n", v.name, ids, nodeName)

				meta := metav1.ObjectMeta{Name: namespace, Labels: utils.E2ERunLabels()}
				namespaces := clientSet.CoreV1().Namespaces()
				// Wait for deletion, then create our own namespace. Never adopt
				// an existing namespace and delete someone else's workloads.
				gomega.Eventually(func() bool {
					ns, err := namespaces.Get(context.TODO(), namespace, metav1.GetOptions{})
					if apierrors.IsNotFound(err) {
						return true
					}
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					if ns.Status.Phase != corev1.NamespaceTerminating {
						gomega.StopTrying("refusing to reuse active namespace " + namespace).Now()
					}
					return false
				}, 3*time.Minute, 2*time.Second).Should(gomega.BeTrue())
				_, err = namespaces.Create(context.TODO(), &corev1.Namespace{ObjectMeta: meta}, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				ginkgo.DeferCleanup(func() {
					err := namespaces.Delete(context.TODO(), namespace, metav1.DeleteOptions{})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
				})
				ginkgo.DeferCleanup(func() {
					patchCordon(clientSet, nodeName, previous, nil, sharedRunner)
				})
			})

			cordon := func(value string) {
				var current *string
				if value != "" {
					current = &value
				}
				var recovery *string
				if sharedRunner {
					// The runner can kill Ginkgo before DeferCleanup. Record both
					// values in the same patch as the change for the next lock holder.
					raw, err := json.Marshal(map[string]any{"run": run, "previous": previous, "current": current})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					encoded := string(raw)
					recovery = &encoded
				}
				patchCordon(clientSet, nodeName, current, recovery, sharedRunner)
			}

			// remove deletes a pod if it still exists.
			remove := func(name string) {
				err := clientSet.CoreV1().Pods(namespace).Delete(context.TODO(), name, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
				}
			}

			// place creates a pod asking for a small slice of one GPU and waits for an
			// allocation or a CardCordoned event. Returns the allocation, or "".
			// Affinity pins it to our node, nodeName would skip the scheduler.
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
				created, err := utils.CreatePod(clientSet, pod, namespace)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				// the uid keeps events of an older pod with the same name out
				selector := fmt.Sprintf("involvedObject.name=%s,involvedObject.uid=%s", name, created.UID)
				ginkgo.DeferCleanup(func() { remove(name) })

				// every GPU on the node must be turned away for the cordon, not just
				// some, e.g. "4/4 CardCordoned"
				allCordoned := fmt.Sprintf("%d/%d CardCordoned", len(ids), len(ids))
				var allocated, last string
				gomega.Eventually(func() bool {
					p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					if allocated = p.Annotations[v.allocated]; allocated != "" {
						return true
					}
					events, err := clientSet.CoreV1().Events(namespace).List(context.TODO(), metav1.ListOptions{FieldSelector: selector})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					for _, e := range events.Items {
						last = e.Message
						if strings.Contains(e.Message, allCordoned) {
							return true
						}
					}
					return false
				}, 2*time.Minute, 2*time.Second).Should(gomega.BeTrue(), func() string {
					return fmt.Sprintf("the scheduler neither allocated %s nor rejected it with %s, last event: %q", name, allCordoned, last)
				})
				if allocated == "" {
					// a rejected pod keeps retrying, drop it before it grabs the GPU we free next
					remove(name)
				}
				return allocated
			}
			// until places pods until want is happy. The scheduler sees the cordon
			// through a node watch, so the first pod after a patch may still miss it.
			// Returns the name of the pod that made it and its allocation.
			until := func(prefix string, want func(allocated string) bool) (string, string) {
				for i := 1; ; i++ {
					name := fmt.Sprintf("%s-%d", prefix, i)
					allocated := place(name)
					if want(allocated) {
						return name, allocated
					}
					gomega.Expect(i).To(gomega.BeNumerically("<", 5), "the scheduler still ignores the cordon after %d pods", i)
					remove(name)
				}
			}
			rejected := func(allocated string) bool { return allocated == "" }
			accepted := func(allocated string) bool { return allocated != "" }

			ginkgo.It("keeps pods off cordoned GPUs and back on uncordoned ones", func() {
				// stray spaces, empty entries and an unknown id, like a hand-written value.
				// place only counts a rejection that names every GPU as cordoned.
				cordon(" " + strings.Join(ids, " , ,") + " ,not-a-gpu,")
				until("all-cordoned", rejected)

				free := ids[len(ids)-1]
				cordon(strings.Join(ids[:len(ids)-1], ","))
				_, got := until("one-free", accepted)
				gomega.Expect(got).To(gomega.HavePrefix(free + ","))
			})

			ginkgo.It("leaves a running pod alone when its GPU gets cordoned", func() {
				cordon("")
				name, _ := until("running", accepted)
				// read the allocation once the pod runs: a bind that waits for HAMi's
				// node lock sends the pod through Filter again, which may pick another GPU
				var before *corev1.Pod
				gomega.Eventually(func(g gomega.Gomega) {
					p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(p.Status.Phase).To(gomega.Equal(corev1.PodRunning))
					before = p
				}, 3*time.Minute, 2*time.Second).Should(gomega.Succeed())

				cordon(strings.Join(ids, ","))
				until("next-to-running", rejected)
				gomega.Consistently(func(g gomega.Gomega) {
					p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(p.UID).To(gomega.Equal(before.UID))
					g.Expect(p.Status.Phase).To(gomega.Equal(corev1.PodRunning))
					g.Expect(p.Status.ContainerStatuses[0].RestartCount).To(gomega.BeZero())
					g.Expect(p.Annotations[v.allocated]).To(gomega.Equal(before.Annotations[v.allocated]))
				}, 15*time.Second, 3*time.Second).Should(gomega.Succeed())
			})

			ginkgo.It("keeps the cordon after the scheduler restarts", func() {
				cordon(strings.Join(ids, ","))
				restartScheduler(clientSet)
				until("restarted", rejected)

				free := ids[0]
				cordon(strings.Join(ids[1:], ","))
				_, got := until("restarted-free", accepted)
				gomega.Expect(got).To(gomega.HavePrefix(free + ","))
			})
		})
	}
})

func patchCordon(clientSet *kubernetes.Clientset, node string, value, recovery *string, sharedRunner bool) {
	annotations := map[string]*string{cordonAnnotation: value}
	if sharedRunner {
		annotations[recoveryKey] = recovery
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = clientSet.CoreV1().Nodes().Patch(context.TODO(), node, types.MergePatchType, patch, metav1.PatchOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

// restartScheduler deletes the scheduler pods and waits for new ones to be ready.
func restartScheduler(clientSet *kubernetes.Clientset) {
	ns := envOr("HAMI_NAMESPACE", utils.GPUNameSpace)
	opts := metav1.ListOptions{LabelSelector: "app.kubernetes.io/component=hami-scheduler"}
	pods, err := clientSet.CoreV1().Pods(ns).List(context.TODO(), opts)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(pods.Items).NotTo(gomega.BeEmpty(), "no scheduler pod in %s", ns)
	old := map[types.UID]bool{}
	for _, p := range pods.Items {
		old[p.UID] = true
		gomega.Expect(clientSet.CoreV1().Pods(ns).Delete(context.TODO(), p.Name, metav1.DeleteOptions{})).To(gomega.Succeed())
	}
	gomega.Eventually(func(g gomega.Gomega) {
		pods, err := clientSet.CoreV1().Pods(ns).List(context.TODO(), opts)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(pods.Items).NotTo(gomega.BeEmpty())
		for _, p := range pods.Items {
			g.Expect(old).NotTo(gomega.HaveKey(p.UID), "old scheduler pod %s still there", p.Name)
			g.Expect(p.Status.Conditions).To(gomega.ContainElement(gomega.And(
				gomega.HaveField("Type", corev1.PodReady), gomega.HaveField("Status", corev1.ConditionTrue))))
		}
	}, 3*time.Minute, 2*time.Second).Should(gomega.Succeed())
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
