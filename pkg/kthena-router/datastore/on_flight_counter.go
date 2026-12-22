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

package datastore

import (
	"context"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/klog/v2"
)

const (
	// onFlightRoutersKey is the Redis sorted set of the IDs of the routers
	// that publish on-flight counts, scored by the Unix time in milliseconds
	// of their last publish.
	onFlightRoutersKey = "kthena:{on-flight}:routers"
	// onFlightRouterKeyPrefix prefixes the Redis hash in which one router
	// publishes its on-flight counts, one field per pod. The keys share the
	// hash tag {on-flight} with onFlightRoutersKey, so that a publish, which
	// writes both in one transaction, stays within one Redis Cluster slot.
	onFlightRouterKeyPrefix = "kthena:{on-flight}:router:"
	// onFlightTTL is how long the counts a router published stay in Redis
	// after its last publish. It bounds how long the counts of a router that
	// died keep being counted by the others.
	onFlightTTL = 3 * time.Second
	// onFlightPublishInterval is how often a router publishes its counts, which
	// also refreshes their expiry, and reads the other routers' counts.
	onFlightPublishInterval = 100 * time.Millisecond
	// onFlightRouterIdleTimeout is how long after its last publish a router's
	// ID is removed from onFlightRoutersKey. The counts of a router stop being
	// counted when its hash expires, after onFlightTTL; the ID only tells the
	// others which hashes to read, so it may stay longer. The margin keeps
	// clock skew between router hosts from removing the ID of a live router.
	onFlightRouterIdleTimeout = time.Minute
	// onFlightRedisTimeout bounds each Redis call of the on-flight counter.
	onFlightRedisTimeout = 100 * time.Millisecond
)

// OnFlightCounter shares the in-flight request counts of this router replica
// with the other replicas. Each replica writes only its own counts, and they
// expire once it stops refreshing them, so a replica that crashes or loses its
// connection to Redis does not leave its counts behind.
type OnFlightCounter interface {
	// Publish replaces the counts this router published with counts and
	// refreshes their expiry. A pod missing from counts has no request of this
	// router in flight.
	Publish(ctx context.Context, counts map[OnFlightPod]int64) error
	// FetchOthers returns, for each of pods, the sum of the counts that the
	// other live routers published. Pods without such counts are left out.
	FetchOthers(ctx context.Context, pods []OnFlightPod) (map[OnFlightPod]int64, error)
	// Withdraw removes the counts this router published. Publish does nothing
	// once Withdraw has been called.
	Withdraw(ctx context.Context) error
}

// OnFlightPod identifies a pod by name and UID, so that a pod recreated under
// the same name does not take over the requests of the one it replaced.
type OnFlightPod struct {
	Name types.NamespacedName
	UID  types.UID
}

func OnFlightPodOf(pod *corev1.Pod) OnFlightPod {
	return OnFlightPod{Name: types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, UID: pod.UID}
}

func podOnFlightField(pod OnFlightPod) string {
	return pod.Name.Namespace + "/" + pod.Name.Name + "/" + string(pod.UID)
}

func onFlightRouterKey(routerID string) string {
	return onFlightRouterKeyPrefix + routerID
}

// newOnFlightRouterID returns an ID unique to this router process. The host
// name, which is the pod name in Kubernetes, keeps it readable, and the random
// part keeps a restarted container from taking over the counts of the one it
// replaced.
func newOnFlightRouterID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "kthena-router"
	}
	return host + "/" + string(uuid.NewUUID())
}

// RedisOnFlightCounter publishes the counts of this router in its own Redis
// hash, kthena:{on-flight}:router:{routerID}, with an expiry, and lists the
// router's ID in the sorted set kthena:{on-flight}:routers, where the other
// routers find it.
type RedisOnFlightCounter struct {
	client   *redis.Client
	routerID string
	key      string
	ttl      time.Duration
	now      func() time.Time

	// mu orders Publish and Withdraw, so that no Publish writes the counts
	// again after Withdraw removed them.
	mu        sync.Mutex
	withdrawn bool
}

// NewRedisOnFlightCounter creates a Redis-backed on-flight counter with an ID
// unique to this router process.
func NewRedisOnFlightCounter(client *redis.Client) *RedisOnFlightCounter {
	return newRedisOnFlightCounter(client, newOnFlightRouterID(), onFlightTTL)
}

func newRedisOnFlightCounter(client *redis.Client, routerID string, ttl time.Duration) *RedisOnFlightCounter {
	return &RedisOnFlightCounter{
		client:   client,
		routerID: routerID,
		key:      onFlightRouterKey(routerID),
		ttl:      ttl,
		now:      time.Now,
	}
}

// Publish writes counts in one transaction, so that the other routers never
// read a partly written hash. Each publish lists the router's ID again, so a
// live router whose ID was removed, for example after its clock jumped, is
// found again.
func (r *RedisOnFlightCounter) Publish(ctx context.Context, counts map[OnFlightPod]int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.withdrawn {
		return nil
	}
	if len(counts) == 0 {
		return r.remove(ctx)
	}
	fields := make(map[string]any, len(counts))
	for pod, count := range counts {
		fields[podOnFlightField(pod)] = count
	}
	_, err := r.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		// Delete first, so that pods whose requests all finished drop out.
		pipe.Del(ctx, r.key)
		pipe.HSet(ctx, r.key, fields)
		pipe.PExpire(ctx, r.key, r.ttl)
		pipe.ZAdd(ctx, onFlightRoutersKey, redis.Z{Score: float64(r.now().UnixMilli()), Member: r.routerID})
		r.removeIdleRouters(ctx, pipe)
		return nil
	})
	return err
}

// Withdraw removes the counts of this router, for a router that shuts down
// after its requests finished, so that the others need not wait for them to
// expire.
func (r *RedisOnFlightCounter) Withdraw(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.withdrawn = true
	return r.remove(ctx)
}

func (r *RedisOnFlightCounter) remove(ctx context.Context) error {
	_, err := r.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Del(ctx, r.key)
		pipe.ZRem(ctx, onFlightRoutersKey, r.routerID)
		return nil
	})
	return err
}

// removeIdleRouters removes the IDs of the routers that have not published for
// onFlightRouterIdleTimeout.
func (r *RedisOnFlightCounter) removeIdleRouters(ctx context.Context, pipe redis.Pipeliner) {
	idleBefore := r.now().Add(-onFlightRouterIdleTimeout).UnixMilli()
	pipe.ZRemRangeByScore(ctx, onFlightRoutersKey, "-inf", "("+strconv.FormatInt(idleBefore, 10))
}

// FetchOthers skips the counts of this router, which the caller counts itself.
// It reads only the fields of pods, in two round trips: one for the IDs of
// the routers, and one, pipelined, for their hashes. It removes the IDs of the
// routers that have not published for onFlightRouterIdleTimeout, but never an
// ID only because its hash is missing: the hash of a live router can be
// missing for a moment, and a missing hash counts as zero anyway.
func (r *RedisOnFlightCounter) FetchOthers(ctx context.Context, pods []OnFlightPod) (map[OnFlightPod]int64, error) {
	if len(pods) == 0 {
		return nil, nil
	}
	var idsCmd *redis.StringSliceCmd
	if _, err := r.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		r.removeIdleRouters(ctx, pipe)
		idsCmd = pipe.ZRange(ctx, onFlightRoutersKey, 0, -1)
		return nil
	}); err != nil {
		return nil, err
	}
	others := make([]string, 0, len(idsCmd.Val()))
	for _, id := range idsCmd.Val() {
		if id != r.routerID {
			others = append(others, id)
		}
	}
	if len(others) == 0 {
		return nil, nil
	}

	fields := make([]string, len(pods))
	for i, pod := range pods {
		fields[i] = podOnFlightField(pod)
	}
	cmds := make([]*redis.SliceCmd, len(others))
	if _, err := r.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for i, id := range others {
			cmds[i] = pipe.HMGet(ctx, onFlightRouterKey(id), fields...)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	result := make(map[OnFlightPod]int64)
	for i, cmd := range cmds {
		for j, value := range cmd.Val() {
			s, ok := value.(string)
			if !ok {
				// The field, or the whole hash, does not exist.
				continue
			}
			count, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				klog.V(4).Infof("skipping on-flight count of pod %s of router %s: %v", podOnFlightField(pods[j]), others[i], err)
				continue
			}
			result[pods[j]] += count
		}
	}
	return result, nil
}
