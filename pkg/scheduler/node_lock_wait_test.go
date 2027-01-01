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
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"

	"github.com/Project-HAMi/HAMi/pkg/util"
	nodelockutil "github.com/Project-HAMi/HAMi/pkg/util/nodelock"
)

// While the cached node shows a lock, Bind does not ask the API again, but a
// cache that stays late must not fail it.
func Test_Bind_WaitsOnTheCachedLock(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "waiter", Namespace: "default", UID: types.UID("uid-waiter")}}
	mock := &bindLockMockDevice{lockErr: errContention, lockErrOnce: true}
	s, args, cleanup := setupBindLockRetryTest(t, 20*time.Second, pod, mock)
	defer cleanup()
	late := informers.NewSharedInformerFactory(s.kubeClient, 0).Core().V1().Nodes()
	require.NoError(t, late.Informer().GetIndexer().Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node1", Annotations: map[string]string{nodelockutil.NodeLockKey: "held"}}}))
	s.nodeLister = late.Lister()

	start := time.Now().Unix()
	done := make(chan string, 1)
	go func() {
		res, _ := s.Bind(args)
		done <- res.Error
	}()
	time.Sleep(time.Second)
	require.Equal(t, int32(1), mock.lockCalls.Load())
	require.Empty(t, <-done)
	require.Equal(t, int32(2), mock.lockCalls.Load())

	bound, err := s.kubeClient.CoreV1().Pods("default").Get(t.Context(), "waiter", metav1.GetOptions{})
	require.NoError(t, err)
	bindTime, err := strconv.ParseInt(bound.Annotations[util.BindTimeAnnotations], 10, 64)
	require.NoError(t, err)
	require.Greater(t, bindTime, start+2, "the bind time must not include the wait")
}
