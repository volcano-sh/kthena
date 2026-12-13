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

package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

const (
	// onFlightRoutersKey and onFlightRouterKeyPrefix are the Redis keys the
	// router's on-flight counter writes (datastore.onFlightRoutersKey and
	// datastore.onFlightRouterKeyPrefix): the sorted set of the IDs of the
	// routers that publish, and the prefix of the hash each one publishes in.
	onFlightRoutersKey      = "kthena:{on-flight}:routers"
	onFlightRouterKeyPrefix = "kthena:{on-flight}:router:"
	// onFlightTTL is how long a router's published counts stay in Redis after
	// its last publish (datastore.onFlightTTL).
	onFlightTTL = 3 * time.Second

	// onFlightStreamMaxTokens makes each stream to the slow mock (500ms to the
	// first token, 20ms per token) last about 8.5s.
	onFlightStreamMaxTokens = 400
)

// onFlightStreams keeps streaming chat requests in flight through one router.
type onFlightStreams struct {
	cancel context.CancelFunc
	done   sync.WaitGroup
	once   sync.Once
	// lastStart is the Unix nanosecond time a stream last received its first
	// event, which means the router has dispatched it and counts it.
	lastStart atomic.Int64
}

// startOnFlightStreams keeps concurrency streams in flight through the router
// at chatURL until stop is called: each one starts again when it ends.
func startOnFlightStreams(t *testing.T, chatURL, model string, concurrency int) *onFlightStreams {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": strings.Repeat("kthena ", onFlightStreamMaxTokens)}},
		"max_tokens": onFlightStreamMaxTokens,
		"stream":     true,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	s := &onFlightStreams{cancel: cancel}
	client := &http.Client{Timeout: time.Minute}
	for range concurrency {
		s.done.Go(func() {
			for ctx.Err() == nil {
				if err := s.stream(ctx, client, chatURL, body); err != nil && ctx.Err() == nil {
					// The router may be gone; do not spin while it is.
					select {
					case <-ctx.Done():
					case <-time.After(100 * time.Millisecond):
					}
				}
			}
		})
	}
	return s
}

func (s *onFlightStreams) stream(ctx context.Context, client *http.Client, url string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	if _, err := reader.ReadString('\n'); err != nil {
		return err
	}
	s.lastStart.Store(time.Now().UnixNano())
	_, err = io.Copy(io.Discard, reader)
	return err
}

// sinceLastStart returns how long ago a stream last started.
func (s *onFlightStreams) sinceLastStart() time.Duration {
	last := s.lastStart.Load()
	if last == 0 {
		return time.Duration(1<<63 - 1)
	}
	return time.Since(time.Unix(0, last))
}

// stop cancels the streams and waits for them to end.
func (s *onFlightStreams) stop() {
	s.once.Do(func() {
		s.cancel()
		s.done.Wait()
	})
}

// onFlightRouterID returns the ID under which the router running in pod
// publishes, among ids. The router's ID starts with its host name, which is
// the pod name.
func onFlightRouterID(ids []string, pod string) (string, bool) {
	for _, id := range ids {
		if strings.HasPrefix(id, pod+"/") {
			return id, true
		}
	}
	return "", false
}

// onFlightRouterTotal sums the counts the router with routerID published.
func onFlightRouterTotal(ctx context.Context, client *redis.Client, routerID string) (int64, error) {
	counts, err := client.HGetAll(ctx, onFlightRouterKeyPrefix+routerID).Result()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, count := range counts {
		n, err := strconv.ParseInt(count, 10, 64)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}
