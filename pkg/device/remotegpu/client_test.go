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
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func clientTestDevice(t *testing.T) *RemoteGPUDevices {
	cfg := testConfig()
	cfg.ClientImage = "lupine-client:test"
	d := InitRemoteGPUDevice(cfg)
	t.Cleanup(func() { RemoteGPUClientImage = "" })
	return d
}

func remoteClientContainer(name string) corev1.Container {
	return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
		"nvidia.com/remote-gpu": resource.MustParse("2"),
	}}}
}

// envOf returns a container's entry for one variable, if it has one.
func envOf(ctr *corev1.Container, name string) *corev1.EnvVar {
	for i := range ctr.Env {
		if ctr.Env[i].Name == name {
			return &ctr.Env[i]
		}
	}
	return nil
}

// envValue returns a container's literal value for one variable.
func envValue(ctr *corev1.Container, name string) string {
	if env := envOf(ctr, name); env != nil {
		return env.Value
	}
	return ""
}

func TestZeroRemoteGPUDoesNotInjectClient(t *testing.T) {
	oldCount, oldImage := RemoteGPUResourceCount, RemoteGPUClientImage
	t.Cleanup(func() { RemoteGPUResourceCount, RemoteGPUClientImage = oldCount, oldImage })
	RemoteGPUResourceCount, RemoteGPUClientImage = "nvidia.com/remote-gpu", "lupine-client:test"
	dev := &RemoteGPUDevices{}
	for _, mixed := range []bool{false, true} {
		cpu := remoteClientContainer("preprocess")
		cpu.Resources.Limits[corev1.ResourceName(RemoteGPUResourceCount)] = resource.MustParse("0")
		cpu.Env = []corev1.EnvVar{{Name: "CUDA_VISIBLE_DEVICES", Value: "-1"}}
		pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{*cpu.DeepCopy()}}}
		if mixed {
			pod.Spec.Containers = []corev1.Container{remoteClientContainer("train")}
		} else {
			pod.Spec.Containers = []corev1.Container{{Name: "train"}}
		}
		found, err := dev.MutateAdmission(&pod.Spec.InitContainers[0], pod)
		if err != nil || !found {
			t.Fatalf("explicit zero must still be recognized: found=%v err=%v", found, err)
		}
		if _, err := dev.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
			t.Fatal(err)
		}
		FinalizeAdmission(pod)
		if !reflect.DeepEqual(pod.Spec.InitContainers[len(pod.Spec.InitContainers)-1], cpu) {
			t.Errorf("mixed=%v: zero-count init container was changed", mixed)
		}
		if mixed {
			if len(pod.Spec.InitContainers) != 2 || pod.Spec.InitContainers[0].Name != clientVolumeName || envOf(&pod.Spec.Containers[0], lupineServerEnv) == nil {
				t.Fatal("missing delivery for the GPU workload")
			}
		} else if len(pod.Spec.Volumes) != 0 || len(pod.Spec.InitContainers) != 1 || pod.Labels[RemoteGPUPodLabel] != "" {
			t.Error("zero-only pod received RemoteGPU delivery or labeling")
		}
	}
}

func TestClientDeliverySharedAndIdempotent(t *testing.T) {
	d := clientTestDevice(t)
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("a"), remoteClientContainer("b"), {Name: "sidecar"}}}}
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "LD_LIBRARY_PATH", Value: "/custom/lib"}, {Name: "LD_PRELOAD", Value: "/custom/preload.so"}}
	pod.Spec.Containers[0].Resources.Limits["nvidia.com/remote-gpu-memory"] = resource.MustParse("3000")
	for range 2 {
		for i := range pod.Spec.Containers {
			if _, err := d.MutateAdmission(&pod.Spec.Containers[i], pod); err != nil {
				t.Fatal(err)
			}
		}
		FinalizeAdmission(pod)
	}
	if len(pod.Spec.InitContainers) != 1 || len(pod.Spec.Volumes) != 1 {
		t.Fatalf("delivery duplicated: %+v", pod.Spec)
	}
	// The pod's server holds it to its memory, so the client gets no
	// HAMi-core of its own.
	if envValue(&pod.Spec.Containers[0], "LD_PRELOAD") != "/custom/preload.so" || envOf(&pod.Spec.Containers[0], "CUDA_DEVICE_MEMORY_LIMIT") != nil {
		t.Fatal("memory request armed the client")
	}
	if envValue(&pod.Spec.Containers[0], "LD_LIBRARY_PATH") != "/custom/lib" {
		t.Fatal("lost workload library path")
	}
	if len(pod.Spec.Containers[2].VolumeMounts) != 0 || len(pod.Spec.Containers[2].Env) != 0 {
		t.Fatal("modified non-GPU sidecar")
	}
	for _, c := range pod.Spec.Containers[:2] {
		if envValue(&c, "LUPINE_LIBCUDA") != clientMountPath+"/libcuda.so.1" || envValue(&c, "NVIDIA_VISIBLE_DEVICES") != "void" {
			t.Fatal("client environment missing")
		}
	}
}

func TestClientDeliveryBeforeGPUInitContainers(t *testing.T) {
	d := clientTestDevice(t)
	pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{remoteClientContainer("warmup-a"), remoteClientContainer("warmup-b")}}}
	pod.Spec.InitContainers[0].Resources.Limits["nvidia.com/remote-gpu-memory"] = resource.MustParse("3000")
	// Match webhook iteration: appending delivery cannot skip the second init.
	for i := range pod.Spec.InitContainers {
		if _, err := d.MutateAdmission(&pod.Spec.InitContainers[i], pod); err != nil {
			t.Fatal(err)
		}
	}
	FinalizeAdmission(pod)
	if len(pod.Spec.InitContainers) != 3 {
		t.Fatalf("missing delivery: %+v", pod.Spec.InitContainers)
	}
	for i, name := range []string{"warmup-a", "warmup-b"} {
		c := pod.Spec.InitContainers[i+1]
		if c.Name != name || envValue(&c, "LUPINE_LIBCUDA") == "" {
			t.Fatalf("init lost or unwired: %+v", c)
		}
	}
	if pod.Spec.InitContainers[0].Name != clientVolumeName {
		t.Fatal("delivery must precede workload init")
	}
}

// Workloads can use ordinary mounts to replace any library loaded by absolute
// path. Admission supplies the referenced volume without altering that mount.
func TestClientDeliveryPreservesExplicitLibraryMount(t *testing.T) {
	d := clientTestDevice(t)
	mount := corev1.VolumeMount{Name: clientVolumeName, MountPath: "/usr/local/lib/python3.12/dist-packages/nvidia/nccl/lib/libnccl.so.2", SubPath: "libnccl.so.2", ReadOnly: true}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("vllm")}}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{mount}
	for range 2 {
		if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
			t.Fatal(err)
		}
	}
	if len(pod.Spec.Containers[0].VolumeMounts) != 6 || !reflect.DeepEqual(pod.Spec.Containers[0].VolumeMounts[0], mount) {
		t.Fatal("workload library mount changed or duplicated")
	}
	if len(pod.Spec.Volumes) != 1 || pod.Spec.Volumes[0].Name != mount.Name || pod.Spec.Volumes[0].EmptyDir == nil {
		t.Fatal("referenced client volume not supplied")
	}
}

func TestClientDeliveryMountsOnlyLupine(t *testing.T) {
	d := clientTestDevice(t)
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("app")}}}
	ctr := &pod.Spec.Containers[0]
	if _, err := d.MutateAdmission(ctr, pod); err != nil {
		t.Fatal(err)
	}
	FinalizeAdmission(pod)
	if len(pod.Spec.InitContainers) != 1 || len(ctr.VolumeMounts) != 5 {
		t.Fatal("unexpected preparation or cache mounts")
	}
	if !reflect.DeepEqual(ctr.VolumeMounts[len(ctr.VolumeMounts)-1], corev1.VolumeMount{Name: clientVolumeName, MountPath: clientSMIMountPath, SubPath: clientSMIWrapperName, ReadOnly: true}) {
		t.Fatal("nvidia-smi not mounted from the client image")
	}
	if envOf(ctr, "LD_PRELOAD") != nil {
		t.Fatal("client delivery must not preload Lupine")
	}
	if envOf(ctr, "LD_LIBRARY_PATH") != nil {
		t.Fatal("must preserve image library search paths")
	}
}

func TestClientDeliveryPreservesSourcedLibraryPath(t *testing.T) {
	d := clientTestDevice(t)
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("app")}}}
	original := corev1.EnvVar{Name: "LD_LIBRARY_PATH", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "path"}}}
	pod.Spec.Containers[0].Env = []corev1.EnvVar{original}
	if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(envOf(&pod.Spec.Containers[0], "LD_LIBRARY_PATH"), &original) {
		t.Fatal("changed sourced library path")
	}
}

func TestClientDeliveryOptOut(t *testing.T) {
	d := clientTestDevice(t)
	for _, global := range []bool{false, true} {
		pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("app")}}}
		if global {
			RemoteGPUClientImage = ""
		} else {
			pod.Annotations = map[string]string{ClientInjectionAnnotation: "disabled"}
		}
		if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
			t.Fatal(err)
		}
		if len(pod.Spec.InitContainers) != 0 || envOf(&pod.Spec.Containers[0], "LUPINE_LIBCUDA") != nil {
			t.Fatal("opt-out ignored")
		}
		if envOf(&pod.Spec.Containers[0], lupineWorkloadIDEnv) == nil || envOf(&pod.Spec.Containers[0], lupineServerEnv) == nil {
			t.Fatal("opt-out disabled identity/endpoint")
		}
	}
}

func TestClientDeliveryRejectsConflicts(t *testing.T) {
	d := clientTestDevice(t)
	cases := map[string]func(*corev1.Pod){
		"mount collision": func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "mine", MountPath: clientMountPath}}
		},
		"driver mount collision": func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "mine", MountPath: "/usr/local/nvidia/lib64/libcuda.so.1"}}
		},
		"nvidia-smi mount collision": func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "mine", MountPath: clientSMIMountPath}}
		},
		"volume collision": func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{Name: clientVolumeName, VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/mine"}}}}
		},
		"initializer collision": func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: clientVolumeName, Image: "mine"}}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			p := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("app")}}}
			setup(p)
			before := p.DeepCopy()
			if _, err := d.MutateAdmission(&p.Spec.Containers[0], p); err == nil {
				t.Fatal("conflict accepted")
			}
			if !reflect.DeepEqual(before, p) {
				t.Fatal("conflict partly mutated Pod")
			}
		})
	}
}

func TestFinalizeAdmissionLeavesNonGPUInitOrderUnchanged(t *testing.T) {
	clientTestDevice(t)
	p := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: "setup"}, {Name: clientVolumeName}}}}
	before := p.DeepCopy()
	FinalizeAdmission(p)
	if !reflect.DeepEqual(before, p) {
		t.Fatal("reordered non-GPU workload")
	}
}

// Exercise the copy command against common client-image layouts.
func TestClientDeliveryKnownDependency(t *testing.T) {
	for _, layout := range []string{"usr/lib/x86_64-linux-gnu", "usr/lib/aarch64-linux-gnu", "usr/lib64", "lib64", "usr/lib", "lib"} {
		t.Run(layout, func(t *testing.T) {
			root := t.TempDir()
			source, target, libraries := filepath.Join(root, "driver"), filepath.Join(root, "delivered"), filepath.Join(root, layout)
			for _, path := range []string{source, target, libraries} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			smi := filepath.Join(root, "nvidia-smi")
			for path, data := range map[string]string{
				filepath.Join(source, "libcuda.so.1"):            "driver",
				filepath.Join(libraries, "libnghttp2.so.14.0.0"): "nghttp2",
				filepath.Join(libraries, "libssl.so.3"):          "unrelated",
				smi:                                              "smi",
			} {
				if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("libnghttp2.so.14.0.0", filepath.Join(libraries, "libnghttp2.so.14")); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-ec", clientDeliveryScript, "delivery-test", source, target, filepath.Join(root, "missing"), libraries)
			cmd.Env = append(os.Environ(), "NVIDIA_SMI_SOURCE="+smi)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("delivery: %v: %s", err, output)
			}
			got, err := os.ReadFile(filepath.Join(target, "libnghttp2.so.14"))
			if err != nil || string(got) != "nghttp2" {
				t.Fatalf("dependency: %q, %v", got, err)
			}
			got, err = os.ReadFile(filepath.Join(target, clientSMIBinaryName))
			if err != nil || string(got) != "smi" {
				t.Fatalf("nvidia-smi: %q, %v", got, err)
			}
			got, err = os.ReadFile(filepath.Join(target, clientSMIWrapperName))
			if err != nil || string(got) != clientSMIWrapper {
				t.Fatalf("nvidia-smi wrapper: %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(target, "libssl.so.3")); !os.IsNotExist(err) {
				t.Fatalf("must not copy unrelated libraries: %v", err)
			}
			cmd = exec.Command("sh", "-ec", clientDeliveryScript, "delivery-test", source, target, filepath.Join(root, "missing"))
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "libnghttp2.so.14 not found") {
				t.Fatalf("missing dependency: %v: %s", err, output)
			}
			cmd = exec.Command("sh", "-ec", clientDeliveryScript, "delivery-test", source, target, libraries)
			cmd.Env = append(os.Environ(), "NVIDIA_SMI_SOURCE="+filepath.Join(root, "missing-smi"))
			output, err = cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "nvidia-smi not found") {
				t.Fatalf("missing nvidia-smi: %v: %s", err, output)
			}
		})
	}
}

// A failing nvidia-smi copy must fail delivery even when the wrapper write would succeed.
// Calling the installer in an || list disables errexit for the whole function.
func TestClientDeliveryNVIDIASmiCopyFailure(t *testing.T) {
	root := t.TempDir()
	source, target, libraries, bin := filepath.Join(root, "driver"), filepath.Join(root, "delivered"), filepath.Join(root, "lib"), filepath.Join(root, "bin")
	for _, path := range []string{source, target, libraries, bin} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	smi := filepath.Join(root, "nvidia-smi")
	for path, data := range map[string]string{
		filepath.Join(source, "libcuda.so.1"):        "driver",
		filepath.Join(libraries, "libnghttp2.so.14"): "nghttp2",
		smi: "smi",
	} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stub := "#!/bin/sh\n" +
		"if [ \"$1\" = -L ] && [ \"$(basename \"$2\")\" = " + clientSMIBinaryName + " ]; then\n" +
		"echo \"cp nvidia-smi failed\" >&2\n" +
		"exit 1\n" +
		"fi\n" +
		"exec /bin/cp \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "cp"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-ec", clientDeliveryScript, "delivery-test", source, target, libraries)
	cmd.Env = append(os.Environ(), "NVIDIA_SMI_SOURCE="+smi, "PATH="+bin+":"+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "cp nvidia-smi failed") {
		t.Fatalf("nvidia-smi copy failure: %v: %s", err, output)
	}
}

// Delivery holds the workload back until nvidia-smi reaches the pod's server,
// which starts beside it on the GPU node.
func TestClientDeliveryWaitsForTheServer(t *testing.T) {
	delivery := clientDeliveryContainer()
	server := envOf(&delivery, lupineServerEnv)
	if server == nil || server.ValueFrom == nil || server.ValueFrom.FieldRef.FieldPath != "metadata.annotations['"+LupineServerAnno+"']" {
		t.Fatalf("delivery is not given the server: %+v", delivery.Env)
	}
	root := t.TempDir()
	source, target, libraries := filepath.Join(root, "driver"), filepath.Join(root, "delivered"), filepath.Join(root, "lib")
	for _, path := range []string{source, target, libraries} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(libraries, "libnghttp2.so.14"), []byte("nghttp2"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Fails until its second run, as nvidia-smi does until the server listens.
	smi := filepath.Join(root, "nvidia-smi")
	script := "#!/bin/sh\n" +
		"[ \"$1\" = -L ] && [ \"$LD_LIBRARY_PATH\" = " + target + " ] || exit 2\n" +
		"n=$(($(cat " + root + "/runs 2>/dev/null || echo 0) + 1)); echo $n > " + root + "/runs; [ $n -ge 2 ]\n"
	if err := os.WriteFile(smi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-ec", clientDeliveryScript, "delivery-test", source, target, libraries)
	cmd.Env = append(os.Environ(), "NVIDIA_SMI_SOURCE="+smi, "LUPINE_SERVER=10.0.0.5:14834")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("delivery: %v: %s", err, output)
	}
	if runs, _ := os.ReadFile(filepath.Join(root, "runs")); strings.TrimSpace(string(runs)) != "2" {
		t.Fatalf("nvidia-smi ran %q times, want 2", runs)
	}
}

func TestClientDeliveryRejectsAlteredReservedInitializer(t *testing.T) {
	d := clientTestDevice(t)
	cases := map[string]func(*corev1.Container){
		"image":         func(c *corev1.Container) { c.Image = "other" },
		"command":       func(c *corev1.Container) { c.Command = []string{"other"} },
		"environment":   func(c *corev1.Container) { c.Env = nil },
		"args":          func(c *corev1.Container) { c.Args = []string{"unexpected"} },
		"missing mount": func(c *corev1.Container) { c.VolumeMounts = nil },
		"mount source":  func(c *corev1.Container) { c.VolumeMounts[0].Name = "other" },
		"mount options": func(c *corev1.Container) { c.VolumeMounts[0].ReadOnly = true },
		"envFrom": func(c *corev1.Container) {
			c.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "delivery-env"}}}}
		},
		"security context": func(c *corev1.Container) {
			privileged := true
			c.SecurityContext = &corev1.SecurityContext{Privileged: &privileged}
		},
		"restart policy": func(c *corev1.Container) {
			policy := corev1.ContainerRestartPolicyAlways
			c.RestartPolicy = &policy
		},
		"lifecycle": func(c *corev1.Container) {
			c.Lifecycle = &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
		},
		"working directory": func(c *corev1.Container) { c.WorkingDir = "/other" },
		"library source mount": func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "other", MountPath: "/opt/lupine/lib"})
		},
		"executable mount": func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "other", MountPath: "/usr/bin/nvidia-smi"})
		},
		"extended resource limit": func(c *corev1.Container) {
			c.Resources.Limits = corev1.ResourceList{"example.com/gpu": resource.MustParse("1")}
		},
		"extended resource request": func(c *corev1.Container) {
			c.Resources.Requests = corev1.ResourceList{"example.com/gpu": resource.MustParse("1")}
		},
		"resource claim": func(c *corev1.Container) {
			c.Resources.Claims = []corev1.ResourceClaim{{Name: "claim"}}
		},
		"unexpected field":   func(c *corev1.Container) { c.Stdin = true },
		"pull never":         func(c *corev1.Container) { c.ImagePullPolicy = corev1.PullNever },
		"termination path":   func(c *corev1.Container) { c.TerminationMessagePath = "/other" },
		"termination policy": func(c *corev1.Container) { c.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError },
		"writable service account mount": func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "kube-api-access-abcde", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount"})
		},
		"service account subpath": func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "kube-api-access-abcde", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true, SubPath: "other"})
		},
		"duplicate service account mount": func(c *corev1.Container) {
			mount := corev1.VolumeMount{Name: "kube-api-access-abcde", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true}
			c.VolumeMounts = append(c.VolumeMounts, mount, mount)
		},
		"conflicting extra mount": func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "other", MountPath: "/lupine-lib"})
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			init := clientDeliveryContainer()
			change(&init)
			pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{init}, Containers: []corev1.Container{remoteClientContainer("app")}}}
			before := pod.DeepCopy()
			if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err == nil {
				t.Fatal("altered initializer accepted")
			}
			if !reflect.DeepEqual(before, pod) {
				t.Fatal("pod changed on rejection")
			}
		})
	}
}

func TestClientDeliveryReadmissionWithAdmissionMutations(t *testing.T) {
	d := clientTestDevice(t)
	cases := map[string]func(*corev1.Container){
		"empty resource maps": func(c *corev1.Container) {
			c.Resources.Requests = corev1.ResourceList{}
			c.Resources.Limits = corev1.ResourceList{}
		},
		"standard resource defaults": func(c *corev1.Container) {
			c.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")}
			c.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("256Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("2Gi")}
		},
		"AlwaysPullImages": func(c *corev1.Container) { c.ImagePullPolicy = corev1.PullAlways },
		"LimitRanger": func(c *corev1.Container) {
			c.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}
			c.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}
		},
		"service account mount": func(c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "kube-api-access-abcde", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true})
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("app")}}}
			if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
				t.Fatal(err)
			}
			mutate(&pod.Spec.InitContainers[0])
			before := pod.DeepCopy()
			if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, pod) {
				t.Fatal("readmission changed pod")
			}
		})
	}
}

func TestClientDeliveryReadmissionWithAPIDefaults(t *testing.T) {
	d := clientTestDevice(t)
	for _, tc := range []struct {
		image  string
		policy corev1.PullPolicy
	}{
		{"lupine-client:test", corev1.PullIfNotPresent},
		{"registry.example:5000/lupine-client", corev1.PullAlways},
		{"lupine-client:latest", corev1.PullAlways},
		{"lupine-client@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", corev1.PullIfNotPresent},
		{"lupine-client:latest@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", corev1.PullAlways},
	} {
		image := tc.image
		t.Run(image, func(t *testing.T) {
			RemoteGPUClientImage = image
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("app")}}}
			if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
				t.Fatal(err)
			}
			c := &pod.Spec.InitContainers[0]
			c.ImagePullPolicy = tc.policy
			c.TerminationMessagePath = corev1.TerminationMessagePathDefault
			c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
			before := pod.DeepCopy()
			if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, pod) {
				t.Fatal("readmission changed pod")
			}
		})
	}
}

func TestSameClientDeliverySemanticEquality(t *testing.T) {
	expected := clientDeliveryContainer()
	expected.Resources.Limits = corev1.ResourceList{"example.com/gpu": resource.MustParse("1")}
	actual := *expected.DeepCopy()
	actual.Resources.Limits["example.com/gpu"] = resource.MustParse("1000m")
	actual.Args = []string{}
	if !sameClientDelivery(actual, expected) {
		t.Fatal("equivalent resource quantities and empty arguments should compare equal")
	}
	actual.Resources.Limits["example.com/gpu"] = resource.MustParse("2")
	if sameClientDelivery(actual, expected) {
		t.Fatal("different extended resource limits must not compare equal")
	}
}

func TestClientDeliveryReadmissionWithEmptyArguments(t *testing.T) {
	d := clientTestDevice(t)
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{remoteClientContainer("app")}}}
	if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
		t.Fatal(err)
	}
	pod.Spec.InitContainers[0].Args = []string{}
	if _, err := d.MutateAdmission(&pod.Spec.Containers[0], pod); err != nil {
		t.Fatalf("readmission with empty arguments failed: %v", err)
	}
}

func TestRemoteGPUOverridesDuplicateClientEnv(t *testing.T) {
	oldCount, oldImage := RemoteGPUResourceCount, RemoteGPUClientImage
	t.Cleanup(func() { RemoteGPUResourceCount, RemoteGPUClientImage = oldCount, oldImage })
	RemoteGPUResourceCount, RemoteGPUClientImage = "nvidia.com/remote-gpu", "lupine-client:test"
	dev := &RemoteGPUDevices{}
	ctr := remoteClientContainer("train")
	// A chart's extraEnv can repeat values supplied by its defaults.
	ctr.Env = []corev1.EnvVar{
		{Name: lupineServerEnv, Value: "default:14833"},
		{Name: visibleDevicesEnv, Value: "0"},
		{Name: "NVIDIA_VISIBLE_DEVICES", Value: "none"},
		{Name: "JOB", Value: "train"},
		{Name: lupineServerEnv, Value: "old:14833"},
		{Name: visibleDevicesEnv, Value: "1"},
		{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"},
	}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{ctr}}}
	c := &pod.Spec.Containers[0]
	wantOrder := []string{
		lupineServerEnv, visibleDevicesEnv, "NVIDIA_VISIBLE_DEVICES", "JOB",
		"LUPINE_LIB", "LUPINE_LIBCUDA", remotePodUIDEnv, lupineWorkloadIDEnv,
	}
	for pass := range 2 {
		if _, err := dev.MutateAdmission(c, pod); err != nil {
			t.Fatal(err)
		}
		FinalizeAdmission(pod)
		var gotOrder []string
		for _, env := range c.Env {
			gotOrder = append(gotOrder, env.Name)
		}
		if !reflect.DeepEqual(gotOrder, wantOrder) {
			t.Errorf("admission pass %d: env order = %v, want %v", pass+1, gotOrder, wantOrder)
		}
	}
	// Kubelet processes env in order, so the last occurrence wins.
	effective := map[string]corev1.EnvVar{}
	counts := map[string]int{}
	for _, e := range c.Env {
		effective[e.Name] = e
		counts[e.Name]++
	}
	for name, key := range map[string]string{lupineServerEnv: LupineServerAnno, visibleDevicesEnv: VisibleDevicesAnnoPrefix + c.Name} {
		src := effective[name].ValueFrom
		if counts[name] != 1 || src == nil || src.FieldRef == nil || src.FieldRef.FieldPath != "metadata.annotations['"+key+"']" {
			t.Errorf("%s has %d entries, effective value %q", name, counts[name], effective[name].Value)
		}
	}
	if counts["NVIDIA_VISIBLE_DEVICES"] != 1 || effective["NVIDIA_VISIBLE_DEVICES"].Value != "void" || effective["JOB"].Value != "train" {
		t.Error("client isolation or unrelated environment changed")
	}
}
