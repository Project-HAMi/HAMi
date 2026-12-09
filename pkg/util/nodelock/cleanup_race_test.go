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

package nodelock

import "testing"

// A node deletion must not split operations already using a lock and operations
// arriving for a newly recreated node into separate critical sections.
func TestCleanupRetainsInUseNodeLock(t *testing.T) {
	manager := newNodeLockManager()
	first := manager.getLock("node")
	defer manager.putLock("node")
	first.Lock()
	defer first.Unlock()
	manager.deleteLock("node")
	second := manager.getLock("node")
	defer manager.putLock("node")
	if first != second {
		t.Fatal("node cleanup replaced a mutex still held by an operation")
	}
}

func TestCleanupWaitsForAllLockReferences(t *testing.T) {
	manager := newNodeLockManager()
	first := manager.getLock("node")
	waiting := manager.getLock("node") // A waiter has obtained the lock pointer.
	manager.deleteLock("node")
	manager.putLock("node")
	if manager.locks["node"] != first || waiting != first {
		t.Fatal("cleanup removed the lock while an operation was still waiting")
	}
	manager.putLock("node")
	if _, exists := manager.locks["node"]; exists {
		t.Fatal("retired lock was not removed after its last user finished")
	}
	fresh := manager.getLock("node")
	if fresh == first {
		t.Fatal("a recreated node must receive a new lock after cleanup")
	}
	manager.putLock("node")
	manager.deleteLock("node")
}
