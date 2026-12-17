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
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8suuid "k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kube"
)

const (
	// RouterLeaderLeaseName is the Lease router replicas compete for to elect
	// their single writer for cluster-visible state, shared by all router
	// components that need one authority.
	RouterLeaderLeaseName = "kthena-router-leader"

	// Leader election timings: lose leadership quickly so a surviving replica
	// resumes status reporting within a few seconds.
	leaderLeaseDuration = 15 * time.Second
	leaderRenewDeadline = 10 * time.Second
	leaderRetryPeriod   = 2 * time.Second
)

// leaderElectionNamespace picks the namespace the lease lives in: the
// service account's namespace in-cluster, POD_NAMESPACE or "default" for
// out-of-cluster runs.
func leaderElectionNamespace() string {
	namespace, err := kube.GetInClusterNamespace()
	if err == nil {
		return namespace
	}
	if namespace = os.Getenv("POD_NAMESPACE"); namespace == "" {
		namespace = "default"
	}
	return namespace
}

// RunWithLeaderElection runs fn only while this replica holds the named
// Lease. fn's ctx is cancelled when leadership is lost, and fn is invoked
// again if the lease is re-acquired. Blocks until stop is closed.
func RunWithLeaderElection(kubeClient kubernetes.Interface, leaseName string, fn func(ctx context.Context), stop <-chan struct{}) {
	namespace := leaderElectionNamespace()
	// Leader id, should be unique.
	id, err := os.Hostname()
	if err != nil {
		id = string(k8suuid.NewUUID())
	}
	id = id + "_" + string(k8suuid.NewUUID())

	lock := &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{Name: leaseName, Namespace: namespace},
		Client:    kubeClient.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: id,
		},
	}

	// client-go's elector takes a context, the repo's convention is a stop
	// channel: translate, then the ctx doubles as the "process still alive"
	// probe for the loop below.
	ctx := wait.ContextForChannel(stop)

	// client-go's elector returns once leadership is lost, so the election
	// loop lives here: re-enter it until the process stops.
	for {
		elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
			Lock:            lock,
			ReleaseOnCancel: true,
			LeaseDuration:   leaderLeaseDuration,
			RenewDeadline:   leaderRenewDeadline,
			RetryPeriod:     leaderRetryPeriod,
			Name:            leaseName,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(leadingCtx context.Context) {
					klog.V(2).Infof("acquired lease %s/%s, running as leader", namespace, leaseName)
					fn(leadingCtx)
				},
				OnStoppedLeading: func() {
					klog.V(2).Infof("lost lease %s/%s", namespace, leaseName)
				},
			},
		})
		if err != nil {
			klog.Errorf("failed to create leader elector for %s/%s: %v", namespace, leaseName, err)
			return
		}

		elector.Run(ctx)
		// Leadership was lost (e.g. a renew failure during an apiserver
		// blip): re-enter the election after a beat so the current holder
		// keeps the lease if it is alive.
		select {
		case <-ctx.Done():
			return
		case <-time.After(leaderRetryPeriod):
		}
	}
}
