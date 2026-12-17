/*
Copyright The Volcano Authors.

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

package controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// runnerStub records that the leader's fn was started and blocks until its
// context is cancelled.
func runnerStub(started *atomic.Int32) func(ctx context.Context) {
	return func(ctx context.Context) {
		started.Add(1)
		<-ctx.Done()
	}
}

// TestRunWithLeaderElection verifies only one replica's fn runs at a time and
// the standby takes over after the leader releases the lease.
func TestRunWithLeaderElection(t *testing.T) {
	kubeClient := kubefake.NewSimpleClientset()

	var leader1Started, leader2Started atomic.Int32
	stop1 := make(chan struct{})
	go RunWithLeaderElection(kubeClient, "test-lease", runnerStub(&leader1Started), stop1)

	require.Eventually(t, func() bool { return leader1Started.Load() == 1 },
		5*time.Second, 50*time.Millisecond, "the first replica must acquire the lease and run")
	lease, err := kubeClient.CoordinationV1().Leases("default").Get(
		context.Background(), "test-lease", metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, lease.Spec.HolderIdentity)

	// A second replica joins: with the lease held, it must stay standby.
	stop2 := make(chan struct{})
	go RunWithLeaderElection(kubeClient, "test-lease", runnerStub(&leader2Started), stop2)
	time.Sleep(500 * time.Millisecond) // well below the lease duration
	assert.Zero(t, leader2Started.Load(), "the standby must not run while the lease is held")

	// The leader shuts down and releases the lease; the standby takes over.
	close(stop1)
	require.Eventually(t, func() bool { return leader2Started.Load() == 1 },
		15*time.Second, 100*time.Millisecond, "the standby must take over after the leader releases")
	close(stop2)
}
