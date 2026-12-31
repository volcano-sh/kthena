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

package batch

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

const (
	// defaultRunners is how many batches one router replica runs at once.
	defaultRunners = 2
	// defaultPoll is how long an idle runner waits before it looks at the queue again.
	defaultPoll = 3 * time.Second
	// releaseTimeout bounds handing a batch back, which runs on after shutdown starts.
	releaseTimeout = 5 * time.Second
	// defaultLeaseTTL is how long a batch waits for a replica that went silent.
	defaultLeaseTTL = 30 * time.Second
	// defaultTakeoverEvery is how often a replica looks for batches whose replica went silent.
	defaultTakeoverEvery = 30 * time.Second
)

// errLeaseOver means a run could not renew its lease for a whole lease length.
var errLeaseOver = errors.New("batch: the lease ran out before it could be renewed")

// worker claims queued batches for this replica and runs them while the storage is ready.
type worker struct {
	store         Store
	exec          *executor
	gate          *readiness
	holder        string
	runners       int
	poll          time.Duration
	leaseTTL      time.Duration
	takeoverEvery time.Duration
}

// run keeps the runners going until ctx ends and returns once every one has stopped.
func (w *worker) run(ctx context.Context) {
	var runners sync.WaitGroup
	runners.Add(1)
	go func() {
		defer runners.Done()
		w.takeOver(ctx)
	}()
	for i := 0; i < w.runners; i++ {
		runners.Add(1)
		go func() {
			defer runners.Done()
			w.loop(ctx)
		}()
	}
	runners.Wait()
}

// takeOver requeues, every takeoverEvery, the batches whose replica stopped renewing them.
func (w *worker) takeOver(ctx context.Context) {
	ticker := time.NewTicker(w.takeoverEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// A replica that could not run a batch leaves the takeover to the others.
		if !w.gate.ready.Load() {
			continue
		}
		taken, err := w.store.Takeover(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			klog.Errorf("batch: cannot look for batches to take over: %v", err)
		case taken > 0:
			klog.Infof("batch: %d batches whose replica went silent are back in the queue", taken)
		}
	}
}

// keepLease renews the lease of a running batch until ctx ends, and stops the run that lost it.
func (w *worker) keepLease(ctx context.Context, lease *Lease, stop context.CancelCauseFunc) {
	// Another replica may run the batch once the lease is over, so this run sends no more lines.
	over := time.AfterFunc(w.leaseTTL, func() { stop(errLeaseOver) })
	defer over.Stop()
	for {
		// The first renew comes at once, as a claim that was asked twice has less of its lease left.
		asked := time.Now()
		next := asked.Add(w.leaseTTL / 3)
		// A renew that hangs must not hold up the next one.
		call, cancel := context.WithTimeout(ctx, w.leaseTTL/3)
		err := w.store.Renew(call, lease, w.leaseTTL)
		cancel()
		switch {
		case err == nil:
			// Redis counted the new lease from some moment after asked.
			over.Reset(w.leaseTTL - time.Since(asked))
		case errors.Is(err, ErrNotOwner):
			stop(err)
			return
		case errors.Is(err, ErrStatusChanged):
			// The run ended the batch, and its lease went with it.
			return
		case ctx.Err() == nil:
			// Tried again soon, so the lease outlives an outage that ends before it does.
			next = time.Now().Add(w.leaseTTL / 30)
			klog.Warningf("batch: cannot renew the lease of %s: %v", lease.JobID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
	}
}

func (w *worker) loop(ctx context.Context) {
	fence := ""
	defer func() {
		if fence != "" {
			w.settleClaim(ctx, fence)
		}
	}()
	for ctx.Err() == nil {
		if !w.gate.ready.Load() {
			// The note that answers a retried claim expires, so a claim without an answer is settled now, not when the storage is back.
			if fence != "" && w.settleClaim(ctx, fence) {
				fence = ""
			}
			w.wait(ctx)
			continue
		}
		// A claim without an answer may have taken a batch, so the next try keeps its fence and gets that batch back.
		if fence == "" {
			fence = newFence()
		}
		lease, err := w.store.Claim(ctx, w.holder, fence, w.leaseTTL)
		if err != nil {
			if ctx.Err() == nil {
				klog.Errorf("batch: cannot claim a batch: %v", err)
			}
			w.wait(ctx)
			continue
		}
		fence = ""
		if lease == nil {
			w.wait(ctx)
			continue
		}
		if err := w.runOne(ctx, lease); err != nil {
			// A run that failed waits once, so an outage does not fail every queued batch in a tight loop.
			w.wait(ctx)
		}
	}
}

// settleClaim asks once more with the fence of a claim that got no answer, hands back the batch it took, and reports whether Redis answered.
func (w *worker) settleClaim(ctx context.Context, fence string) bool {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	lease, err := w.store.Claim(settle, w.holder, fence, w.leaseTTL)
	if err == nil && lease != nil {
		err = w.store.Release(settle, lease)
	}
	// A batch that another replica took over meanwhile needs no hand-back.
	if err != nil && !errors.Is(err, ErrNotOwner) {
		klog.Errorf("batch: cannot hand back the batch a claim without an answer may have taken: %v", err)
		return false
	}
	return true
}

// runOne runs one batch, and hands it back to the queue only on shutdown.
func (w *worker) runOne(ctx context.Context, lease *Lease) error {
	running, stop := context.WithCancelCause(ctx)
	// A shutdown ends the renewing only after the run, whose last checkpoint still needs the lease.
	keeping, end := context.WithCancel(context.WithoutCancel(ctx))
	kept := make(chan struct{})
	go func() {
		defer close(kept)
		w.keepLease(keeping, lease, func(lost error) {
			stop(lost)
			end()
		})
	}()
	err := w.exec.run(running, lease)
	stop(nil)
	end()
	<-kept
	if err == nil {
		return nil
	}
	// The first reason the run was stopped for, if the lease was it.
	lost := context.Cause(running)
	switch {
	case errors.Is(err, ErrNotOwner) || errors.Is(lost, ErrNotOwner):
		klog.V(2).Infof("batch: %s is no longer run here: %v", lease.JobID, err)
	case ctx.Err() != nil:
		klog.V(2).Infof("batch: %s stops for shutdown and goes back to the queue", lease.JobID)
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		if releaseErr := w.store.Release(release, lease); releaseErr != nil {
			klog.Errorf("batch: cannot hand %s back to the queue: %v", lease.JobID, releaseErr)
		}
	case errors.Is(lost, errLeaseOver):
		klog.Warningf("batch: %s stops: %v", lease.JobID, lost)
	default:
		// The takeover requeues it once its lease is over, so a short outage does not use up its attempts.
		klog.Errorf("batch: running %s failed, it runs again once its lease is over: %v", lease.JobID, err)
	}
	return err
}

// wait sleeps one poll interval with jitter, so replicas do not all look at the queue at once.
func (w *worker) wait(ctx context.Context) {
	timer := time.NewTimer(w.poll + rand.N(w.poll/2+1))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
