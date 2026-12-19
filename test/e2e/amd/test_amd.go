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
	"io"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/Project-HAMi/HAMi/test/utils"
)

// registered is the part of a node's hami.io/node-amd-register entry these tests read.
type registered struct {
	ID      string `json:"id"`
	Devmem  int32  `json:"devmem"`
	Devcore int32  `json:"devcore"`
	Count   int32  `json:"count"`
	Type    string `json:"type"`
	Numa    int    `json:"numa"`
}

const (
	registerAnnotation  = "hami.io/node-amd-register"
	allocatedAnnotation = "hami.io/amd-devices-allocated"
)

// These tests need a cluster with HAMi installed and at least one node where
// amd-device-plugin registered a GPU. They are skipped on any other cluster.
var _ = ginkgo.Describe("AMD GPU E2E Tests", ginkgo.Ordered, func() {
	const namespace = "hami-amd-e2e"

	var (
		clientSet *kubernetes.Clientset
		nodeName  string
		gpu       registered
		all       []registered
		mock      = os.Getenv("AMD_E2E_MOCK") == "true"
		scheduler = envOr("HAMI_SCHEDULER_NAME", utils.HamiScheduler)
	)

	ginkgo.BeforeAll(func() {
		clientSet = utils.GetClientSet()

		nodes, err := clientSet.CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		for _, n := range nodes.Items {
			raw, ok := n.Annotations[registerAnnotation]
			if !ok {
				continue
			}
			var devices []registered
			gomega.Expect(json.Unmarshal([]byte(raw), &devices)).To(gomega.Succeed(), "node %s has an undecodable %s", n.Name, registerAnnotation)
			if len(devices) > 0 {
				nodeName, gpu, all = n.Name, devices[0], devices
				break
			}
		}
		if nodeName == "" {
			ginkgo.Skip("no node registered an AMD GPU in " + registerAnnotation)
		}
		fmt.Printf("Using AMD GPU node %s, GPU %s (%s, %d MiB, %d CUs, shared %d times)\n", nodeName, gpu.ID, gpu.Type, gpu.Devmem, gpu.Devcore, gpu.Count)

		labels := map[string]string{"pod-security.kubernetes.io/enforce": "privileged"}
		maps.Copy(labels, utils.E2ERunLabels())
		namespaces := clientSet.CoreV1().Namespaces()
		_, err = namespaces.Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: namespace, Labels: labels,
		}}, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func() error {
			return namespaces.Delete(context.TODO(), namespace, metav1.DeleteOptions{})
		})
	})

	newCmdPod := func(name string, limits corev1.ResourceList, annotations map[string]string, cmd string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
			Spec: corev1.PodSpec{
				SchedulerName: scheduler,
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:            "rocm",
					Image:           envOr("AMD_E2E_IMAGE", "rocm/dev-ubuntu-24.04:7.2.4"),
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"sh", "-c", cmd},
					Resources:       corev1.ResourceRequirements{Limits: limits},
				}},
			},
		}
	}
	// newPod prints the environment the GPU shows up with and exits.
	newPod := func(name string, limits corev1.ResourceList, annotations map[string]string) *corev1.Pod {
		return newCmdPod(name, limits, annotations, "env | grep -E '^(HSA_CU_MASK|HIP_DEVICE_MEMORY_LIMIT[_0-9]*|LD_AUDIT)=' ; sleep 2")
	}
	gpus := func(extra corev1.ResourceList) corev1.ResourceList {
		limits := corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}
		maps.Copy(limits, extra)
		return limits
	}
	create := func(pod *corev1.Pod) {
		_, err := utils.CreatePod(clientSet, pod, namespace)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func() { _ = utils.DeletePod(clientSet, namespace, pod.Name) })
	}
	phaseOf := func(name string) corev1.PodPhase {
		p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return p.Status.Phase
	}
	waitFor := func(name string, phase corev1.PodPhase) {
		err := wait.PollUntilContextTimeout(context.TODO(), 3*time.Second, 5*time.Minute, true, func(context.Context) (bool, error) {
			got := phaseOf(name)
			if got == corev1.PodFailed && phase != corev1.PodFailed {
				return false, fmt.Errorf("pod %s failed", name)
			}
			return got == phase, nil
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "pod %s never reached %s", name, phase)
	}
	logs := func(name string) string {
		stream, err := clientSet.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{}).Stream(context.TODO())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = stream.Close() }()
		b, err := io.ReadAll(stream)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return string(b)
	}
	// stuckWith waits for a pod the scheduler cannot place and returns its FailedScheduling message.
	stuckWith := func(name, reason string) {
		gomega.Eventually(func() string {
			events, err := clientSet.CoreV1().Events(namespace).List(context.TODO(), metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + name + ",reason=FailedScheduling",
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			var msgs []string
			for _, e := range events.Items {
				msgs = append(msgs, e.Message)
			}
			return strings.Join(msgs, "\n")
		}, 2*time.Minute, 3*time.Second).Should(gomega.ContainSubstring(reason))
		gomega.Expect(phaseOf(name)).To(gomega.Equal(corev1.PodPending))
	}

	ginkgo.It("registers the GPU with its capacity", func() {
		gomega.Expect(gpu.ID).NotTo(gomega.BeEmpty())
		gomega.Expect(gpu.Devmem).To(gomega.BeNumerically(">", 0))
		gomega.Expect(gpu.Devcore).To(gomega.BeNumerically(">", 0))
		gomega.Expect(gpu.Count).To(gomega.BeNumerically(">", 0))
		node, err := clientSet.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		allocatable := node.Status.Allocatable["amd.com/gpu"]
		gomega.Expect(allocatable.Value()).To(gomega.BeNumerically(">", 0))
	})

	ginkgo.It("runs a whole-GPU pod without a CU mask or memory limit", func() {
		skipWithoutPlugin(mock)
		create(newPod("amd-whole", gpus(nil), nil))
		waitFor("amd-whole", corev1.PodSucceeded)
		out := logs("amd-whole")
		gomega.Expect(out).NotTo(gomega.ContainSubstring("HIP_DEVICE_MEMORY_LIMIT"))
		gomega.Expect(out).NotTo(gomega.ContainSubstring("LD_AUDIT"))
	})

	ginkgo.It("slices memory and cores", func() {
		skipWithoutPlugin(mock)
		create(newPod("amd-slice", gpus(corev1.ResourceList{
			"amd.com/gpumem":   resource.MustParse("2048"),
			"amd.com/gpucores": resource.MustParse("25"),
		}), nil))
		waitFor("amd-slice", corev1.PodSucceeded)
		out := logs("amd-slice")
		gomega.Expect(out).To(gomega.ContainSubstring("HSA_CU_MASK="))
		// older plugin builds name the variable without the device index
		gomega.Expect(out).To(gomega.MatchRegexp(`HIP_DEVICE_MEMORY_LIMIT(_0)?=2048m`))
		gomega.Expect(out).To(gomega.ContainSubstring("LD_AUDIT="))

		pod, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), "amd-slice", metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pod.Annotations[allocatedAnnotation]).To(gomega.HavePrefix(gpu.ID + ","))
	})

	ginkgo.It("books a share of the memory for gpumem-percentage", func() {
		skipWithoutPlugin(mock)
		create(newPod("amd-percentage", gpus(corev1.ResourceList{"amd.com/gpumem-percentage": resource.MustParse("25")}), nil))
		waitFor("amd-percentage", corev1.PodSucceeded)
		gomega.Expect(logs("amd-percentage")).To(gomega.MatchRegexp(fmt.Sprintf(`HIP_DEVICE_MEMORY_LIMIT(_0)?=%dm`, gpu.Devmem*25/100)))
	})

	ginkgo.It("enforces the memory cap on a sliced pod", func() {
		skipWithoutPlugin(mock)
		limitMiB := min(int64(2048), int64(gpu.Devmem)/2)
		if limitMiB < 256 {
			ginkgo.Skip("GPU has too little memory for a 256 MiB slice check")
		}
		underMiB := limitMiB / 2
		overMiB := limitMiB + min(int64(512), limitMiB/2)
		create(newCmdPod("amd-mem-cap", gpus(corev1.ResourceList{
			"amd.com/gpumem":   *resource.NewQuantity(limitMiB, resource.DecimalSI),
			"amd.com/gpucores": resource.MustParse("25"),
		}), nil, hipMemProbeCmd(underMiB, overMiB)))
		waitFor("amd-mem-cap", corev1.PodSucceeded)
		probe, err := parseHipProbe(logs("amd-mem-cap"))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		wantBytes := limitMiB << 20
		gomega.Expect(probe.TotalBytes).To(gomega.BeNumerically(">=", wantBytes*95/100))
		gomega.Expect(probe.TotalBytes).To(gomega.BeNumerically("<=", wantBytes*105/100))
		gomega.Expect(probe.UnderRC).To(gomega.Equal(0), "allocation below the slice limit must succeed")
		gomega.Expect(probe.OverRC).NotTo(gomega.Equal(0), "allocation above the slice limit must be refused")
	})

	ginkgo.It("gives two concurrent sliced pods disjoint CU masks", func() {
		skipWithoutPlugin(mock)
		if gpu.Count < 2 || gpu.Devcore < 4 {
			ginkgo.Skip("GPU cannot be shared across two 25% CU slices")
		}
		sliceMem := min(int64(1024), int64(gpu.Devmem)/4)
		if sliceMem < 128 {
			ginkgo.Skip("GPU has too little memory for two concurrent slices")
		}
		req := gpus(corev1.ResourceList{
			"amd.com/gpumem":   *resource.NewQuantity(sliceMem, resource.DecimalSI),
			"amd.com/gpucores": resource.MustParse("25"),
		})
		pin := map[string]string{"amd.com/use-gpu-uuid": gpu.ID}
		cmd := "echo HSA_CU_MASK=${HSA_CU_MASK}; sleep 15"
		create(newCmdPod("amd-disjoint-a", req, pin, cmd))
		create(newCmdPod("amd-disjoint-b", req, pin, cmd))
		waitFor("amd-disjoint-a", corev1.PodSucceeded)
		waitFor("amd-disjoint-b", corev1.PodSucceeded)

		maskA, err := extractEnvLine(logs("amd-disjoint-a"), "HSA_CU_MASK")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		maskB, err := extractEnvLine(logs("amd-disjoint-b"), "HSA_CU_MASK")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		cusA, err := parseCUMask(maskA)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		cusB, err := parseCUMask(maskB)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		want := int(gpu.Devcore) * 25 / 100
		gomega.Expect(len(cusA[0])).To(gomega.BeNumerically(">=", want))
		gomega.Expect(len(cusA[0])).To(gomega.BeNumerically("<=", want+1))
		gomega.Expect(len(cusB[0])).To(gomega.BeNumerically(">=", want))
		gomega.Expect(len(cusB[0])).To(gomega.BeNumerically("<=", want+1))
		gomega.Expect(cuMaskOverlap(cusA[0], cusB[0])).To(gomega.Equal(0),
			"concurrent slices on GPU %s got overlapping CU masks: %q and %q", gpu.ID, maskA, maskB)
	})

	ginkgo.It("exposes full GPU memory to a whole-GPU pod", func() {
		skipWithoutPlugin(mock)
		probeMiB := min(int64(256), int64(gpu.Devmem)/4)
		if probeMiB < 16 {
			ginkgo.Skip("GPU has too little memory for whole-GPU allocation check")
		}
		create(newCmdPod("amd-whole-mem", gpus(nil), nil, hipMemProbeCmd(probeMiB, 0)))
		waitFor("amd-whole-mem", corev1.PodSucceeded)
		probe, err := parseHipProbe(logs("amd-whole-mem"))
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		regBytes := int64(gpu.Devmem) << 20
		gomega.Expect(probe.TotalBytes).To(gomega.BeNumerically(">=", regBytes*95/100))
		gomega.Expect(probe.UnderRC).To(gomega.Equal(0), "whole-GPU allocation must succeed")
	})

	// allocation waits for the scheduler to write the pod's device allocation and returns one entry per device.
	allocation := func(name string) []allocated {
		var out []allocated
		gomega.Eventually(func() string {
			p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			return p.Annotations[allocatedAnnotation]
		}, 2*time.Minute, 2*time.Second).ShouldNot(gomega.BeEmpty(), "pod %s was never allocated", name)
		p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		out, err = parseAllocation(p.Annotations[allocatedAnnotation])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return out
	}
	numaOf := func(uuid string) int {
		for _, d := range all {
			if d.ID == uuid {
				return d.Numa
			}
		}
		return -2
	}

	ginkgo.It("records the requested memory and cores in the allocation", func() {
		create(newPod("amd-alloc", gpus(corev1.ResourceList{
			"amd.com/gpumem":   resource.MustParse("1000"),
			"amd.com/gpucores": resource.MustParse("25"),
		}), nil))
		got := allocation("amd-alloc")
		gomega.Expect(got).To(gomega.HaveLen(1))
		gomega.Expect(got[0].Mem).To(gomega.BeEquivalentTo(1000))
		// the allocation counts CUs: 25% of the GPU, rounded up to whole WGPs on RDNA
		want := int64(gpu.Devcore) * 25 / 100
		gomega.Expect(got[0].Cores).To(gomega.BeNumerically(">=", want))
		gomega.Expect(got[0].Cores).To(gomega.BeNumerically("<=", want+1))
	})

	ginkgo.It("converts gpumem-percentage into memory in the allocation", func() {
		create(newPod("amd-alloc-pct", gpus(corev1.ResourceList{"amd.com/gpumem-percentage": resource.MustParse("50")}), nil))
		got := allocation("amd-alloc-pct")
		gomega.Expect(got).To(gomega.HaveLen(1))
		gomega.Expect(got[0].Mem).To(gomega.BeEquivalentTo(gpu.Devmem * 50 / 100))
	})

	ginkgo.It("gives a two-GPU request two different GPUs", func() {
		if len(all) < 2 {
			ginkgo.Skip("the node registered fewer than two GPUs")
		}
		create(newPod("amd-two", corev1.ResourceList{"amd.com/gpu": resource.MustParse("2")}, nil))
		got := allocation("amd-two")
		gomega.Expect(got).To(gomega.HaveLen(2))
		gomega.Expect(got[0].UUID).NotTo(gomega.Equal(got[1].UUID))
	})

	ginkgo.It("keeps numa-bind GPUs on one NUMA node", func() {
		perNuma := map[int]int{}
		for _, d := range all {
			perNuma[d.Numa]++
		}
		if len(perNuma) < 2 {
			ginkgo.Skip("the node registered GPUs on fewer than two NUMA nodes")
		}
		create(newPod("amd-numa", corev1.ResourceList{"amd.com/gpu": resource.MustParse("2")}, map[string]string{"amd.com/numa-bind": "true"}))
		got := allocation("amd-numa")
		gomega.Expect(got).To(gomega.HaveLen(2))
		gomega.Expect(numaOf(got[0].UUID)).To(gomega.Equal(numaOf(got[1].UUID)))
	})

	ginkgo.It("leaves a pod pending that wants more memory than the GPU has", func() {
		create(newPod("amd-too-big", gpus(corev1.ResourceList{"amd.com/gpumem": *resource.NewQuantity(int64(gpu.Devmem)+1, resource.DecimalSI)}), nil))
		stuckWith("amd-too-big", "CardInsufficientMemory")
	})

	ginkgo.It("leaves a pod pending that asks for a GPU type nothing has", func() {
		create(newPod("amd-wrong-type", gpus(nil), map[string]string{"amd.com/use-gputype": "no-such-gpu"}))
		stuckWith("amd-wrong-type", "CardTypeMismatch")
	})

	ginkgo.It("leaves a pod pending that excludes every GPU by UUID", func() {
		ids := make([]string, 0, len(all))
		for _, d := range all {
			ids = append(ids, d.ID)
		}
		create(newPod("amd-no-uuid", gpus(nil), map[string]string{"amd.com/nouse-gpu-uuid": strings.Join(ids, ",")}))
		stuckWith("amd-no-uuid", "CardUuidMismatch")
	})
})

// skipWithoutPlugin skips specs that read what amd-device-plugin injects into a running container.
func skipWithoutPlugin(mock bool) {
	if mock {
		ginkgo.Skip("AMD_E2E_MOCK: no amd-device-plugin to inject the container environment")
	}
}

// allocated is one device of a pod's hami.io/amd-devices-allocated annotation.
type allocated struct {
	UUID  string
	Mem   int64
	Cores int64
}

// parseAllocation reads the first container of "uuid,type,mem,cores:uuid,...;" annotations.
func parseAllocation(raw string) ([]allocated, error) {
	var out []allocated
	for dev := range strings.SplitSeq(strings.SplitN(raw, ";", 2)[0], ":") {
		if dev == "" {
			continue
		}
		f := strings.Split(dev, ",")
		if len(f) < 4 {
			return nil, fmt.Errorf("device %q in %q has fewer than four fields", dev, raw)
		}
		var a allocated
		a.UUID = f[0]
		if _, err := fmt.Sscan(f[2], &a.Mem); err != nil {
			return nil, err
		}
		if _, err := fmt.Sscan(f[3], &a.Cores); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// hipMemProbeCmd compiles and runs a tiny host-only HIP program that reports
// hipMemGetInfo total/free bytes, attempts an allocation of underMiB, and
// (when overMiB > 0) attempts an over-limit allocation of overMiB.
func hipMemProbeCmd(underMiB, overMiB int64) string {
	return fmt.Sprintf(`cat <<EOF > /tmp/probe.cpp
#include <hip/hip_runtime_api.h>
#include <cstdio>
#include <cstddef>

int main() {
    size_t free_b = 0, total_b = 0;
    hipError_t info_rc = hipMemGetInfo(&free_b, &total_b);
    printf("MEM_INFO rc=%%d free=%%zu total=%%zu\n", (int)info_rc, free_b, total_b);
    void *p1 = nullptr;
    size_t under_b = (size_t)%dULL << 20;
    hipError_t under_rc = hipMalloc(&p1, under_b);
    printf("ALLOC_UNDER rc=%%d bytes=%%zu\n", (int)under_rc, under_b);
    size_t over_b = (size_t)%dULL << 20;
    if (over_b > 0) {
        void *p2 = nullptr;
        hipError_t over_rc = hipMalloc(&p2, over_b);
        printf("ALLOC_OVER rc=%%d bytes=%%zu\n", (int)over_rc, over_b);
        if (over_rc == hipSuccess && p2) (void)hipFree(p2);
    }
    if (under_rc == hipSuccess && p1) (void)hipFree(p1);
    return info_rc == hipSuccess ? 0 : 1;
}
EOF
g++ -O2 -D__HIP_PLATFORM_AMD__ -I/opt/rocm/include /tmp/probe.cpp -L/opt/rocm/lib -lamdhip64 -Wl,-rpath,/opt/rocm/lib -o /tmp/probe && /tmp/probe`, underMiB, overMiB)
}

type hipProbeResult struct {
	InfoRC     int
	FreeBytes  int64
	TotalBytes int64
	UnderRC    int
	OverRC     int
	HasOver    bool
}

func parseHipProbe(out string) (hipProbeResult, error) {
	var res hipProbeResult
	var sawInfo, sawUnder bool
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "MEM_INFO "):
			if _, err := fmt.Sscanf(line, "MEM_INFO rc=%d free=%d total=%d", &res.InfoRC, &res.FreeBytes, &res.TotalBytes); err != nil {
				return res, fmt.Errorf("parse MEM_INFO %q: %w", line, err)
			}
			sawInfo = true
		case strings.HasPrefix(line, "ALLOC_UNDER "):
			var bytes int64
			if _, err := fmt.Sscanf(line, "ALLOC_UNDER rc=%d bytes=%d", &res.UnderRC, &bytes); err != nil {
				return res, fmt.Errorf("parse ALLOC_UNDER %q: %w", line, err)
			}
			sawUnder = true
		case strings.HasPrefix(line, "ALLOC_OVER "):
			var bytes int64
			if _, err := fmt.Sscanf(line, "ALLOC_OVER rc=%d bytes=%d", &res.OverRC, &bytes); err != nil {
				return res, fmt.Errorf("parse ALLOC_OVER %q: %w", line, err)
			}
			res.HasOver = true
		}
	}
	if !sawInfo || !sawUnder {
		return res, fmt.Errorf("incomplete HIP probe output:\n%s", out)
	}
	return res, nil
}

func extractEnvLine(out, key string) (string, error) {
	prefix := key + "="
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if val, ok := strings.CutPrefix(line, prefix); ok && val != "" {
			return val, nil
		}
	}
	return "", fmt.Errorf("%s not found in output:\n%s", key, out)
}

// parseCUMask parses ROCm HSA_CU_MASK ("0:0-75;1:0-15,32-47") into a map from
// container-local device index to its set of enabled CU indices.
func parseCUMask(mask string) (map[int]map[int]struct{}, error) {
	mask = strings.TrimSpace(mask)
	if mask == "" {
		return nil, fmt.Errorf("empty HSA_CU_MASK")
	}
	out := make(map[int]map[int]struct{})
	for entry := range strings.SplitSeq(mask, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		devPart, rangePart, ok := strings.Cut(entry, ":")
		if !ok || rangePart == "" {
			return nil, fmt.Errorf("invalid HSA_CU_MASK entry %q", entry)
		}
		devIdx, err := strconv.Atoi(devPart)
		if err != nil || devIdx < 0 {
			return nil, fmt.Errorf("invalid device index %q in %q", devPart, entry)
		}
		set := out[devIdx]
		if set == nil {
			set = make(map[int]struct{})
			out[devIdx] = set
		}
		for tok := range strings.SplitSeq(rangePart, ",") {
			if startStr, endStr, hasDash := strings.Cut(tok, "-"); hasDash {
				start, err1 := strconv.Atoi(startStr)
				end, err2 := strconv.Atoi(endStr)
				if err1 != nil || err2 != nil || start < 0 || end < start {
					return nil, fmt.Errorf("invalid CU range %q in %q", tok, entry)
				}
				for cu := start; cu <= end; cu++ {
					set[cu] = struct{}{}
				}
			} else {
				cu, err := strconv.Atoi(tok)
				if err != nil || cu < 0 {
					return nil, fmt.Errorf("invalid CU index %q in %q", tok, entry)
				}
				set[cu] = struct{}{}
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no device entries in HSA_CU_MASK %q", mask)
	}
	return out, nil
}

func cuMaskOverlap(a, b map[int]struct{}) int {
	n := 0
	for cu := range a {
		if _, ok := b[cu]; ok {
			n++
		}
	}
	return n
}
