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

package app

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/batch"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/router"
	"github.com/volcano-sh/kthena/pkg/kthena-router/utils"
)

const (
	// batchShutdownWait bounds how long the router waits for the batch worker; the chart's grace period leaves room for it.
	batchShutdownWait       = 15 * time.Second
	defaultBatchStoragePath = "/var/lib/kthena/batch"
	// batchFileExpiration is the proposal's default lifetime of a file uploaded without expires_after.
	batchFileExpiration = 30 * 24 * time.Hour
)

// batchOptions is read from the environment, which the chart sets from kthenaRouter.batch.
type batchOptions struct {
	enabled     bool
	storagePath string
	// maxFileBytes is 0 when unset, which leaves the limit to the batch package.
	maxFileBytes int64
	// leaseTTL is 0 when unset, which leaves the lease length to the batch package.
	leaseTTL time.Duration
	// maxAttempts is 0 when unset, which leaves the attempt limit to the batch package.
	maxAttempts int
}

func batchOptionsFromEnv() batchOptions {
	options := batchOptions{storagePath: defaultBatchStoragePath}
	if value := os.Getenv("BATCH_ENABLED"); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			klog.Warningf("Invalid BATCH_ENABLED %q, the batch API stays off", value)
		}
		options.enabled = enabled
	}
	if value := os.Getenv("BATCH_STORAGE_PATH"); value != "" {
		options.storagePath = value
	}
	if value := os.Getenv("BATCH_MAX_FILE_BYTES"); value != "" {
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil || limit <= 0 {
			klog.Warningf("Invalid BATCH_MAX_FILE_BYTES %q, using the default", value)
		} else {
			options.maxFileBytes = limit
		}
	}
	if value := os.Getenv("BATCH_LEASE_TTL"); value != "" {
		ttl, err := time.ParseDuration(value)
		// A shorter lease would be over after one slow answer from Redis.
		if err != nil || ttl < time.Second {
			klog.Warningf("Invalid BATCH_LEASE_TTL %q, using the default", value)
		} else {
			options.leaseTTL = ttl
		}
	}
	if value := os.Getenv("BATCH_MAX_ATTEMPTS"); value != "" {
		attempts, err := strconv.Atoi(value)
		if err != nil || attempts < 1 {
			klog.Warningf("Invalid BATCH_MAX_ATTEMPTS %q, using the default", value)
		} else {
			options.maxAttempts = attempts
		}
	}
	return options
}

// startBatch makes the router serve the batch API and run batches when BATCH_ENABLED is set; the channel closes once both stop.
func (s *Server) startBatch(ctx context.Context, r *router.Router) <-chan struct{} {
	options := batchOptionsFromEnv()
	if !options.enabled {
		return nil
	}
	// startRouter sets release mode only after this, and gin logs a warning and every route of an engine built in debug mode.
	gin.SetMode(gin.ReleaseMode)
	store := batch.NewRedisStore(newBatchRedis(), "")
	service := batch.NewService(store, batch.NewFSStore(options.storagePath), batch.Config{
		MaxFileBytes:   options.maxFileBytes,
		FileExpiration: batchFileExpiration,
		GatewayAPI:     s.EnableGatewayAPI,
		Dispatcher:     batch.NewHandlerDispatcher(newBatchPipeline(r)),
		Holder:         os.Getenv("POD_NAME"),
		LeaseTTL:       options.leaseTTL,
		MaxAttempts:    options.maxAttempts,
	})
	// The worker's lines read the extension through HandlerFunc, so it is in place before the worker starts.
	r.SetAPIExtension(service)
	// The storage check runs in the background: requests answer 503 and no batch runs until it passes, and the listeners never wait for it.
	done := service.Start(ctx)
	klog.Infof("Batch API enabled, files under %s", options.storagePath)
	return done
}

// newBatchRedis is the batch API's own Redis client.
func newBatchRedis() *redis.Client {
	client := utils.NewRedisClient()
	options := *client.Options()
	_ = client.Close()
	// Without this, go-redis waits for an answer past the time limit of a call.
	options.ContextTimeoutEnabled = true
	return redis.NewClient(&options)
}

// newBatchPipeline is the chain a batch line takes, as a listener's but with the batch identity in place of authentication; no port serves it.
func newBatchPipeline(r *router.Router) http.Handler {
	engine := gin.New()
	engine.Use(gin.Recovery())
	engine.Use(batchIdentity())
	engine.Use(AccessLogMiddleware(r))
	engine.Any("/*path", r.HandlerFunc())
	return engine.Handler()
}

// batchIdentity sets the user ID that authentication would set, from the identity only the worker can put in the Go context.
func batchIdentity() gin.HandlerFunc {
	return func(c *gin.Context) {
		identity, ok := batch.IdentityFromContext(c.Request.Context())
		if !ok {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "only batch lines may use this pipeline"})
			return
		}
		if identity.Subject != "" {
			c.Set(common.UserIdKey, identity.Subject)
		}
		c.Next()
	}
}

// waitForBatch gives the batch worker a bounded time to hand its batches back after the listeners have drained.
func waitForBatch(done <-chan struct{}, limit time.Duration) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(limit):
		klog.Warningf("The batch worker did not stop within %v; a batch it was still running is taken over once its lease is over", limit)
	}
}
