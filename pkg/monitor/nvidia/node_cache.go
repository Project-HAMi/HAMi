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

package nvidia

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// nodeWait keeps a scrape below the default timeout of the probes, which read
// /metrics too.
const nodeWait = 500 * time.Millisecond

// nodeRetry lets the lookups of one scrape share a failed read.
const nodeRetry = time.Second

// nodeCache holds the last node read by cachedNode.
type nodeCache struct {
	mutex  sync.Mutex
	node   *corev1.Node
	readAt time.Time
	err    error
	// reading is closed when the read in progress ends, nil without one.
	reading chan struct{}
	started time.Time
}

func (l *ContainerLister) fetchNode() (*corev1.Node, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	node, err := l.clientset.CoreV1().Nodes().Get(ctx, l.nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get node %s: %w", l.nodeName, err)
	}
	return node, nil
}

// cachedNode returns this node, read again when older than maxAge. Callers wait
// at most nodeWait for one read. Without its answer they get the last known
// node, if any, and an error.
func (l *ContainerLister) cachedNode(ctx context.Context, maxAge time.Duration) (*corev1.Node, error) {
	c := &l.node
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.node != nil && time.Since(c.readAt) < maxAge {
		return c.node, nil
	}
	if c.reading == nil && c.err != nil && time.Since(c.started) < nodeRetry {
		return c.node, c.err
	}
	if c.reading == nil {
		c.reading, c.started, c.err = make(chan struct{}), time.Now(), errors.New("reading the node takes too long")
		go func() {
			node, err := l.fetchNode()
			c.mutex.Lock()
			defer c.mutex.Unlock()
			if c.err = err; err == nil {
				c.node, c.readAt = node, time.Now()
			}
			close(c.reading)
			c.reading = nil
		}()
	}
	reading, wait := c.reading, nodeWait-time.Since(c.started)
	c.mutex.Unlock()
	select {
	case <-reading:
	case <-time.After(wait):
	case <-ctx.Done():
	}
	c.mutex.Lock()
	return c.node, c.err
}
