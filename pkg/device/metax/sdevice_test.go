/*
Copyright 2025 The HAMi Authors.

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

package metax

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"testing"
	"time"

	"gotest.tools/v3/assert"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util/client"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestMutateAdmission(t *testing.T) {
	for _, ts := range []struct {
		name      string
		container *corev1.Container
		pod       *corev1.Pod

		expectedFound bool
		expectedError string
		expectedPod   *corev1.Pod
	}{
		{
			name: "no sgpu resource",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BestEffort,
					},
				},
			},

			expectedFound: false,
			expectedError: "",
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BestEffort,
					},
				},
			},
		},
		{
			name: "qos policy error",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: "best-effortx",
					},
				},
			},

			expectedFound: true,
			expectedError: fmt.Sprintf("%s must be set one of [%s, %s, %s]",
				MetaxSGPUQosPolicy, BestEffort, FixedShare, BurstShare),
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: "best-effortx",
					},
				},
			},
		},
		{
			name: "no qos policy",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},

			expectedFound: true,
			expectedError: "",
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BestEffort,
					},
				},
			},
		},
		{
			name: "pod annotation nil",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{},
			},

			expectedFound: true,
			expectedError: "",
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BestEffort,
					},
				},
			},
		},
		{
			name: "qos policy fit",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BurstShare,
					},
				},
			},

			expectedFound: true,
			expectedError: "",
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BurstShare,
					},
				},
			},
		},
		{
			name: "app class task must allocate single device",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("2"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass: Online,
					},
				},
			},

			expectedFound: true,
			expectedError: "app-class pod must request single device",
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass: Online,
					},
				},
			},
		},
		{
			name: "app class task verify error",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass: "oNLine",
					},
				},
			},

			expectedFound: true,
			expectedError: fmt.Sprintf("%s must be set one of [%s, %s]",
				MetaxSGPUAppClass, Online, Offline),
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass: "oNLine",
					},
				},
			},
		},
		{
			name: "offline task with qos",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass:  Offline,
						MetaxSGPUQosPolicy: "best-effortx",
					},
				},
			},

			expectedFound: true,
			expectedError: fmt.Sprintf("%s must be set one of [%s, %s, %s]",
				MetaxSGPUQosPolicy, BestEffort, FixedShare, BurstShare),
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass:  Offline,
						MetaxSGPUQosPolicy: "best-effortx",
					},
				},
			},
		},
		{
			name: "online task with qos",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass:  Online,
						MetaxSGPUQosPolicy: "best-effortx",
					},
				},
			},

			expectedFound: true,
			expectedError: "",
			expectedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass:  Online,
						MetaxSGPUQosPolicy: "best-effortx",
					},
				},
			},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			metaxSDevice := &MetaxSDevices{}
			resetResourceNames()

			resFound, resErr := metaxSDevice.MutateAdmission(ts.container, ts.pod)

			if resFound != ts.expectedFound {
				t.Errorf("MutateAdmission failed: resFound %v, expectedFound %v",
					resFound, ts.expectedFound)
			}

			resErrString := ""
			if resErr != nil {
				resErrString = resErr.Error()
			}

			if resErrString != ts.expectedError {
				t.Errorf("MutateAdmission failed: resErr %v, expectedError %v",
					resErr, ts.expectedError)
			}

			if !reflect.DeepEqual(ts.expectedPod, ts.pod) {
				t.Errorf("MutateAdmission failed: result %v, expected %v",
					ts.pod, ts.expectedPod)
			}
		})
	}
}

func TestGenerateResourceRequests(t *testing.T) {
	for _, ts := range []struct {
		name      string
		container *corev1.Container

		expected device.ContainerDeviceRequest
	}{
		{
			name: "one full sgpu test",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("1"),
					},
				},
			},

			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           0,
				MemPercentagereq: 100,
				Coresreq:         100,
			},
		},
		{
			name: "two full sgpu test",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu": resource.MustParse("2"),
					},
				},
			},

			expected: device.ContainerDeviceRequest{
				Nums:             2,
				Type:             MetaxSGPUDevice,
				Memreq:           0,
				MemPercentagereq: 100,
				Coresreq:         100,
			},
		},
		{
			name: "one sgpu test set vcore",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("30"),
					},
				},
			},

			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           0,
				MemPercentagereq: 100,
				Coresreq:         30,
			},
		},
		{
			name: "one sgpu test set vmemory",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":    resource.MustParse("1"),
						"metax-tech.com/vmemory": resource.MustParse("16"),
					},
				},
			},

			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           16 * 1024,
				MemPercentagereq: 0,
				Coresreq:         100,
			},
		},
		{
			name: "one sgpu test set vcore&vmemory",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":    resource.MustParse("1"),
						"metax-tech.com/vcore":   resource.MustParse("60"),
						"metax-tech.com/vmemory": resource.MustParse("16"),
					},
				},
			},

			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           16 * 1024,
				MemPercentagereq: 0,
				Coresreq:         60,
			},
		},
		{
			name: "one sgpu test set vcore&vmemory, mem unit Mi",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":    resource.MustParse("1"),
						"metax-tech.com/vcore":   resource.MustParse("60"),
						"metax-tech.com/vmemory": resource.MustParse("1024Mi"),
					},
				},
			},

			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           1024,
				MemPercentagereq: 0,
				Coresreq:         60,
			},
		},
		{
			name: "one sgpu test set vcore&vmemory, mem unit Gi",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":    resource.MustParse("1"),
						"metax-tech.com/vcore":   resource.MustParse("60"),
						"metax-tech.com/vmemory": resource.MustParse("16Gi"),
					},
				},
			},

			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           16 * 1024,
				MemPercentagereq: 0,
				Coresreq:         60,
			},
		},
		{
			name: "memory request overflowing int64 after the memory factor is rejected",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":    resource.MustParse("1"),
						"metax-tech.com/vmemory": resource.MustParse("9100000000000001"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{},
		},
		{
			name: "oversized vcore exceeds int64 range",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("2200000000"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{},
		},
		{
			name: "vcore 0 is accepted",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("0"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           0,
				MemPercentagereq: 100,
				Coresreq:         0,
			},
		},
		{
			name: "vcore 50 is accepted",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("50"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           0,
				MemPercentagereq: 100,
				Coresreq:         50,
			},
		},
		{
			name: "vcore 100 is accepted",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("100"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           0,
				MemPercentagereq: 100,
				Coresreq:         100,
			},
		},
		{
			name: "vcore 101 is rejected",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("101"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{},
		},
		{
			name: "vcore 150 is rejected",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("150"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{},
		},
		{
			name: "vcore 200 is rejected",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("200"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{},
		},
		{
			name: "negative vcore -1 is rejected",
			container: &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"metax-tech.com/sgpu":  resource.MustParse("1"),
						"metax-tech.com/vcore": resource.MustParse("-1"),
					},
				},
			},
			expected: device.ContainerDeviceRequest{},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			metaxSDevice := &MetaxSDevices{}
			resetResourceNames()

			result, _ := metaxSDevice.GenerateResourceRequests(ts.container)

			if !reflect.DeepEqual(ts.expected, result) {
				t.Errorf("GenerateResourceRequests failed: result %v, expected %v",
					result, ts.expected)
			}
		})
	}
}

func TestGetMetaxSDevices(t *testing.T) {
	for _, ts := range []struct {
		name string
		node corev1.Node

		expected []*MetaxSDeviceInfo
	}{
		{
			name: "test normal node",
			node: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "normal",
					Annotations: map[string]string{
						MetaxSDeviceAnno: "[{\"uuid\": \"GPU-123\", \"model\": \"sgpu\", \"totalDevCount\": 16, \"totalCompute\": 100, \"bdf\": \"0000:44:00.0\", \"totalVRam\" : 32768, \"numa\": 1, \"healthy\": true, \"qosPolicy\": \"fixed-share\"}]",
					},
				},
			},

			expected: []*MetaxSDeviceInfo{
				{
					UUID:              "GPU-123",
					BDF:               "0000:44:00.0",
					Model:             "sgpu",
					TotalDevCount:     16,
					TotalCompute:      100,
					TotalVRam:         32768,
					AvailableDevCount: 0,
					AvailableCompute:  0,
					AvailableVRam:     0,
					Numa:              1,
					Healthy:           true,
					QosPolicy:         FixedShare,
				},
			},
		},
		{
			name: "test annotations nil",
			node: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "normal",
					Annotations: map[string]string{},
				},
			},

			expected: []*MetaxSDeviceInfo{},
		},
		{
			name: "test Unmarshal fail",
			node: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "normal",
					Annotations: map[string]string{
						MetaxSDeviceAnno: "",
					},
				},
			},

			expected: []*MetaxSDeviceInfo{},
		},
		{
			name: "test devices len 0",
			node: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "normal",
					Annotations: map[string]string{
						MetaxSDeviceAnno: "[]",
					},
				},
			},

			expected: []*MetaxSDeviceInfo{},
		},
		{
			name: "test null entries",
			node: corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "normal",
					Annotations: map[string]string{
						MetaxSDeviceAnno: "[null]",
					},
				},
			},

			expected: []*MetaxSDeviceInfo{},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			dev := &MetaxSDevices{}
			got, _ := dev.getMetaxSDevices(ts.node)

			if !reflect.DeepEqual(got, ts.expected) {
				t.Errorf("getMetaxSDevices failed: result %v, expected %v",
					got, ts.expected)
			}
		})
	}
}

func TestCheckDeviceQos(t *testing.T) {
	for _, ts := range []struct {
		name    string
		reqQos  string
		usage   device.DeviceUsage
		request device.ContainerDeviceRequest

		expected bool
	}{
		{
			name:   "check no use device",
			reqQos: BestEffort,
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 0,
				CustomInfo: map[string]any{
					"QosPolicy": BurstShare,
				},
			},
			request: device.ContainerDeviceRequest{
				Coresreq: 50,
			},

			expected: true,
		},
		{
			name:   "check request exclusive",
			reqQos: BestEffort,
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 2,
				CustomInfo: map[string]any{
					"QosPolicy": BurstShare,
				},
			},
			request: device.ContainerDeviceRequest{
				Coresreq: 100,
			},

			expected: true,
		},
		{
			name:   "check fail",
			reqQos: BestEffort,
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 2,
				CustomInfo: map[string]any{
					"QosPolicy": BurstShare,
				},
			},
			request: device.ContainerDeviceRequest{
				Coresreq: 50,
			},

			expected: false,
		},
		{
			name:   "check pass",
			reqQos: BestEffort,
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 2,
				CustomInfo: map[string]any{
					"QosPolicy": BestEffort,
				},
			},
			request: device.ContainerDeviceRequest{
				Coresreq: 50,
			},

			expected: true,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			metaxSDevice := &MetaxSDevices{
				jqCache: NewJitteryQosCache(),
			}

			res := metaxSDevice.checkDeviceQos(ts.reqQos, ts.usage, ts.request)
			if res != ts.expected {
				t.Errorf("checkDeviceQos failed: result %v, expected %v",
					res, ts.expected)
			}
		})
	}
}

func TestAddJitteryQos(t *testing.T) {
	for _, ts := range []struct {
		name   string
		reqQos string
		devs   device.PodSingleDevice

		expectedCache map[string]string
	}{
		{
			name:   "request BestEffort",
			reqQos: BestEffort,
			devs: device.PodSingleDevice{
				{
					{
						UUID:      "GPU-123",
						Usedcores: 50,
						CustomInfo: map[string]any{
							"QosPolicy": BestEffort,
						},
					},
					{
						UUID:      "GPU-456",
						Usedcores: 50,
						CustomInfo: map[string]any{
							"QosPolicy": BurstShare,
						},
					},
				},
				{
					{
						UUID:      "GPU-789",
						Usedcores: 100,
						CustomInfo: map[string]any{
							"QosPolicy": BestEffort,
						},
					},
				},
			},

			expectedCache: map[string]string{
				"GPU-456": BestEffort,
				"GPU-789": "",
			},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			metaxSDevice := &MetaxSDevices{
				jqCache: NewJitteryQosCache(),
			}
			metaxSDevice.addJitteryQos(ts.reqQos, ts.devs)

			if !reflect.DeepEqual(metaxSDevice.jqCache.cache, ts.expectedCache) {
				t.Errorf("addJitteryQos failed: result %v, expected %v",
					metaxSDevice.jqCache.cache, ts.expectedCache)
			}
		})
	}
}

func TestMetaxSDevices_Fit(t *testing.T) {
	config := MetaxConfig{
		ResourceVCountName:  "metax-tech.com/sgpu",
		ResourceVCoreName:   "metax-tech.com/vcore",
		ResourceVMemoryName: "metax-tech.com/vmemory",
	}
	dev := InitMetaxSDevice(config)

	tests := []struct {
		name       string
		devices    []*device.DeviceUsage
		request    device.ContainerDeviceRequest
		annos      map[string]string
		wantFit    bool
		wantLen    int
		wantDevIDs []string
		wantReason string
	}{
		{
			name: "fit success",
			devices: []*device.DeviceUsage{
				{
					ID:        "dev-0",
					Index:     0,
					Used:      0,
					Count:     100,
					Usedmem:   0,
					Totalmem:  128,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MetaxSGPUDevice,
					Health:    true,
				},
				{
					ID:        "dev-1",
					Index:     0,
					Used:      0,
					Count:     100,
					Usedmem:   0,
					Totalmem:  128,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MetaxSGPUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           64,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    1,
			wantDevIDs: []string{"dev-1"},
			wantReason: "",
		},
		{
			name: "fit fail: memory not enough",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  128,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardInsufficientMemory",
		},
		{
			name: "fit fail: core not enough",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1024,
				Totalcore: 100,
				Usedcores: 100,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardInsufficientCore",
		},
		{
			name: "fit fail: type mismatch",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  128,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Health:    true,
				Type:      MetaxSGPUDevice,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             "OtherType",
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardTypeMismatch",
		},
		{
			name: "fit fail: online task, app class unfit",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      1,
				Count:     100,
				Usedmem:   64,
				Totalmem:  128,
				Totalcore: 100,
				Usedcores: 10,
				Numa:      0,
				Health:    true,
				Type:      MetaxSGPUDevice,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{},
							},
						},
					},
				},
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos: map[string]string{
				MetaxSGPUAppClass: Online,
			},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardAppClassMismatch",
		},
		{
			name: "fit fail: normal task, app class unfit",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      1,
				Count:     100,
				Usedmem:   64,
				Totalmem:  128,
				Totalcore: 100,
				Usedcores: 10,
				Numa:      0,
				Health:    true,
				Type:      MetaxSGPUDevice,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									MetaxSGPUAppClass: Online,
								},
							},
						},
					},
				},
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardAppClassMismatch",
		},
		{
			name: "fit fail: device unhealthy",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  128,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Health:    false,
				Type:      MetaxSGPUDevice,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUnhealthy",
		},
		{
			name: "fit fail: card overused",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      100,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardTimeSlicingExhausted",
		},
		{
			name: "fit success: but core limit can't exceed 100",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         120,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "core limit out of range",
		},
		{
			name: "fit fail:  card exclusively",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         100,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "fit fail: user assign use uuid mismatch",
			devices: []*device.DeviceUsage{{
				ID:        "dev-1",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{MetaxUseUUID: "dev-0"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUuidMismatch",
		},
		{
			name: "fit fail: user assign no use uuid match",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      0,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 0,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         50,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{MetaxNoUseUUID: "dev-0"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUuidMismatch",
		},
		{
			name: "fit fail:  CardComputeUnitsExhausted",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 100,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         0,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardComputeUnitsExhausted",
		},
		{
			name: "fit fail:  AllocatedCardsInsufficientRequest",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 10,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             2,
				Memreq:           512,
				MemPercentagereq: 0,
				Coresreq:         20,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 AllocatedCardsInsufficientRequest",
		},
		{
			name: "fit success:  memory percentage",
			devices: []*device.DeviceUsage{{
				ID:        "dev-0",
				Index:     0,
				Used:      20,
				Count:     100,
				Usedmem:   0,
				Totalmem:  1280,
				Totalcore: 100,
				Usedcores: 10,
				Numa:      0,
				Type:      MetaxSGPUDevice,
				Health:    true,
			}},
			request: device.ContainerDeviceRequest{
				Nums:             1,
				Memreq:           0,
				MemPercentagereq: 10,
				Coresreq:         20,
				Type:             MetaxSGPUDevice,
			},
			annos:      map[string]string{},
			wantFit:    true,
			wantLen:    1,
			wantDevIDs: []string{"dev-0"},
			wantReason: "",
		},
		{
			name: "mutex policy rejects used device",
			devices: []*device.DeviceUsage{
				{
					ID:        "dev-0",
					Index:     0,
					Used:      1,
					Count:     100,
					Usedmem:   0,
					Totalmem:  128,
					Totalcore: 100,
					Usedcores: 0,
					Numa:      0,
					Type:      MetaxSGPUDevice,
					Health:    true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:     1,
				Memreq:   64,
				Coresreq: 50,
				Type:     MetaxSGPUDevice,
			},
			annos:      map[string]string{"hami.io/gpu-scheduler-policy": "mutex"},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "mutex policy reports a used card of another app class as a conflict",
			devices: []*device.DeviceUsage{
				{
					ID: "dev-0", Index: 0, Used: 1, Count: 100, Totalmem: 128, Usedmem: 16, Totalcore: 100, Usedcores: 10,
					Type: MetaxSGPUDevice, Health: true,
					PodInfos: []*device.PodInfo{{Pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other"}}}},
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:     1,
				Memreq:   32,
				Coresreq: 50,
				Type:     MetaxSGPUDevice,
			},
			annos: map[string]string{
				"hami.io/gpu-scheduler-policy": "mutex",
				MetaxSGPUAppClass:              Online,
			},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "mutex policy reports a used card of another qos policy as a conflict",
			devices: []*device.DeviceUsage{
				{
					ID: "dev-0", Index: 0, Used: 1, Count: 100, Totalmem: 128, Usedmem: 16, Totalcore: 100, Usedcores: 10,
					Type: MetaxSGPUDevice, Health: true, CustomInfo: map[string]any{"QosPolicy": BestEffort},
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:     1,
				Memreq:   32,
				Coresreq: 50,
				Type:     MetaxSGPUDevice,
			},
			annos: map[string]string{
				"hami.io/gpu-scheduler-policy": "mutex",
				MetaxSGPUQosPolicy:             FixedShare,
			},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 ExclusiveDeviceAllocateConflict",
		},
		{
			name: "mutex policy still reports a used card the pod excludes by uuid as a uuid mismatch",
			devices: []*device.DeviceUsage{
				{
					ID: "dev-0", Index: 0, Used: 1, Count: 100, Totalmem: 128, Usedmem: 16, Totalcore: 100, Usedcores: 10,
					Type: MetaxSGPUDevice, Health: true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:     1,
				Memreq:   32,
				Coresreq: 50,
				Type:     MetaxSGPUDevice,
			},
			annos: map[string]string{
				"hami.io/gpu-scheduler-policy": "mutex",
				MetaxNoUseUUID:                 "dev-0",
			},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardUuidMismatch",
		},
		{
			name: "mutex policy reports a used card with no free slices as exhausted slices",
			devices: []*device.DeviceUsage{
				{
					ID: "dev-0", Index: 0, Used: 2, Count: 2, Totalmem: 128, Usedmem: 16, Totalcore: 100, Usedcores: 10,
					Type: MetaxSGPUDevice, Health: true,
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:     1,
				Memreq:   32,
				Coresreq: 50,
				Type:     MetaxSGPUDevice,
			},
			annos: map[string]string{
				"hami.io/gpu-scheduler-policy": "mutex",
			},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardTimeSlicingExhausted",
		},
		{
			name: "used card of another qos policy is a qos mismatch",
			devices: []*device.DeviceUsage{
				{
					ID: "dev-qos", Index: 0, Used: 1, Count: 100, Totalmem: 128, Usedmem: 16, Totalcore: 100, Usedcores: 10,
					Type: MetaxSGPUDevice, Health: true, CustomInfo: map[string]any{"QosPolicy": BestEffort},
				},
			},
			request: device.ContainerDeviceRequest{
				Nums:     1,
				Memreq:   32,
				Coresreq: 50,
				Type:     MetaxSGPUDevice,
			},
			annos: map[string]string{
				MetaxSGPUQosPolicy: FixedShare,
			},
			wantFit:    false,
			wantLen:    0,
			wantDevIDs: []string{},
			wantReason: "1/1 CardQosPolicyMismatch",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			allocated := &device.PodDevices{}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: test.annos,
				},
			}
			fit, result, reason := dev.Fit(test.devices, test.request, pod, &device.NodeInfo{}, allocated)
			if fit != test.wantFit {
				t.Errorf("Fit: got %v, want %v", fit, test.wantFit)
			}
			if test.wantFit {
				if len(result[MetaxSGPUDevice]) != test.wantLen {
					t.Errorf("expected len: %d, got len %d", test.wantLen, len(result[MetaxSGPUDevice]))
				}
				for idx, id := range test.wantDevIDs {
					if id != result[MetaxSGPUDevice][idx].UUID {
						t.Errorf("expected device id: %s, got device id %s", id, result[MetaxSGPUDevice][idx].UUID)
					}
				}
			}

			if reason != test.wantReason {
				t.Errorf("expected reason: %s, got reason: %s", test.wantReason, reason)
			}
		})
	}
}

func TestMetaxSDevices_AddResourceUsage(t *testing.T) {
	tests := []struct {
		name          string
		pod           *corev1.Pod
		usage         *device.DeviceUsage
		ctr           *device.ContainerDevice
		wantUsed      int64
		wantUsedcores int64
		wantUsedmem   int64
		wantQosExists bool
		wantQos       any
	}{
		{
			name: "non-online pod updates usage and sets QosPolicy",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: FixedShare,
					},
				},
			},
			usage: &device.DeviceUsage{
				ID:        "GPU-0",
				Used:      1,
				Usedcores: 20,
				Usedmem:   1024,
				CustomInfo: map[string]any{
					"QosPolicy": "",
				},
			},
			ctr: &device.ContainerDevice{
				UUID:      "GPU-0",
				Usedcores: 30,
				Usedmem:   2048,
			},
			wantUsed:      2,
			wantUsedcores: 50,
			wantUsedmem:   3072,
			wantQosExists: true,
			wantQos:       FixedShare,
		},
		{
			name: "non-online exclusive pod clears QosPolicy when Usedcores is 100",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: FixedShare,
					},
				},
			},
			usage: &device.DeviceUsage{
				ID:        "GPU-1",
				Used:      0,
				Usedcores: 0,
				Usedmem:   0,
				CustomInfo: map[string]any{
					"QosPolicy": BestEffort,
				},
			},
			ctr: &device.ContainerDevice{
				UUID:      "GPU-1",
				Usedcores: 100,
				Usedmem:   4096,
			},
			wantUsed:      1,
			wantUsedcores: 100,
			wantUsedmem:   4096,
			wantQosExists: true,
			wantQos:       "",
		},
		{
			name: "online pod updates usage without changing QosPolicy",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUAppClass:  Online,
						MetaxSGPUQosPolicy: FixedShare,
					},
				},
			},
			usage: &device.DeviceUsage{
				ID:        "GPU-2",
				Used:      0,
				Usedcores: 0,
				Usedmem:   0,
				CustomInfo: map[string]any{
					"QosPolicy": BestEffort,
				},
			},
			ctr: &device.ContainerDevice{
				UUID:      "GPU-2",
				Usedcores: 50,
				Usedmem:   2048,
			},
			wantUsed:      1,
			wantUsedcores: 50,
			wantUsedmem:   2048,
			wantQosExists: true,
			wantQos:       BestEffort,
		},
		{
			name: "missing QosPolicy key in CustomInfo is not added",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BurstShare,
					},
				},
			},
			usage: &device.DeviceUsage{
				ID:         "GPU-3",
				Used:       0,
				Usedcores:  0,
				Usedmem:    0,
				CustomInfo: map[string]any{},
			},
			ctr: &device.ContainerDevice{
				UUID:      "GPU-3",
				Usedcores: 25,
				Usedmem:   1024,
			},
			wantUsed:      1,
			wantUsedcores: 25,
			wantUsedmem:   1024,
			wantQosExists: false,
		},
		{
			name: "non-string QosPolicy value in CustomInfo is preserved",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						MetaxSGPUQosPolicy: BurstShare,
					},
				},
			},
			usage: &device.DeviceUsage{
				ID:        "GPU-4",
				Used:      0,
				Usedcores: 0,
				Usedmem:   0,
				CustomInfo: map[string]any{
					"QosPolicy": 42,
				},
			},
			ctr: &device.ContainerDevice{
				UUID:      "GPU-4",
				Usedcores: 25,
				Usedmem:   1024,
			},
			wantUsed:      1,
			wantUsedcores: 25,
			wantUsedmem:   1024,
			wantQosExists: true,
			wantQos:       42,
		},
	}

	sdev := &MetaxSDevices{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := sdev.AddResourceUsage(tt.pod, tt.usage, tt.ctr)
			assert.NilError(t, err)
			assert.Equal(t, tt.usage.Used, tt.wantUsed)
			assert.Equal(t, tt.usage.Usedcores, tt.wantUsedcores)
			assert.Equal(t, tt.usage.Usedmem, tt.wantUsedmem)

			gotQos, exists := tt.usage.CustomInfo["QosPolicy"]
			assert.Equal(t, exists, tt.wantQosExists)
			if tt.wantQosExists {
				assert.Equal(t, gotQos, tt.wantQos)
			}
		})
	}
}

func TestPrioritizeExclusiveDevices(t *testing.T) {
	for _, ts := range []struct {
		name             string
		candidateDevices []*device.DeviceUsage
		require          int

		expectedDevices []*device.DeviceUsage
	}{
		{
			name: "require one device",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},
			require: 1,

			expectedDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},
		},
		{
			name: "require two device",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},
			require: 2,

			expectedDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
			},
		},
		{
			name: "require four device, best result",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-8",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},
			require: 4,

			expectedDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-8",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},
		},
		{
			name: "require four device, general result",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},
			require: 4,

			expectedDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},
		},
		{
			name: "no metalink, require two device",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
			},
			require: 2,

			expectedDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-5",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
			},
		},
		{
			name: "part metalink, require two device, best result",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-3",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
				{
					ID:         "GPU-4",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-8",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
			},
			require: 2,

			expectedDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-8",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
			},
		},
		{
			name: "part metalink, require four device, bad result",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-3",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
				{
					ID:         "GPU-4",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-8",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
			},
			require: 4,

			expectedDevices: []*device.DeviceUsage{
				{
					ID:         "GPU-6",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-7",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-8",
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					CustomInfo: map[string]any{"LinkZone": int64(0)},
				},
			},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			result := prioritizeExclusiveDevices(ts.candidateDevices, ts.require)

			if !reflect.DeepEqual(result, ts.expectedDevices) {
				t.Errorf("prioritizeExclusiveDevices failed: result %v, expected %v",
					result, ts.expectedDevices)
			}
		})
	}
}

func TestNeedScore(t *testing.T) {
	for _, ts := range []struct {
		name       string
		podDevices device.PodSingleDevice

		expected bool
	}{
		{
			name: "enable, allocate 100core",
			podDevices: device.PodSingleDevice{
				{
					{
						Usedcores: 100,
						CustomInfo: map[string]any{
							"Pod.Annotations": map[string]string{
								MetaxSGPUTopologyAware: "true",
							},
						},
					},
				},
			},

			expected: true,
		},
		{
			name: "disable, allocate 100core",
			podDevices: device.PodSingleDevice{
				{
					{
						Usedcores: 100,
						CustomInfo: map[string]any{
							"Pod.Annotations": map[string]string{
								MetaxSGPUTopologyAware: "false",
							},
						},
					},
				},
			},

			expected: false,
		},
		{
			name: "enable, allocate 99core",
			podDevices: device.PodSingleDevice{
				{
					{
						Usedcores: 99,
						CustomInfo: map[string]any{
							"Pod.Annotations": map[string]string{
								MetaxSGPUTopologyAware: "true",
							},
						},
					},
				},
			},

			expected: false,
		},
		{
			name: "enable, container[0]: 99core, container[1]: 100core",
			podDevices: device.PodSingleDevice{
				{
					{
						Usedcores: 99,
						CustomInfo: map[string]any{
							"Pod.Annotations": map[string]string{
								MetaxSGPUTopologyAware: "true",
							},
						},
					},
				},
				{
					{
						Usedcores: 100,
						CustomInfo: map[string]any{
							"Pod.Annotations": map[string]string{
								MetaxSGPUTopologyAware: "true",
							},
						},
					},
				},
			},

			expected: true,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			result := topologyAwareEnable(ts.podDevices)

			if result != ts.expected {
				t.Errorf("needScore failed: result %v, expected %v",
					result, ts.expected)
			}
		})
	}
}

func TestScoreExclusiveDevices(t *testing.T) {
	for _, ts := range []struct {
		name       string
		podDevices device.PodSingleDevice
		previous   []*device.DeviceUsage

		expectedScore int
	}{
		{
			name: "allocate one device, rest zero device",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:       "GPU-4",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-4",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
			},

			expectedScore: 0,
		},
		{
			name: "allocate one device, rest three device",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:       "GPU-4",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-4",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
			},

			expectedScore: -30,
		},
		{
			name: "allocate two device, best result",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:       "GPU-3",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-4",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-4",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
			},

			expectedScore: 60,
		},
		{
			name: "allocate two device, bad result",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:       "GPU-4",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-5",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(2)},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-4",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-7",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-8",
					Used:       1,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},

			expectedScore: 0,
		},
		{
			name: "allocate four device, best result",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:       "GPU-1",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-2",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-3",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-4",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-4",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},

			expectedScore: 600,
		},
		{
			name: "allocate four device, bad result",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:       "GPU-3",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-4",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-5",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(2)},
					},
					{
						UUID:       "GPU-6",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(2)},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{
					ID:         "GPU-2",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-4",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},

			expectedScore: 180,
		},
		{
			name: "allocate eight device",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:       "GPU-1",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-2",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-3",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-4",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(1)},
					},
					{
						UUID:       "GPU-5",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(2)},
					},
					{
						UUID:       "GPU-6",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(2)},
					},
					{
						UUID:       "GPU-7",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(2)},
					},
					{
						UUID:       "GPU-8",
						Usedcores:  100,
						CustomInfo: map[string]any{"LinkZone": int64(2)},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{
					ID:         "GPU-1",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-2",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-3",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-4",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(1)},
				},
				{
					ID:         "GPU-5",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-6",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-7",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
				{
					ID:         "GPU-8",
					Used:       0,
					CustomInfo: map[string]any{"LinkZone": int64(2)},
				},
			},

			expectedScore: 1200,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			result := scoreExclusiveDevices(ts.podDevices, ts.previous)

			if result != ts.expectedScore {
				t.Errorf("scoreExclusiveDevices failed: result %v, expected %v",
					result, ts.expectedScore)
			}
		})
	}
}

func TestCheckAppClass(t *testing.T) {
	for _, ts := range []struct {
		name     string
		reqClass string
		usage    device.DeviceUsage

		expected bool
	}{
		{
			name:     "idle device fit",
			reqClass: Online,
			usage: device.DeviceUsage{
				ID:       "GPU-123",
				Used:     0,
				PodInfos: []*device.PodInfo{},
			},

			expected: true,
		},
		{
			name:     "normal task unfit online device",
			reqClass: "",
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 1,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									MetaxSGPUAppClass: Online,
								},
							},
						},
					},
				},
			},

			expected: false,
		},
		{
			name:     "normal task unfit offline device",
			reqClass: "",
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 1,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									MetaxSGPUAppClass: Offline,
								},
							},
						},
					},
				},
			},

			expected: false,
		},
		{
			name:     "normal task fit normal device",
			reqClass: "",
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 1,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{},
							},
						},
					},
				},
			},

			expected: true,
		},
		{
			name:     "online task unfit normal device",
			reqClass: Online,
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 1,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{},
							},
						},
					},
				},
			},

			expected: false,
		},
		{
			name:     "online task fit online/offline device",
			reqClass: Online,
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 2,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									MetaxSGPUAppClass: Online,
								},
							},
						},
					},
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									MetaxSGPUAppClass: Offline,
								},
							},
						},
					},
				},
			},

			expected: true,
		},
		{
			name:     "offline task unfit online device",
			reqClass: Offline,
			usage: device.DeviceUsage{
				ID:   "GPU-123",
				Used: 2,
				PodInfos: []*device.PodInfo{
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									MetaxSGPUAppClass: Online,
								},
							},
						},
					},
					{
						Pod: &corev1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								Annotations: map[string]string{
									MetaxSGPUAppClass: Offline,
								},
							},
						},
					},
				},
			},

			expected: false,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			res := checkAppClass(ts.reqClass, ts.usage)

			if res != ts.expected {
				t.Errorf("checkAppClass failed: result %v, expected %v",
					res, ts.expected)
			}
		})
	}
}

func TestPrioritizeOnlineDevices(t *testing.T) {
	for _, ts := range []struct {
		name             string
		candidateDevices []*device.DeviceUsage

		expectedDevices []*device.DeviceUsage
	}{
		{
			name: "prioritize idle device",
			candidateDevices: []*device.DeviceUsage{
				{
					ID:       "GPU-1",
					PodInfos: []*device.PodInfo{},
				},
				{
					ID: "GPU-2",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-3",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-4",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-5",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-6",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-7",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
			},

			expectedDevices: []*device.DeviceUsage{
				{
					ID:       "GPU-1",
					PodInfos: []*device.PodInfo{},
				},
			},
		},
		{
			name: "prioritize onlyOnline device",
			candidateDevices: []*device.DeviceUsage{
				{
					ID: "GPU-1",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-2",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-3",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-4",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
			},

			expectedDevices: []*device.DeviceUsage{
				{
					ID: "GPU-1",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "prioritize online&offline device",
			candidateDevices: []*device.DeviceUsage{
				{
					ID: "GPU-1",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-2",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-3",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-4",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-5",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
			},

			expectedDevices: []*device.DeviceUsage{
				{
					ID: "GPU-2",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "prioritize onlyOffline device",
			candidateDevices: []*device.DeviceUsage{
				{
					ID: "GPU-1",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
				{
					ID: "GPU-2",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
			},

			expectedDevices: []*device.DeviceUsage{
				{
					ID: "GPU-1",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
			},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			result := prioritizeOnlineDevices(ts.candidateDevices, 1)

			if !reflect.DeepEqual(result, ts.expectedDevices) {
				t.Errorf("prioritizeOnlineDevices failed: result %v, expected %v",
					result, ts.expectedDevices)
			}
		})
	}
}

func TestScoreOnlineDevices(t *testing.T) {
	for _, ts := range []struct {
		name     string
		pickDevs device.PodSingleDevice
		devs     []*device.DeviceUsage

		expectedScore int
	}{
		{
			name: "test idle device",
			pickDevs: device.PodSingleDevice{
				{
					{
						UUID: "GPU-123",
					},
				},
			},
			devs: []*device.DeviceUsage{
				{
					ID:       "GPU-123",
					PodInfos: []*device.PodInfo{},
				},
			},

			expectedScore: 0,
		},
		{
			name: "test only online device",
			pickDevs: device.PodSingleDevice{
				{
					{
						UUID: "GPU-123",
					},
				},
			},
			devs: []*device.DeviceUsage{
				{
					ID: "GPU-123",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
			},

			expectedScore: -40,
		},
		{
			name: "test only offline device",
			pickDevs: device.PodSingleDevice{
				{
					{
						UUID: "GPU-123",
					},
				},
			},
			devs: []*device.DeviceUsage{
				{
					ID: "GPU-123",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
					},
				},
			},

			expectedScore: -200,
		},
		{
			name: "test online/offline device",
			pickDevs: device.PodSingleDevice{
				{
					{
						UUID: "GPU-123",
					},
				},
			},
			devs: []*device.DeviceUsage{
				{
					ID: "GPU-123",
					PodInfos: []*device.PodInfo{
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Offline,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
						{
							Pod: &corev1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									Annotations: map[string]string{
										MetaxSGPUAppClass: Online,
									},
								},
							},
						},
					},
				},
			},

			expectedScore: -44,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			result := scoreOnlineDevices(ts.pickDevs, ts.devs)

			if !reflect.DeepEqual(result, ts.expectedScore) {
				t.Errorf("scoreOnlineDevices failed: result %v, expected %v",
					result, ts.expectedScore)
			}
		})
	}
}

// TestScoreNodePolicyIndependence verifies that MetaxSDevices.ScoreNode returns
// a score that does not depend on the scheduler policy string. The shared
// scheduler policy layer (policy.OverrideScore) is responsible for weighting and
// adapting this score to the active policy, so ScoreNode itself must produce the
// same value regardless of the policy passed in.
func TestScoreNodePolicyIndependence(t *testing.T) {
	sdev := &MetaxSDevices{}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}

	for _, ts := range []struct {
		name       string
		podDevices device.PodSingleDevice
		previous   []*device.DeviceUsage
	}{
		{
			name: "topology-aware exclusive allocation",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID:      "GPU-3",
						Usedcores: 100,
						CustomInfo: map[string]any{
							"LinkZone": int64(1),
							"Pod.Annotations": map[string]string{
								MetaxSGPUTopologyAware: "true",
							},
						},
					},
					{
						UUID:      "GPU-4",
						Usedcores: 100,
						CustomInfo: map[string]any{
							"LinkZone": int64(1),
							"Pod.Annotations": map[string]string{
								MetaxSGPUTopologyAware: "true",
							},
						},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{ID: "GPU-1", Used: 0, CustomInfo: map[string]any{"LinkZone": int64(1)}},
				{ID: "GPU-2", Used: 0, CustomInfo: map[string]any{"LinkZone": int64(1)}},
				{ID: "GPU-3", Used: 0, CustomInfo: map[string]any{"LinkZone": int64(1)}},
				{ID: "GPU-4", Used: 0, CustomInfo: map[string]any{"LinkZone": int64(1)}},
			},
		},
		{
			name: "online allocation",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{
						UUID: "GPU-1",
						CustomInfo: map[string]any{
							"Pod.Annotations": map[string]string{
								MetaxSGPUAppClass: Online,
							},
						},
					},
				},
			},
			previous: []*device.DeviceUsage{
				{ID: "GPU-1", Used: 0},
				{ID: "GPU-2", Used: 0},
			},
		},
		{
			name: "no topology or online hint scores zero",
			podDevices: device.PodSingleDevice{
				[]device.ContainerDevice{
					{UUID: "GPU-1", Usedcores: 50},
				},
			},
			previous: []*device.DeviceUsage{
				{ID: "GPU-1", Used: 0},
			},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			binpack := sdev.ScoreNode(node, ts.podDevices, ts.previous, "binpack")
			spread := sdev.ScoreNode(node, ts.podDevices, ts.previous, "spread")
			empty := sdev.ScoreNode(node, ts.podDevices, ts.previous, "")

			if binpack != spread || binpack != empty {
				t.Errorf("ScoreNode is policy-dependent: binpack=%v, spread=%v, empty=%v",
					binpack, spread, empty)
			}
		})
	}
}

// TestMetaxSDevicesImplementsPolicyNeutralScorer ensures MetaxSDevices exposes
// the PolicyNeutralScore marker method, which is how the shared policy layer
// discovers that ScoreNode is policy-independent and must be weighted.
func TestMetaxSDevicesImplementsPolicyNeutralScorer(t *testing.T) {
	type policyNeutralScorer interface {
		PolicyNeutralScore()
	}
	var dev device.Devices = &MetaxSDevices{}
	if _, ok := dev.(policyNeutralScorer); !ok {
		t.Errorf("MetaxSDevices does not implement the PolicyNeutralScore marker")
	}
}

func TestSDeviceFit_CoresValidation(t *testing.T) {
	sdev := &MetaxSDevices{}
	devices := []*device.DeviceUsage{
		{
			ID:        "GPU-1",
			Index:     0,
			Count:     10,
			Totalmem:  8000,
			Totalcore: 100,
			Used:      0,
			Usedmem:   0,
			Usedcores: 0,
			Health:    true,
			Type:      MetaxSGPUDevice,
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
	}

	tests := []struct {
		name     string
		coresreq int64
		wantOk   bool
	}{
		{
			name:     "cores 0 is accepted",
			coresreq: 0,
			wantOk:   true,
		},
		{
			name:     "cores 50 is accepted",
			coresreq: 50,
			wantOk:   true,
		},
		{
			name:     "cores 100 is accepted",
			coresreq: 100,
			wantOk:   true,
		},
		{
			name:     "cores 101 is rejected",
			coresreq: 101,
			wantOk:   false,
		},
		{
			name:     "cores 150 is rejected and not converted to 100",
			coresreq: 150,
			wantOk:   false,
		},
		{
			name:     "cores 200 is rejected",
			coresreq: 200,
			wantOk:   false,
		},
		{
			name:     "negative cores -1 is rejected",
			coresreq: -1,
			wantOk:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := device.ContainerDeviceRequest{
				Nums:             1,
				Type:             MetaxSGPUDevice,
				Memreq:           1000,
				MemPercentagereq: 0,
				Coresreq:         tt.coresreq,
			}
			ok, _, _ := sdev.Fit(devices, req, pod, &device.NodeInfo{}, &device.PodDevices{})
			if ok != tt.wantOk {
				t.Errorf("Fit() ok = %v, want %v", ok, tt.wantOk)
			}
		})
	}

	t.Run("empty devices with invalid coresreq returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{
			Nums:             1,
			Type:             MetaxSGPUDevice,
			Memreq:           1000,
			MemPercentagereq: 0,
			Coresreq:         150,
		}
		ok, _, reason := sdev.Fit([]*device.DeviceUsage{}, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, ok, false)
		assert.Equal(t, reason, "core limit out of range")
	})

	t.Run("mismatched device type with invalid coresreq returns out of range", func(t *testing.T) {
		req := device.ContainerDeviceRequest{
			Nums:             1,
			Type:             MetaxSGPUDevice,
			Memreq:           1000,
			MemPercentagereq: 0,
			Coresreq:         -1,
		}
		mismatchDevs := []*device.DeviceUsage{
			{ID: "other-0", Type: "OtherType", Health: true},
		}
		ok, _, reason := sdev.Fit(mismatchDevs, req, pod, &device.NodeInfo{}, &device.PodDevices{})
		assert.Equal(t, ok, false)
		assert.Equal(t, reason, "core limit out of range")
	})
}

func Test_GenerateResourceRequests_CoresValidation(t *testing.T) {
	sdev := &MetaxSDevices{}
	for _, tt := range []struct {
		name    string
		cores   string
		wantOk  bool
		wantVal int64
	}{
		{name: "0 cores", cores: "0", wantOk: true, wantVal: 0},
		{name: "50 cores", cores: "50", wantOk: true, wantVal: 50},
		{name: "100 cores", cores: "100", wantOk: true, wantVal: 100},
		{name: "101 cores", cores: "101", wantOk: false},
		{name: "150 cores", cores: "150", wantOk: false},
		{name: "200 cores", cores: "200", wantOk: false},
		{name: "-1 cores", cores: "-1", wantOk: false},
		{name: "fractional 50m", cores: "50m", wantOk: false},
		{name: "fractional 99.1", cores: "99.1", wantOk: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctr := &corev1.Container{
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceName(MetaxResourceNameVCount): resource.MustParse("1"),
						corev1.ResourceName(MetaxResourceNameVCore):  resource.MustParse(tt.cores),
					},
				},
			}
			req, _ := sdev.GenerateResourceRequests(ctr)
			if tt.wantOk {
				assert.Equal(t, req.Nums, int64(1))
				assert.Equal(t, req.Coresreq, tt.wantVal)
			} else {
				assert.Equal(t, req.Nums, int64(0))
			}
		})
	}
}

func TestMetaxSDevices_PatchAnnotations(t *testing.T) {
	newSDev := func() *MetaxSDevices {
		return InitMetaxSDevice(MetaxConfig{
			ResourceVCountName:  "metax-tech.com/sgpu",
			ResourceVCoreName:   "metax-tech.com/vcore",
			ResourceVMemoryName: "metax-tech.com/vmemory",
		})
	}

	t.Run("no metax sgpu entry leaves annotations unchanged", func(t *testing.T) {
		sdev := newSDev()
		annos := map[string]string{"existing": "val"}
		got := sdev.PatchAnnotations(&corev1.Pod{}, &annos, device.PodDevices{})
		assert.DeepEqual(t, got, map[string]string{"existing": "val"})
	})

	t.Run("empty metax sgpu device slice leaves annotations unchanged", func(t *testing.T) {
		sdev := newSDev()
		annos := map[string]string{"existing": "val"}
		pd := device.PodDevices{MetaxSGPUDevice: device.PodSingleDevice{}}
		got := sdev.PatchAnnotations(&corev1.Pod{}, &annos, pd)
		assert.DeepEqual(t, got, map[string]string{"existing": "val"})
	})

	t.Run("non-online pod patches annotations and records qos in jqCache", func(t *testing.T) {
		sdev := newSDev()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					MetaxSGPUQosPolicy: FixedShare,
				},
			},
		}
		devlist := device.PodSingleDevice{
			{
				{
					Idx:       0,
					UUID:      "GPU-0",
					Type:      MetaxSGPUDevice,
					Usedmem:   2048,
					Usedcores: 50,
					CustomInfo: map[string]any{
						"QosPolicy": "",
					},
				},
			},
		}
		annos := map[string]string{}
		got := sdev.PatchAnnotations(pod, &annos, device.PodDevices{MetaxSGPUDevice: devlist})

		wantEncoded := device.EncodePodSingleDevice(devlist)
		assert.Equal(t, got[device.InRequestDevices[MetaxSGPUDevice]], wantEncoded)
		assert.Equal(t, got[device.SupportDevices[MetaxSGPUDevice]], wantEncoded)

		wantMetaxBytes, err := json.Marshal(convertHAMIPodDeviceToMetaxPodDevice(devlist))
		assert.NilError(t, err)
		assert.Equal(t, got[MetaxAllocatedSDevices], string(wantMetaxBytes))

		predTime, err := strconv.ParseInt(got[MetaxPredicateTime], 10, 64)
		assert.NilError(t, err)
		assert.Assert(t, predTime > 0)

		qos, ok := sdev.jqCache.Get("GPU-0")
		assert.Equal(t, ok, true)
		assert.Equal(t, qos, FixedShare)
	})

	t.Run("non-online exclusive pod records empty qos in jqCache", func(t *testing.T) {
		sdev := newSDev()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					MetaxSGPUQosPolicy: FixedShare,
				},
			},
		}
		devlist := device.PodSingleDevice{
			{
				{
					Idx:       1,
					UUID:      "GPU-1",
					Type:      MetaxSGPUDevice,
					Usedmem:   4096,
					Usedcores: 100,
					CustomInfo: map[string]any{
						"QosPolicy": BestEffort,
					},
				},
			},
		}
		annos := map[string]string{}
		got := sdev.PatchAnnotations(pod, &annos, device.PodDevices{MetaxSGPUDevice: devlist})

		assert.Equal(t, got[device.InRequestDevices[MetaxSGPUDevice]], device.EncodePodSingleDevice(devlist))
		qos, ok := sdev.jqCache.Get("GPU-1")
		assert.Equal(t, ok, true)
		assert.Equal(t, qos, "")
	})

	t.Run("online pod patches annotations without updating jqCache", func(t *testing.T) {
		sdev := newSDev()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					MetaxSGPUAppClass:  Online,
					MetaxSGPUQosPolicy: FixedShare,
				},
			},
		}
		devlist := device.PodSingleDevice{
			{
				{
					Idx:       2,
					UUID:      "GPU-2",
					Type:      MetaxSGPUDevice,
					Usedmem:   2048,
					Usedcores: 50,
					CustomInfo: map[string]any{
						"QosPolicy": "",
					},
				},
			},
		}
		annos := map[string]string{}
		got := sdev.PatchAnnotations(pod, &annos, device.PodDevices{MetaxSGPUDevice: devlist})

		assert.Equal(t, got[device.InRequestDevices[MetaxSGPUDevice]], device.EncodePodSingleDevice(devlist))
		_, ok := sdev.jqCache.Get("GPU-2")
		assert.Equal(t, ok, false)
	})
}

func TestMetaxSDevicesCheckHealth(t *testing.T) {
	MetaxResourceNameVCount = "metax-tech.com/sgpu"
	dev := &MetaxSDevices{}
	oneCard := `[{"uuid": "GPU-123", "totalDevCount": 16, "totalCompute": 100, "totalVRam": 32768, "healthy": true}]`
	twoCards := `[{"uuid": "GPU-123", "totalDevCount": 16, "totalCompute": 100, "totalVRam": 32768, "healthy": true},` +
		`{"uuid": "GPU-456", "totalDevCount": 16, "totalCompute": 100, "totalVRam": 32768, "healthy": true}]`
	node := func(name, anno string, allocatable int64) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}},
			Status: corev1.NodeStatus{
				Capacity:    corev1.ResourceList{"metax-tech.com/sgpu": *resource.NewQuantity(16, resource.DecimalSI)},
				Allocatable: corev1.ResourceList{"metax-tech.com/sgpu": *resource.NewQuantity(allocatable, resource.DecimalSI)},
			},
		}
		if anno != "" {
			n.Annotations[MetaxSDeviceAnno] = anno
		}
		return n
	}

	// The registration state is global, so -count=N must start clean.
	reset := func() {
		for _, name := range []string{"sgpu-health-noanno", "sgpu-health-gone", "sgpu-health-up"} {
			device.ForgetRegisteredDevices(MetaxSGPUDevice, name)
		}
	}
	reset()
	t.Cleanup(reset)

	healthy, needUpdate := dev.CheckHealth(MetaxSGPUDevice, nil)
	assert.Assert(t, !healthy && !needUpdate, "a nil node is not healthy")

	healthy, needUpdate = dev.CheckHealth(MetaxSGPUDevice, node("sgpu-health-noanno", "", 16))
	assert.Assert(t, !healthy && !needUpdate, "a node without the device annotation is not healthy")

	// The annotation stays after the device plugin stops; kubelet sets the
	// count in Allocatable to 0.
	healthy, needUpdate = dev.CheckHealth(MetaxSGPUDevice, node("sgpu-health-gone", oneCard, 0))
	assert.Assert(t, !healthy && !needUpdate, "a node with 0 allocatable sGPUs is not healthy")

	healthy, needUpdate = dev.CheckHealth(MetaxSGPUDevice, node("sgpu-health-up", oneCard, 16))
	assert.Assert(t, healthy && needUpdate, "the first healthy check reads the devices")
	healthy, needUpdate = dev.CheckHealth(MetaxSGPUDevice, node("sgpu-health-up", oneCard, 16))
	assert.Assert(t, healthy && !needUpdate, "an unchanged node is not read again")
	healthy, needUpdate = dev.CheckHealth(MetaxSGPUDevice, node("sgpu-health-up", twoCards, 32))
	assert.Assert(t, healthy && needUpdate, "a changed annotation is read again")

	healthy, needUpdate = dev.CheckHealth(MetaxSGPUDevice, node("sgpu-health-up", twoCards, 0))
	assert.Assert(t, !healthy && !needUpdate, "losing all sGPUs makes the node unhealthy")
	healthy, needUpdate = dev.CheckHealth(MetaxSGPUDevice, node("sgpu-health-up", twoCards, 32))
	assert.Assert(t, healthy && needUpdate, "recovered sGPUs are read again")
}

func TestMetaxSDevices_GetNodeDevices(t *testing.T) {
	newSDev := func() *MetaxSDevices {
		return InitMetaxSDevice(MetaxConfig{
			ResourceVCountName:  "metax-tech.com/sgpu",
			ResourceVCoreName:   "metax-tech.com/vcore",
			ResourceVMemoryName: "metax-tech.com/vmemory",
		})
	}

	t.Run("missing annotation returns error", func(t *testing.T) {
		sdev := newSDev()
		got, err := sdev.GetNodeDevices(corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-no-anno"}})
		assert.ErrorContains(t, err, "annos not found")
		assert.Equal(t, len(got), 0)
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		sdev := newSDev()
		node := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-bad-json",
				Annotations: map[string]string{MetaxSDeviceAnno: "not-json"},
			},
		}
		got, err := sdev.GetNodeDevices(node)
		assert.Assert(t, err != nil)
		assert.Equal(t, len(got), 0)
	})

	t.Run("empty device list returns error", func(t *testing.T) {
		sdev := newSDev()
		node := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-empty",
				Annotations: map[string]string{MetaxSDeviceAnno: "[]"},
			},
		}
		got, err := sdev.GetNodeDevices(node)
		assert.ErrorContains(t, err, "no sdevice found on node")
		assert.Equal(t, len(got), 0)
	})

	t.Run("valid annotation returns devices and syncs jqCache", func(t *testing.T) {
		sdev := newSDev()
		sdev.jqCache.Add("GPU-0", FixedShare)

		raw := `[{"uuid":"GPU-0","totalDevCount":16,"totalCompute":100,"totalVRam":32768,"numa":1,"healthy":true,"qosPolicy":"fixed-share"}]`
		node := corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-ok",
				Annotations: map[string]string{MetaxSDeviceAnno: raw},
			},
		}
		got, err := sdev.GetNodeDevices(node)
		assert.NilError(t, err)
		assert.Equal(t, len(got), 1)
		assert.Equal(t, got[0].ID, "GPU-0")
		assert.Equal(t, got[0].Count, int64(16))
		assert.Equal(t, got[0].Devcore, int64(100))
		assert.Equal(t, got[0].Devmem, int64(32768))
		assert.Equal(t, got[0].Numa, 1)
		assert.Equal(t, got[0].Health, true)

		_, cached := sdev.jqCache.Get("GPU-0")
		assert.Equal(t, cached, false)
	})
}

func TestMetaxSDevices_LockAndReleaseNodeLock(t *testing.T) {
	prevClient := client.KubeClient
	t.Cleanup(func() { client.KubeClient = prevClient })

	sdev := InitMetaxSDevice(MetaxConfig{
		ResourceVCountName:  "metax-tech.com/sgpu",
		ResourceVCoreName:   "metax-tech.com/vcore",
		ResourceVMemoryName: "metax-tech.com/vmemory",
	})

	podWithoutDevice := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "plain-pod", Namespace: "default"},
	}
	podWithDevice := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "sgpu-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"metax-tech.com/sgpu": resource.MustParse("1"),
						},
					},
				},
			},
		},
	}

	t.Run("pod without device skips lock and release", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "metax-node-skip",
				Annotations: map[string]string{},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, sdev.LockNode(node, podWithoutDevice))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked := got.Annotations[MetaxNodeLock]
		assert.Equal(t, locked, false)

		got.Annotations = map[string]string{MetaxNodeLock: "ts,default,plain-pod"}
		_, err = client.KubeClient.CoreV1().Nodes().Update(context.Background(), got, metav1.UpdateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, sdev.ReleaseNodeLock(got, podWithoutDevice))
		got, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked = got.Annotations[MetaxNodeLock]
		assert.Equal(t, locked, true)
	})

	t.Run("pod with device acquires and releases node lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "metax-node-lock",
				Annotations: map[string]string{},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		assert.NilError(t, sdev.LockNode(node, podWithDevice))
		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked := got.Annotations[MetaxNodeLock]
		assert.Equal(t, locked, true)

		assert.NilError(t, sdev.ReleaseNodeLock(got, podWithDevice))
		got, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		_, locked = got.Annotations[MetaxNodeLock]
		assert.Equal(t, locked, false)
	})

	t.Run("another pod owns the lock", func(t *testing.T) {
		client.KubeClient = fake.NewClientset()
		otherLock := time.Now().Format(time.RFC3339) + ",default,other-pod"
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "metax-node-other-owner",
				Annotations: map[string]string{MetaxNodeLock: otherLock},
			},
		}
		_, err := client.KubeClient.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{})
		assert.NilError(t, err)

		otherPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "other-pod", Namespace: "default"},
			Spec:       corev1.PodSpec{NodeName: node.Name},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		}
		_, err = client.KubeClient.CoreV1().Pods("default").Create(context.Background(), otherPod, metav1.CreateOptions{})
		assert.NilError(t, err)

		err = sdev.LockNode(node, podWithDevice)
		assert.Assert(t, err != nil)

		got, err := client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, got.Annotations[MetaxNodeLock], otherLock)

		assert.NilError(t, sdev.ReleaseNodeLock(got, podWithDevice))
		got, err = client.KubeClient.CoreV1().Nodes().Get(context.Background(), node.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, got.Annotations[MetaxNodeLock], otherLock)
	})
}

func TestAppClassIgnoresZeroSGPUSidecar(t *testing.T) {
	oldCount := MetaxResourceNameVCount
	t.Cleanup(func() { MetaxResourceNameVCount = oldCount })
	MetaxResourceNameVCount = "metax-tech.com/sgpu"
	dev := &MetaxSDevices{}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{MetaxSGPUAppClass: Online}}}
	for name, count := range map[string]string{"worker": "1", "metrics": "0"} {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
			Name: name, Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"metax-tech.com/sgpu": resource.MustParse(count)},
			},
		})
	}
	var total int64
	for i := range pod.Spec.Containers {
		ctr := &pod.Spec.Containers[i]
		found, err := dev.MutateAdmission(ctr, pod)
		assert.NilError(t, err)
		assert.Assert(t, found)
		req, err := dev.GenerateResourceRequests(ctr)
		assert.NilError(t, err)
		total += req.Nums
	}
	assert.Equal(t, total, int64(1))
}

func TestGenerateResourceRequestsFallbackToRequests(t *testing.T) {
	oldCount, oldMem, oldCore := MetaxResourceNameVCount, MetaxResourceNameVMemory, MetaxResourceNameVCore
	t.Cleanup(func() {
		MetaxResourceNameVCount = oldCount
		MetaxResourceNameVMemory = oldMem
		MetaxResourceNameVCore = oldCore
	})
	MetaxResourceNameVCount = "metax-tech.com/vcount"
	MetaxResourceNameVMemory = "metax-tech.com/vmemory"
	MetaxResourceNameVCore = "metax-tech.com/vcore"

	dev := &MetaxSDevices{}
	tests := []struct {
		name           string
		limits         corev1.ResourceList
		requests       corev1.ResourceList
		wantNums       int64
		wantMem        int64
		wantMemPercent int64
		wantCore       int64
	}{
		{
			name: "count, memory, and core in requests only",
			requests: corev1.ResourceList{
				"metax-tech.com/vcount":  resource.MustParse("1"),
				"metax-tech.com/vmemory": resource.MustParse("2Gi"),
				"metax-tech.com/vcore":   resource.MustParse("40"),
			},
			wantNums:       1,
			wantMem:        2048,
			wantMemPercent: 0,
			wantCore:       40,
		},
		{
			name: "count in limits and memory in requests",
			limits: corev1.ResourceList{
				"metax-tech.com/vcount": resource.MustParse("1"),
			},
			requests: corev1.ResourceList{
				"metax-tech.com/vmemory": resource.MustParse("4Gi"),
			},
			wantNums:       1,
			wantMem:        4096,
			wantMemPercent: 0,
			wantCore:       100,
		},
		{
			name: "limits take precedence over requests",
			limits: corev1.ResourceList{
				"metax-tech.com/vcount":  resource.MustParse("2"),
				"metax-tech.com/vmemory": resource.MustParse("1Gi"),
				"metax-tech.com/vcore":   resource.MustParse("30"),
			},
			requests: corev1.ResourceList{
				"metax-tech.com/vcount":  resource.MustParse("1"),
				"metax-tech.com/vmemory": resource.MustParse("8Gi"),
				"metax-tech.com/vcore":   resource.MustParse("80"),
			},
			wantNums:       2,
			wantMem:        1024,
			wantMemPercent: 0,
			wantCore:       30,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctr := &corev1.Container{
				Name: "ctr",
				Resources: corev1.ResourceRequirements{
					Limits:   tt.limits,
					Requests: tt.requests,
				},
			}
			got, err := dev.GenerateResourceRequests(ctr)
			assert.NilError(t, err)
			assert.Equal(t, got.Nums, tt.wantNums)
			assert.Equal(t, got.Memreq, tt.wantMem)
			assert.Equal(t, got.MemPercentagereq, tt.wantMemPercent)
			assert.Equal(t, got.Coresreq, tt.wantCore)
		})
	}
}
