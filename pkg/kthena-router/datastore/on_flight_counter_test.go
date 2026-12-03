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
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

func newTestOnFlightCounter(t *testing.T) (*RedisOnFlightCounter, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewRedisOnFlightCounter(client), mr
}

func TestRedisOnFlightCounterIncrDecr(t *testing.T) {
	c, mr := newTestOnFlightCounter(t)
	ctx := context.Background()
	pod := types.NamespacedName{Namespace: "ns", Name: "pod-a"}

	n, err := c.Incr(ctx, pod)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	n, err = c.Incr(ctx, pod)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)
	assert.Equal(t, "2", mr.HGet(redisOnFlightHashKey, "ns/pod-a"))

	n, err = c.Decr(ctx, pod)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

func TestRedisOnFlightCounterDecrClampsAtZero(t *testing.T) {
	c, mr := newTestOnFlightCounter(t)
	ctx := context.Background()
	pod := types.NamespacedName{Namespace: "ns", Name: "pod-a"}

	// A Decr with no matching Incr (e.g. after a router restart) must not
	// leave a negative count behind.
	n, err := c.Decr(ctx, pod)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n)
	assert.Equal(t, "0", mr.HGet(redisOnFlightHashKey, "ns/pod-a"))
}

func TestRedisOnFlightCounterDelete(t *testing.T) {
	c, mr := newTestOnFlightCounter(t)
	ctx := context.Background()
	pod := types.NamespacedName{Namespace: "ns", Name: "pod-a"}

	_, err := c.Incr(ctx, pod)
	require.NoError(t, err)
	require.NoError(t, c.Delete(ctx, pod))
	assert.Empty(t, mr.HGet(redisOnFlightHashKey, "ns/pod-a"))
}

func TestRedisOnFlightCounterBatchGet(t *testing.T) {
	c, mr := newTestOnFlightCounter(t)
	ctx := context.Background()
	a := types.NamespacedName{Namespace: "ns", Name: "pod-a"}
	b := types.NamespacedName{Namespace: "ns", Name: "pod-b"}
	missing := types.NamespacedName{Namespace: "ns", Name: "missing"}
	corrupt := types.NamespacedName{Namespace: "ns", Name: "corrupt"}

	_, err := c.Incr(ctx, a)
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, err = c.Incr(ctx, b)
		require.NoError(t, err)
	}
	mr.HSet(redisOnFlightHashKey, "ns/corrupt", "not-a-number")

	got, err := c.BatchGet(ctx, []types.NamespacedName{a, b, missing, corrupt})
	require.NoError(t, err)
	assert.Equal(t, map[types.NamespacedName]int64{a: 1, b: 3}, got,
		"missing and unparsable entries are skipped")

	got, err = c.BatchGet(ctx, nil)
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestRedisOnFlightCounterSeparatesNamespaces(t *testing.T) {
	c, _ := newTestOnFlightCounter(t)
	ctx := context.Background()
	a := types.NamespacedName{Namespace: "ns1", Name: "pod"}
	b := types.NamespacedName{Namespace: "ns2", Name: "pod"}

	_, err := c.Incr(ctx, a)
	require.NoError(t, err)
	got, err := c.BatchGet(ctx, []types.NamespacedName{a, b})
	require.NoError(t, err)
	assert.Equal(t, map[types.NamespacedName]int64{a: 1}, got)
}

func TestRedisOnFlightCounterReturnsRedisErrors(t *testing.T) {
	c, mr := newTestOnFlightCounter(t)
	ctx := context.Background()
	pod := types.NamespacedName{Namespace: "ns", Name: "pod-a"}
	mr.Close()

	_, err := c.Incr(ctx, pod)
	assert.Error(t, err)
	_, err = c.Decr(ctx, pod)
	assert.Error(t, err)
	_, err = c.BatchGet(ctx, []types.NamespacedName{pod})
	assert.Error(t, err)
}
