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

package auth

import (
	"context"
	"sync"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwk"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

const (
	defaultRefreshInterval = time.Hour * 24 * 7 // 7 days
	defaultRetryInterval   = 30 * time.Second
	maxRetryInterval       = 10 * time.Minute
	defaultRotationTimeout = 10 * time.Second
	defaultAttemptDelay    = time.Second
	maxRetryAttempts       = 3
)

// Jwks represents the JWKS data structure
type Jwks struct {
	Jwks      jwk.Set
	Audiences []string
	Issuer    string
	// Used to update jwks
	Uri         string
	ExpiredTime time.Duration
}

// JWKSRotator handles the rotation and caching of JWKS
type JWKSRotator struct {
	config          conf.AuthenticationConfig
	refreshInterval time.Duration
	stopCh          chan struct{}
	stopOnce        sync.Once
	cancel          context.CancelFunc
	loopWG          sync.WaitGroup
	mu              sync.RWMutex
	jwks            *Jwks
	// retryInterval is the wait before the next rotation after one fails. It
	// doubles after each further failure, up to maxRetryInterval.
	retryInterval time.Duration
	// rotationTimeout bounds one rotation, all fetch attempts included, so a
	// JWKS host that never answers cannot block router startup.
	rotationTimeout time.Duration
	// attemptDelay is the wait between fetch attempts within one rotation.
	attemptDelay time.Duration
	// fetch downloads the key set from the JWKS URI; tests replace it.
	fetch func(ctx context.Context, uri string) (jwk.Set, error)
}

// NewJWKSRotator creates a new JWKS rotator
func NewJWKSRotator(config conf.AuthenticationConfig) *JWKSRotator {
	return &JWKSRotator{
		config:          config,
		refreshInterval: defaultRefreshInterval,
		retryInterval:   defaultRetryInterval,
		rotationTimeout: defaultRotationTimeout,
		attemptDelay:    defaultAttemptDelay,
		stopCh:          make(chan struct{}),
		fetch:           fetchJWKS,
	}
}

// fetchJWKS downloads the key set from uri.
func fetchJWKS(ctx context.Context, uri string) (jwk.Set, error) {
	return jwk.Fetch(ctx, uri)
}

// Start begins the JWKS rotation process
func (jr *JWKSRotator) Start(ctx context.Context) {
	klog.V(4).Info("Starting JWKS rotator")
	ctx, jr.cancel = context.WithCancel(ctx)

	// Perform initial JWKS fetch
	rotated := jr.rotateJWKS(ctx)

	// Start the rotation goroutine
	jr.loopWG.Go(func() { jr.rotationLoop(ctx, rotated) })
}

// Stop stops the JWKS rotation process, cancels an in-flight JWKS fetch and
// waits for the rotation goroutine to exit
func (jr *JWKSRotator) Stop() {
	klog.V(4).Info("Stopping JWKS rotator")
	jr.stopOnce.Do(func() {
		close(jr.stopCh)
		if jr.cancel != nil {
			jr.cancel()
		}
	})
	jr.loopWG.Wait()
}

// GetJwks returns the current JWKS cache
func (jr *JWKSRotator) GetJwks() *Jwks {
	jr.mu.RLock()
	defer jr.mu.RUnlock()
	return jr.jwks
}

// rotationLoop rotates the JWKS every refreshInterval. After a failed rotation
// it retries sooner, see nextWait. rotated is the result of the initial rotation.
func (jr *JWKSRotator) rotationLoop(ctx context.Context, rotated bool) {
	wait, retry := jr.nextWait(rotated, jr.retryInterval)
	timer := time.NewTimer(wait)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			klog.V(4).Info("Context cancelled, stopping JWKS rotation")
			return
		case <-jr.stopCh:
			klog.V(4).Info("Stop signal received, stopping JWKS rotation")
			return
		case <-timer.C:
			wait, retry = jr.nextWait(jr.rotateJWKS(ctx), retry)
			timer.Reset(wait)
		}
	}
}

// nextWait returns how long to wait before the next rotation, and the retry
// interval to use if that rotation fails. After a success it waits for
// refreshInterval; after a failure it waits for retry and doubles it, up to
// maxRetryInterval.
func (jr *JWKSRotator) nextWait(rotated bool, retry time.Duration) (wait, nextRetry time.Duration) {
	if rotated {
		return jr.refreshInterval, jr.retryInterval
	}
	return retry, min(2*retry, maxRetryInterval)
}

// rotateJWKS performs the actual JWKS rotation and reports whether it succeeded.
// On failure the previous JWKS, if any, stays in use.
func (jr *JWKSRotator) rotateJWKS(ctx context.Context) bool {
	klog.V(4).Infof("Rotating JWKS from URI: %s", jr.config.JwksUri)

	newJwks, err := jr.rebuildJwks(ctx)
	if err != nil {
		klog.Errorf("Failed to rotate JWKS from %s: %v", jr.config.JwksUri, err)
		return false
	}
	jr.mu.Lock()
	jr.jwks = newJwks
	jr.mu.Unlock()
	klog.V(4).Info("JWKS rotation completed successfully")
	return true
}

// rebuildJwks creates a new Jwks instance by fetching from the configured URI.
// It makes up to maxRetryAttempts attempts, attemptDelay apart, all within
// rotationTimeout, and stops early once ctx is cancelled. On failure it returns
// the last fetch error.
func (jr *JWKSRotator) rebuildJwks(ctx context.Context) (*Jwks, error) {
	ctx, cancel := context.WithTimeout(ctx, jr.rotationTimeout)
	defer cancel()

	var keySet jwk.Set
	var err error
	for i := 0; i < maxRetryAttempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(jr.attemptDelay):
			}
		}
		keySet, err = jr.fetch(ctx, jr.config.JwksUri)
		if err == nil {
			return &Jwks{
				Jwks:      keySet,
				Audiences: jr.config.Audiences,
				Issuer:    jr.config.Issuer,
				Uri:       jr.config.JwksUri,
				// Default expiration time is set to 7 days
				ExpiredTime: time.Hour * 24 * 7, // Default to 7 days
			}, nil
		}
		klog.V(4).Infof("failed to fetch JWKS from %s: %v", jr.config.JwksUri, err)
	}

	return nil, err
}
