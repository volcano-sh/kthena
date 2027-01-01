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

package plugins

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/pkg/kthena-router/common"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/tokenization"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

// Note: We avoid mocking Redis in tests to prevent complex interface implementation
// Instead, we focus on testing the core logic that doesn't require Redis connection

// Test core functions that don't require external dependencies

func TestKVCacheAwareBlock_String_Core(t *testing.T) {
	tests := []struct {
		name     string
		block    KVCacheAwareBlock
		prefix   string
		expected string
	}{
		{
			name: "Basic block string generation",
			block: KVCacheAwareBlock{
				ModelName: "test-model",
				ChunkHash: 12345,
			},
			prefix:   "matrix:kv:block:",
			expected: "matrix:kv:block:test-model@12345",
		},
		{
			name: "Complex model name",
			block: KVCacheAwareBlock{
				ModelName: "deepseek-ai/DeepSeek-R1-Distill-Qwen-7B",
				ChunkHash: 9876543210,
			},
			prefix:   "matrix:kv:block:",
			expected: "matrix:kv:block:deepseek-ai/DeepSeek-R1-Distill-Qwen-7B@9876543210",
		},
		{
			name: "Zero hash",
			block: KVCacheAwareBlock{
				ModelName: "model",
				ChunkHash: 0,
			},
			prefix:   "prefix:",
			expected: "prefix:model@0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.block.String(tt.prefix)
			if result != tt.expected {
				t.Errorf("Expected %s, got %s", tt.expected, result)
			}
		})
	}
}

func TestComputeStandardizedHash_Core(t *testing.T) {
	tests := []struct {
		name     string
		tokenIds []uint32
	}{
		{
			name:     "Empty token list",
			tokenIds: []uint32{},
		},
		{
			name:     "Single token",
			tokenIds: []uint32{123},
		},
		{
			name:     "Multiple tokens",
			tokenIds: []uint32{1, 2, 3, 4, 5},
		},
		{
			name:     "Large tokens",
			tokenIds: []uint32{65536, 131072, 262144},
		},
		{
			name:     "Max value tokens",
			tokenIds: []uint32{4294967295, 4294967196, 4294966296},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := computeStandardizedHash(tt.tokenIds)

			if len(tt.tokenIds) == 0 {
				if result != 0 {
					t.Errorf("Expected 0 for empty input, got %d", result)
				}
				return
			}

			// Verify hash is positive (MSB cleared)
			if result > 0x7FFFFFFFFFFFFFFF {
				t.Errorf("Hash should be positive, got %d", result)
			}

			// Verify consistency - same input should produce same hash
			result2 := computeStandardizedHash(tt.tokenIds)
			if result != result2 {
				t.Errorf("Hash should be consistent, got %d and %d", result, result2)
			}

			// Verify different inputs produce different hashes (with high probability)
			if len(tt.tokenIds) > 1 {
				modifiedTokens := make([]uint32, len(tt.tokenIds))
				copy(modifiedTokens, tt.tokenIds)
				modifiedTokens[0] = modifiedTokens[0] + 1

				result3 := computeStandardizedHash(modifiedTokens)
				if result == result3 {
					t.Logf("Warning: Different inputs produced same hash (collision)")
				}
			}
		})
	}
}

func TestTokenBlockProcessor_ChunkTokens_Core(t *testing.T) {
	tests := []struct {
		name      string
		blockSize int
		tokens    []uint32
		expected  [][]uint32
	}{
		{
			name:      "Empty tokens",
			blockSize: 4,
			tokens:    []uint32{},
			expected:  [][]uint32{},
		},
		{
			name:      "Single chunk",
			blockSize: 4,
			tokens:    []uint32{1, 2, 3},
			expected:  [][]uint32{{1, 2, 3}},
		},
		{
			name:      "Exact multiple chunks",
			blockSize: 2,
			tokens:    []uint32{1, 2, 3, 4},
			expected:  [][]uint32{{1, 2}, {3, 4}},
		},
		{
			name:      "Partial last chunk",
			blockSize: 3,
			tokens:    []uint32{1, 2, 3, 4, 5},
			expected:  [][]uint32{{1, 2, 3}, {4, 5}},
		},
		{
			name:      "Single token per chunk",
			blockSize: 1,
			tokens:    []uint32{10, 20, 30},
			expected:  [][]uint32{{10}, {20}, {30}},
		},
		{
			name:      "Large block size",
			blockSize: 100,
			tokens:    []uint32{1, 2, 3, 4, 5},
			expected:  [][]uint32{{1, 2, 3, 4, 5}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := &TokenBlockProcessor{blockSize: tt.blockSize}
			result := processor.chunkTokens(tt.tokens, 100) // Use reasonable maxBlocks for test

			// Handle empty slice comparison
			if len(result) == 0 && len(tt.expected) == 0 {
				return
			}

			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("Expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestTokenBlockProcessor_TokensToBlockHashes_Core(t *testing.T) {
	tests := []struct {
		name      string
		blockSize int
		tokens    []uint32
		expectLen int
	}{
		{
			name:      "Empty tokens",
			blockSize: 4,
			tokens:    []uint32{},
			expectLen: 0,
		},
		{
			name:      "Single block",
			blockSize: 4,
			tokens:    []uint32{1, 2, 3},
			expectLen: 1,
		},
		{
			name:      "Multiple blocks",
			blockSize: 2,
			tokens:    []uint32{1, 2, 3, 4, 5},
			expectLen: 3,
		},
		{
			name:      "Large block size",
			blockSize: 100,
			tokens:    []uint32{1, 2, 3, 4, 5},
			expectLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := &TokenBlockProcessor{blockSize: tt.blockSize}
			result := processor.TokensToBlockHashes(tt.tokens, 100)

			if len(result) != tt.expectLen {
				t.Errorf("Expected %d hashes, got %d", tt.expectLen, len(result))
			}

			// Verify all hashes are positive
			for i, hash := range result {
				if hash > 0x7FFFFFFFFFFFFFFF {
					t.Errorf("Hash %d should be positive, got %d", i, hash)
				}
			}

			// Verify consistency
			result2 := processor.TokensToBlockHashes(tt.tokens, 100)
			if !reflect.DeepEqual(result, result2) {
				t.Errorf("TokensToBlockHashes should be consistent")
			}
		})
	}
}

func TestTokenBlockProcessor_ChainedHashGolden(t *testing.T) {
	processor := &TokenBlockProcessor{blockSize: 16}
	tokens := make([]uint32, 64)
	for i := range tokens {
		tokens[i] = uint32(i)
	}
	// Shared with the Python runtime tests. The first value is the legacy block-0 hash.
	want := []uint64{6473494984593326032, 8529154092578337085, 7004526854457690277, 6210590132355917408}
	if got := processor.TokensToBlockHashes(tokens, 4); !reflect.DeepEqual(got, want) {
		t.Fatalf("block hashes = %v, want %v", got, want)
	}
}

func TestTokenBlockProcessor_HashesIncludePrefix(t *testing.T) {
	processor := &TokenBlockProcessor{blockSize: 1}
	prefix := processor.TokensToBlockHashes([]uint32{1, 2, 3}, 3)
	extended := processor.TokensToBlockHashes([]uint32{1, 2, 3, 4}, 4)
	if !reflect.DeepEqual(prefix, extended[:3]) {
		t.Fatalf("same prefix has different hashes: %v, %v", prefix, extended)
	}
	other := processor.TokensToBlockHashes([]uint32{9, 2, 3}, 3)
	if prefix[1] == other[1] || prefix[2] == other[2] {
		t.Fatalf("shared suffix after different prefixes has a matching hash: %v, %v", prefix, other)
	}
}

func TestTokenBlockProcessor_ShortTailNeverMatchesFullBlock(t *testing.T) {
	processor := &TokenBlockProcessor{blockSize: 4}
	// The first block's hash is 64614<<32 | 88387, so chaining the two-token
	// tail would hash the same bytes as the full block {64614, 88387, 2944, 2945}.
	query := processor.TokensToBlockHashes([]uint32{0, 0, 1685, 7937, 2944, 2945}, 2)
	full := processor.TokensToBlockHashes([]uint32{64614, 88387, 2944, 2945}, 1)
	if query[1] == full[0] {
		t.Fatalf("short tail hash %d matches a full block", query[1])
	}
}

func TestKVCacheAware_ScorePrefersReusablePrefix(t *testing.T) {
	// One token per block. The tokenizer returns A+Y for the scoring request.
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"count":4,"tokens":[1,2,7,8]}`)
	}))
	defer tokenizer.Close()
	plugin := &KVCacheAware{
		indexMode:        kvCacheIndexModeMemory,
		memoryIndex:      NewKVBlockMemoryIndex(0),
		processor:        &TokenBlockProcessor{blockSize: 1},
		maxBlocksToMatch: 4,
		tokenizerManager: tokenization.NewTokenizerManager(tokenization.TokenizerManagerConfig{
			Service: tokenization.TokenizerServiceConfig{Enabled: true, Endpoint: tokenizer.URL},
		}),
	}
	const model = "test-model"
	pods := createTestPods("pod-0", "pod-1")
	for _, cached := range []struct {
		pod    *datastore.PodInfo
		tokens []uint32
	}{
		{pods[0], []uint32{1, 2, 3, 4}}, // A+X
		{pods[0], []uint32{5, 6, 7, 8}}, // B+Y
		{pods[1], []uint32{1, 2, 7}},    // A and the first block of Y
	} {
		hashes := plugin.processor.TokensToBlockHashes(cached.tokens, plugin.maxBlocksToMatch)
		err := plugin.memoryIndex.Apply(podCacheOwnerIdentifier(cached.pod), &KVEventPayload{
			ModelName: model,
			Events:    []KVEvent{{Type: kvEventStored, BlockHashes: hashes}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	scores := plugin.Score(&framework.Context{UpstreamModel: model, Prompt: &common.ChatMessage{Text: "A+Y"}}, pods)
	if scores[pods[0]] != 50 || scores[pods[1]] != 75 {
		t.Fatalf("scores for pod-0, pod-1 = %d, %d; want 50, 75", scores[pods[0]], scores[pods[1]])
	}
}

func TestKVCacheAware_CalculatePodScores_Core(t *testing.T) {
	plugin := &KVCacheAware{}

	tests := []struct {
		name        string
		blockHashes []uint64
		blockToPods map[uint64][]string
		expected    map[string]int
	}{
		{
			name:        "Empty block hashes",
			blockHashes: []uint64{},
			blockToPods: map[uint64][]string{},
			expected:    map[string]int{},
		},
		{
			name:        "No pods for first block",
			blockHashes: []uint64{1, 2, 3},
			blockToPods: map[uint64][]string{
				2: {"pod2"},
				3: {"pod3"},
			},
			expected: map[string]int{},
		},
		{
			name:        "Single pod matches all blocks",
			blockHashes: []uint64{1, 2, 3},
			blockToPods: map[uint64][]string{
				1: {"pod1"},
				2: {"pod1"},
				3: {"pod1"},
			},
			expected: map[string]int{
				"pod1": 100, // 3/3 * 100
			},
		},
		{
			name:        "Multiple pods with different match lengths",
			blockHashes: []uint64{1, 2, 3, 4},
			blockToPods: map[uint64][]string{
				1: {"pod1", "pod2"},
				2: {"pod1", "pod2"},
				3: {"pod1"},
				4: {"pod1"},
			},
			expected: map[string]int{
				"pod1": 100, // 4/4 * 100
				"pod2": 50,  // 2/4 * 100
			},
		},
		{
			name:        "Consecutive matching stops early",
			blockHashes: []uint64{1, 2, 3, 4},
			blockToPods: map[uint64][]string{
				1: {"pod1", "pod2"},
				2: {"pod1"},
				3: {"pod2"}, // pod2 doesn't have block 2, so stops at block 1
				4: {"pod1"},
			},
			expected: map[string]int{
				"pod1": 50, // 2/4 * 100 (consecutive blocks 1,2, then stops at missing block 3)
				"pod2": 25, // 1/4 * 100 (only block 1, then stops at missing block 2)
			},
		},
		{
			name:        "Namespaced pods stay distinct",
			blockHashes: []uint64{1, 2},
			blockToPods: map[uint64][]string{
				1: {"pod1.default", "pod1.other"},
				2: {"pod1.default"},
			},
			expected: map[string]int{
				"pod1.default": 100,
				"pod1.other":   50,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, _ := plugin.calculatePodScores(tt.blockHashes, tt.blockToPods)

			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("Expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestKVCacheAware_QueryRedisForBlocks_ReturnsRedisOwners(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	plugin := &KVCacheAware{
		keyPrefix:   kvCacheKeyPrefix,
		redisClient: client,
	}

	ctx := context.Background()
	hash := uint64(111)
	key := KVCacheAwareBlock{ModelName: "qwen", ChunkHash: hash}.String(kvCacheKeyPrefix)
	now := fmt.Sprintf("%d", time.Now().Unix())
	if err := client.HSet(ctx, key,
		"pod-1", now,
		"pod-1.default", now,
		"pod-2.default", now,
	).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	result, err := plugin.queryRedisForBlocks([]uint64{hash}, "qwen", nil)
	if err != nil {
		t.Fatalf("queryRedisForBlocks returned error: %v", err)
	}
	gotPods := make(map[string]bool, len(result[hash]))
	for _, pod := range result[hash] {
		gotPods[pod] = true
	}
	for _, pod := range []string{"pod-1", "pod-1.default", "pod-2.default"} {
		if !gotPods[pod] {
			t.Errorf("expected %s in result, got %v", pod, result[hash])
		}
	}
}

func TestKVCacheAware_QueryRedisForBlocks_KeepsNamespacedOwners(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	plugin := &KVCacheAware{
		keyPrefix:   kvCacheKeyPrefix,
		redisClient: client,
	}

	ctx := context.Background()
	hash := uint64(333)
	key := KVCacheAwareBlock{ModelName: "qwen", ChunkHash: hash}.String(kvCacheKeyPrefix)
	now := fmt.Sprintf("%d", time.Now().Unix())
	if err := client.HSet(ctx, key,
		"pod-1.default", now,
		"pod-1.other", now,
	).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	result, err := plugin.queryRedisForBlocks([]uint64{hash}, "qwen", nil)
	if err != nil {
		t.Fatalf("queryRedisForBlocks returned error: %v", err)
	}

	gotPods := make(map[string]bool, len(result[hash]))
	for _, pod := range result[hash] {
		gotPods[pod] = true
	}
	for _, pod := range []string{"pod-1.default", "pod-1.other"} {
		if !gotPods[pod] {
			t.Errorf("expected %s in result, got %v", pod, result[hash])
		}
	}

	scores, _ := plugin.calculatePodScores([]uint64{hash}, result)
	if scores["pod-1.default"] != 100 || scores["pod-1.other"] != 100 {
		t.Errorf("expected namespaced scores to stay separate, got %v", scores)
	}
}

func TestKVCacheAware_GCStaleFields(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	now := time.Now()
	liveSince := now.Add(-72 * time.Hour)
	store := newTestPodLister(t,
		startedPod("pod-live", "default", &liveSince),
		startedPod("pod-restarted", "default", ptrTime(now.Add(-24*time.Hour))),
		startedPod("pod-recent-restart", "default", ptrTime(now.Add(-time.Hour))),
		startedPod("pod-static", "default"), // static endpoint: no container status
	)
	gc := &redisGC{client: client, store: store}

	ctx := context.Background()
	hash := uint64(444)
	key := KVCacheAwareBlock{ModelName: "qwen", ChunkHash: hash}.String(kvCacheKeyPrefix)
	stale := fmt.Sprintf("%d", now.Add(-48*time.Hour).Unix())
	recent := fmt.Sprintf("%d", now.Add(-2*time.Hour).Unix())
	if err := client.HSet(ctx, key,
		"pod-live.default", stale, // live pod, hot block: must stay
		"pod-static.default", stale, // static endpoint: must stay
		"pod-restarted.default", stale, // restarted after the write: must go
		"pod-recent-restart.default", recent, // restarted after a recent write: must go
		"pod-deleted.default", stale, // pod is gone: must go
		"pod-recent-deleted.default", recent, // gone but inside the grace window: must stay
		"pod-unparsable.default", "not-a-number",
	).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	gc.gcStaleFields(context.Background())

	for _, pod := range []string{"pod-live.default", "pod-static.default", "pod-recent-deleted.default", "pod-unparsable.default"} {
		exists, err := client.HExists(ctx, key, pod).Result()
		if err != nil {
			t.Fatalf("failed to check %s: %v", pod, err)
		}
		if !exists {
			t.Errorf("expected %s to remain", pod)
		}
	}
	for _, pod := range []string{"pod-restarted.default", "pod-recent-restart.default", "pod-deleted.default"} {
		exists, err := client.HExists(ctx, key, pod).Result()
		if err != nil {
			t.Fatalf("failed to check %s: %v", pod, err)
		}
		if exists {
			t.Errorf("expected %s to be removed", pod)
		}
	}
}

func ptrTime(t time.Time) *time.Time {
	return &t
}

func newTestPodLister(t *testing.T, pods ...*datastore.PodInfo) *fakeSubscriberStore {
	t.Helper()
	lister := newFakeSubscriberStore()
	lister.mu.Lock()
	defer lister.mu.Unlock()
	for _, pod := range pods {
		obj := pod.GetPod()
		lister.pods[types.NamespacedName{Namespace: obj.Namespace, Name: obj.Name}] = pod
	}
	return lister
}

// Helper function to create test pods
func createTestPods(names ...string) []*datastore.PodInfo {
	pods := make([]*datastore.PodInfo, len(names))
	for i, name := range names {
		pods[i] = &datastore.PodInfo{
			Pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: "test-namespace",
				},
			},
		}
	}
	return pods
}

func TestNewKVCacheAware_Core(t *testing.T) {
	tests := []struct {
		name              string
		pluginArg         runtime.RawExtension
		expectedBlockSize int
		expectedMaxBlocks int
		expectedName      string
		expectedKeyPrefix string
	}{
		{
			name:              "Default configuration",
			pluginArg:         runtime.RawExtension{},
			expectedBlockSize: defaultBlockSizeToHash,
			expectedMaxBlocks: defaultMaxBlocksToMatch,
			expectedName:      KVCacheAwarePluginName,
			expectedKeyPrefix: kvCacheKeyPrefix,
		},
		{
			name: "Custom configuration",
			pluginArg: runtime.RawExtension{
				Raw: []byte(`{"blockSizeToHash": 64, "maxBlocksToMatch": 256}`),
			},
			expectedBlockSize: 64,
			expectedMaxBlocks: 256,
			expectedName:      KVCacheAwarePluginName,
			expectedKeyPrefix: kvCacheKeyPrefix,
		},
		{
			name: "Invalid YAML configuration falls back to defaults",
			pluginArg: runtime.RawExtension{
				Raw: []byte(`invalid yaml`),
			},
			expectedBlockSize: defaultBlockSizeToHash,
			expectedMaxBlocks: defaultMaxBlocksToMatch,
			expectedName:      KVCacheAwarePluginName,
			expectedKeyPrefix: kvCacheKeyPrefix,
		},
		{
			name: "Zero values fall back to defaults",
			pluginArg: runtime.RawExtension{
				Raw: []byte(`{"blockSizeToHash": 0, "maxBlocksToMatch": 0}`),
			},
			expectedBlockSize: defaultBlockSizeToHash,
			expectedMaxBlocks: defaultMaxBlocksToMatch,
			expectedName:      KVCacheAwarePluginName,
			expectedKeyPrefix: kvCacheKeyPrefix,
		},
		{
			name: "Negative values fall back to defaults",
			pluginArg: runtime.RawExtension{
				Raw: []byte(`{"blockSizeToHash": -10, "maxBlocksToMatch": -20}`),
			},
			expectedBlockSize: defaultBlockSizeToHash,
			expectedMaxBlocks: defaultMaxBlocksToMatch,
			expectedName:      KVCacheAwarePluginName,
			expectedKeyPrefix: kvCacheKeyPrefix,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test configuration parsing without Redis connection
			var args KVCacheAwareArgs
			if len(tt.pluginArg.Raw) > 0 {
				err := yaml.Unmarshal(tt.pluginArg.Raw, &args)
				if tt.name != "Invalid YAML configuration falls back to defaults" && err != nil {
					t.Errorf("Unexpected YAML parsing error: %v", err)
				}
			}

			blockSizeToHash := args.BlockSizeToHash
			if blockSizeToHash <= 0 {
				blockSizeToHash = defaultBlockSizeToHash
			}
			maxBlocksToMatch := args.MaxBlocksToMatch
			if maxBlocksToMatch <= 0 {
				maxBlocksToMatch = defaultMaxBlocksToMatch
			}

			// Verify configuration parsing
			if blockSizeToHash != tt.expectedBlockSize {
				t.Errorf("Expected blockSize %d, got %d", tt.expectedBlockSize, blockSizeToHash)
			}

			if maxBlocksToMatch != tt.expectedMaxBlocks {
				t.Errorf("Expected maxBlocks %d, got %d", tt.expectedMaxBlocks, maxBlocksToMatch)
			}

			// Test processor creation
			processor := &TokenBlockProcessor{blockSize: blockSizeToHash}
			if processor.blockSize != tt.expectedBlockSize {
				t.Errorf("Expected processor blockSize %d, got %d", tt.expectedBlockSize, processor.blockSize)
			}

			// Test constants
			if KVCacheAwarePluginName != tt.expectedName {
				t.Errorf("Expected name %s, got %s", tt.expectedName, KVCacheAwarePluginName)
			}

			if kvCacheKeyPrefix != tt.expectedKeyPrefix {
				t.Errorf("Expected keyPrefix %s, got %s", tt.expectedKeyPrefix, kvCacheKeyPrefix)
			}
		})
	}
}

func TestNormalizeTokenizerPort(t *testing.T) {
	tests := []struct {
		name           string
		configuredPort int
		defaultPort    int
		want           int
	}{
		{name: "unset uses default", configuredPort: 0, defaultPort: 8000, want: 8000},
		{name: "negative uses default", configuredPort: -1, defaultPort: 8000, want: 8000},
		{name: "minimum is accepted", configuredPort: 1, defaultPort: 8000, want: 1},
		{name: "maximum is accepted", configuredPort: 65535, defaultPort: 8000, want: 65535},
		{name: "above maximum uses default", configuredPort: 65536, defaultPort: 8000, want: 8000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeTokenizerPort(tokenization.EngineVLLM, tt.configuredPort, tt.defaultPort); got != tt.want {
				t.Fatalf("normalizeTokenizerPort() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestNormalizeTokenizerServiceArgs(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }

	tests := []struct {
		name string
		args *TokenizerServiceArgs
		want tokenization.TokenizerServiceConfig
	}{
		{
			name: "nil args disables service",
			args: nil,
			want: tokenization.TokenizerServiceConfig{},
		},
		{
			name: "disabled args",
			args: &TokenizerServiceArgs{Enabled: false, Endpoint: "http://127.0.0.1:8100"},
			want: tokenization.TokenizerServiceConfig{},
		},
		{
			name: "enabled without endpoint disables service",
			args: &TokenizerServiceArgs{Enabled: true},
			want: tokenization.TokenizerServiceConfig{},
		},
		{
			name: "enabled defaults fallback to true",
			args: &TokenizerServiceArgs{Enabled: true, Endpoint: "http://127.0.0.1:8100"},
			want: tokenization.TokenizerServiceConfig{
				Enabled:          true,
				Endpoint:         "http://127.0.0.1:8100",
				FallbackToEngine: true,
			},
		},
		{
			name: "explicit fallback false is respected",
			args: &TokenizerServiceArgs{
				Enabled:          true,
				Endpoint:         "http://tokenizer.kthena-system.svc:8100",
				FallbackToEngine: boolPtr(false),
			},
			want: tokenization.TokenizerServiceConfig{
				Enabled:          true,
				Endpoint:         "http://tokenizer.kthena-system.svc:8100",
				FallbackToEngine: false,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeTokenizerServiceArgs(tt.args); got != tt.want {
				t.Fatalf("normalizeTokenizerServiceArgs() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestKVCacheAware_Score_Core(t *testing.T) {
	pods := createTestPods("pod1", "pod2", "pod3")

	tests := []struct {
		name           string
		context        *framework.Context
		pods           []*datastore.PodInfo
		expectedScores map[string]int
	}{
		{
			name: "Empty prompt returns zero scores",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt:        nil,
			},
			pods:           pods,
			expectedScores: map[string]int{},
		},
		{
			name: "Empty model returns zero scores",
			context: &framework.Context{
				UpstreamModel: "",
				Prompt: &common.ChatMessage{
					Text: "Hello world",
				},
			},
			pods:           pods,
			expectedScores: map[string]int{},
		},
		{
			name: "No tokenizer available returns zero scores",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Text: "Hello world",
				},
			},
			pods:           pods,
			expectedScores: map[string]int{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := &KVCacheAware{
				name:             KVCacheAwarePluginName,
				maxBlocksToMatch: 128,
				keyPrefix:        kvCacheKeyPrefix,
				processor:        &TokenBlockProcessor{blockSize: 128},
				// tokenizerManager will be nil, causing the expected behavior
			}

			result := plugin.Score(tt.context, tt.pods)

			// Convert result to map[string]int for easier comparison
			resultMap := make(map[string]int)
			for pod, score := range result {
				resultMap[pod.Pod.Name] = score
			}

			if !reflect.DeepEqual(resultMap, tt.expectedScores) {
				t.Errorf("Expected scores %v, got %v", tt.expectedScores, resultMap)
			}
		})
	}
}

func TestKVCacheAware_ScoreMatchesOnlyNamespacedRedisOwner(t *testing.T) {
	tokenizerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tokenize" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"count":1,"max_model_len":2048,"tokens":[1]}`)
	}))
	defer tokenizerServer.Close()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer redisClient.Close()

	const (
		model     = "test-model"
		podName   = "pod-1"
		namespace = "test-namespace"
	)
	pod := datastore.NewPodInfo(&v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
		},
		Status: v1.PodStatus{PodIP: "127.0.0.1"},
	}, tokenization.EngineVLLM)

	tokenizerPort := tokenizerServer.Listener.Addr().(*net.TCPAddr).Port
	processor := &TokenBlockProcessor{blockSize: 1}
	blockHashes := processor.TokensToBlockHashes([]uint32{1}, 1)
	key := KVCacheAwareBlock{ModelName: model, ChunkHash: blockHashes[0]}.String(kvCacheKeyPrefix)
	if err := redisClient.HSet(context.Background(), key, podName+"."+namespace, time.Now().Unix()).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	plugin := &KVCacheAware{
		name:             KVCacheAwarePluginName,
		maxBlocksToMatch: 1,
		keyPrefix:        kvCacheKeyPrefix,
		redisClient:      redisClient,
		processor:        processor,
		tokenizerManager: tokenization.NewTokenizerManager(tokenization.TokenizerManagerConfig{
			EndpointPorts: map[string]int{tokenization.EngineVLLM: tokenizerPort},
		}),
	}

	scores := plugin.Score(&framework.Context{
		UpstreamModel: model,
		Prompt:        &common.ChatMessage{Text: "hello"},
	}, []*datastore.PodInfo{pod})

	if score := scores[pod]; score != 100 {
		t.Fatalf("namespaced Redis owner score = %d, want 100; all scores: %v", score, scores)
	}

	if err := redisClient.HDel(context.Background(), key, podName+"."+namespace).Err(); err != nil {
		t.Fatalf("failed to remove namespaced Redis owner: %v", err)
	}
	if err := redisClient.HSet(context.Background(), key, podName, time.Now().Unix()).Err(); err != nil {
		t.Fatalf("failed to seed bare Redis owner: %v", err)
	}

	scores = plugin.Score(&framework.Context{
		UpstreamModel: model,
		Prompt:        &common.ChatMessage{Text: "hello"},
	}, []*datastore.PodInfo{pod})

	if score, exists := scores[pod]; exists {
		t.Fatalf("bare Redis owner matched namespaced pod with score %d; all scores: %v", score, scores)
	}
}

// A client's model name can differ from the name the engine serves. vLLM's
// /tokenize rejects a name it does not serve, and the runtime stores blocks under
// the served name, so both calls must use UpstreamModel.
func TestKVCacheAware_ScoreUsesUpstreamModel(t *testing.T) {
	const (
		clientModel   = "deepseek-simple"
		upstreamModel = "deepseek-ai/DeepSeek-R1-Distill-Qwen-1.5B"
		podName       = "pod-1"
		namespace     = "test-namespace"
	)

	tokenizerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != upstreamModel {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"count":1,"max_model_len":2048,"tokens":[1]}`)
	}))
	defer tokenizerServer.Close()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer redisClient.Close()

	pod := datastore.NewPodInfo(&v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace},
		Status:     v1.PodStatus{PodIP: "127.0.0.1"},
	}, tokenization.EngineVLLM)

	processor := &TokenBlockProcessor{blockSize: 1}
	blockHashes := processor.TokensToBlockHashes([]uint32{1}, 1)
	key := KVCacheAwareBlock{ModelName: upstreamModel, ChunkHash: blockHashes[0]}.String(kvCacheKeyPrefix)
	if err := redisClient.HSet(context.Background(), key, podName+"."+namespace, time.Now().Unix()).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	plugin := &KVCacheAware{
		name:             KVCacheAwarePluginName,
		maxBlocksToMatch: 1,
		keyPrefix:        kvCacheKeyPrefix,
		redisClient:      redisClient,
		processor:        processor,
		tokenizerManager: tokenization.NewTokenizerManager(tokenization.TokenizerManagerConfig{
			EndpointPorts: map[string]int{tokenization.EngineVLLM: tokenizerServer.Listener.Addr().(*net.TCPAddr).Port},
		}),
	}

	scores := plugin.Score(&framework.Context{
		Model:         clientModel,
		UpstreamModel: upstreamModel,
		Prompt:        &common.ChatMessage{Text: "hello"},
	}, []*datastore.PodInfo{pod})

	if score := scores[pod]; score != 100 {
		t.Fatalf("score = %d, want 100; all scores: %v", score, scores)
	}
}

// TestKVCacheAware_TokenizeWithChatTemplate_Core has been removed as the tokenizeWithChatTemplate
// method has been moved to the tokenization package. The functionality is now tested
// in the tokenization package tests.

func TestKVCacheAware_MaxBlocksToMatch_Core(t *testing.T) {
	tests := []struct {
		name           string
		maxBlocks      int
		inputTokens    []uint32
		expectedBlocks int
	}{
		{
			name:           "Blocks within limit",
			maxBlocks:      5,
			inputTokens:    make([]uint32, 256), // 2 blocks with blockSize=128
			expectedBlocks: 2,
		},
		{
			name:           "Blocks exceed limit",
			maxBlocks:      2,
			inputTokens:    make([]uint32, 512), // 4 blocks with blockSize=128
			expectedBlocks: 2,                   // Should be limited to maxBlocks
		},
		{
			name:           "Exactly at limit",
			maxBlocks:      3,
			inputTokens:    make([]uint32, 384), // 3 blocks with blockSize=128
			expectedBlocks: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Initialize tokens with sequential values for testing
			for i := range tt.inputTokens {
				tt.inputTokens[i] = uint32(i + 1)
			}

			processor := &TokenBlockProcessor{blockSize: 128}
			blockHashes := processor.TokensToBlockHashes(tt.inputTokens, tt.maxBlocks)

			if len(blockHashes) != tt.expectedBlocks {
				t.Errorf("Expected %d blocks, got %d", tt.expectedBlocks, len(blockHashes))
			}
		})
	}
}

func TestKVCacheAware_EdgeCases_Core(t *testing.T) {
	tests := []struct {
		name        string
		description string
		testFunc    func(t *testing.T)
	}{
		{
			name:        "Very large block size",
			description: "Test with block size larger than input",
			testFunc: func(t *testing.T) {
				processor := &TokenBlockProcessor{blockSize: 1000}
				tokens := []uint32{1, 2, 3, 4, 5}
				hashes := processor.TokensToBlockHashes(tokens, 100)

				if len(hashes) != 1 {
					t.Errorf("Expected 1 hash for large block size, got %d", len(hashes))
				}
			},
		},
		{
			name:        "Block size of 1",
			description: "Test with minimum block size",
			testFunc: func(t *testing.T) {
				processor := &TokenBlockProcessor{blockSize: 1}
				tokens := []uint32{1, 2, 3, 4, 5}
				hashes := processor.TokensToBlockHashes(tokens, 100)

				if len(hashes) != 5 {
					t.Errorf("Expected 5 hashes for block size 1, got %d", len(hashes))
				}
			},
		},
		{
			name:        "Maximum uint32 token values",
			description: "Test with maximum token values",
			testFunc: func(t *testing.T) {
				processor := &TokenBlockProcessor{blockSize: 2}
				tokens := []uint32{4294967295, 4294967294} // Max uint32 values
				hashes := processor.TokensToBlockHashes(tokens, 100)

				if len(hashes) != 1 {
					t.Errorf("Expected 1 hash, got %d", len(hashes))
				}

				if hashes[0] == 0 {
					t.Error("Hash should not be zero for max values")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.testFunc(t)
		})
	}
}

func TestKVCacheAware_QueryRedisForBlocks_Core(t *testing.T) {
	// Note: This test focuses on the core logic without actual Redis dependency
	// In a real integration test, you would use a Redis test container

	tests := []struct {
		name        string
		blockHashes []uint64
		modelName   string
	}{
		{
			name:        "Empty block hashes",
			blockHashes: []uint64{},
			modelName:   "test-model",
		},
		{
			name:        "Single block",
			blockHashes: []uint64{12345},
			modelName:   "test-model",
		},
		{
			name:        "Multiple blocks",
			blockHashes: []uint64{12345, 67890, 11111},
			modelName:   "test-model",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test Redis key generation
			for _, hash := range tt.blockHashes {
				block := KVCacheAwareBlock{ModelName: tt.modelName, ChunkHash: hash}
				key := block.String(kvCacheKeyPrefix)
				expectedKey := kvCacheKeyPrefix + tt.modelName + "@" + fmt.Sprintf("%d", hash)
				if key != expectedKey {
					t.Errorf("Expected key %s, got %s", expectedKey, key)
				}
			}
		})
	}
}

func TestKVCacheAware_CalculatePodScores_AdvancedCases_Core(t *testing.T) {
	plugin := &KVCacheAware{}

	tests := []struct {
		name        string
		blockHashes []uint64
		blockToPods map[uint64][]string
		expected    map[string]int
	}{
		{
			name:        "Single block, single pod",
			blockHashes: []uint64{1},
			blockToPods: map[uint64][]string{
				1: {"pod1"},
			},
			expected: map[string]int{
				"pod1": 100, // 1/1 * 100
			},
		},
		{
			name:        "Multiple blocks, all pods have all blocks",
			blockHashes: []uint64{1, 2, 3},
			blockToPods: map[uint64][]string{
				1: {"pod1", "pod2", "pod3"},
				2: {"pod1", "pod2", "pod3"},
				3: {"pod1", "pod2", "pod3"},
			},
			expected: map[string]int{
				"pod1": 100, // 3/3 * 100
				"pod2": 100, // 3/3 * 100
				"pod3": 100, // 3/3 * 100
			},
		},
		{
			name:        "Gradual pod elimination",
			blockHashes: []uint64{1, 2, 3, 4, 5},
			blockToPods: map[uint64][]string{
				1: {"pod1", "pod2", "pod3", "pod4"},
				2: {"pod1", "pod2", "pod3"},
				3: {"pod1", "pod2"},
				4: {"pod1"},
				5: {"pod1"},
			},
			expected: map[string]int{
				"pod1": 100, // 5/5 * 100
				"pod2": 60,  // 3/5 * 100
				"pod3": 40,  // 2/5 * 100
				"pod4": 20,  // 1/5 * 100
			},
		},
		{
			name:        "No pods for first block",
			blockHashes: []uint64{1, 2, 3},
			blockToPods: map[uint64][]string{
				2: {"pod1"},
				3: {"pod1"},
			},
			expected: map[string]int{}, // Empty because no pods have first block
		},
		{
			name:        "Large number of blocks",
			blockHashes: make([]uint64, 100), // 100 blocks
			blockToPods: func() map[uint64][]string {
				result := make(map[uint64][]string)
				for i := 0; i < 100; i++ {
					result[uint64(i)] = []string{"pod1"}
				}
				return result
			}(),
			expected: map[string]int{
				"pod1": 100, // 100/100 * 100
			},
		},
	}

	// Initialize the large number of blocks test case
	for i := 0; i < 100; i++ {
		tests[4].blockHashes[i] = uint64(i)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, _ := plugin.calculatePodScores(tt.blockHashes, tt.blockToPods)

			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("Expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestKVCacheAware_NormalizeAndTokenizePrompt_Core(t *testing.T) {
	// Note: This test focuses on the core logic that can be tested without external dependencies
	// Full integration tests would require actual tokenizer setup

	tests := []struct {
		name        string
		description string
		testFunc    func(t *testing.T)
	}{
		{
			name:        "Empty prompt text and messages",
			description: "Test behavior with empty prompt",
			testFunc: func(t *testing.T) {
				plugin := &KVCacheAware{}
				ctx := &framework.Context{
					UpstreamModel: "test-model",
					Prompt: &common.ChatMessage{
						Text:     "",
						Messages: []common.Message{},
					},
				}

				// This should return error due to no tokenizer available
				result, err := plugin.normalizeAndTokenizePrompt(ctx, []*datastore.PodInfo{})

				if err == nil {
					t.Error("Expected error for empty prompt with no tokenizer")
				}

				if result != nil {
					t.Errorf("Expected nil result, got %v", result)
				}
			},
		},
		{
			name:        "Token conversion logic",
			description: "Test uint32 token conversion from bytes",
			testFunc: func(t *testing.T) {
				// Test the byte-to-uint32 conversion logic used in the method
				testBytes := []byte{0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 3}
				expectedTokens := []uint32{1, 2, 3}

				// Simulate the conversion logic from normalizeAndTokenizePrompt
				tokens32 := make([]uint32, len(testBytes)/4)
				for i := 0; i < len(tokens32); i++ {
					tokens32[i] = uint32(testBytes[i*4])<<24 | uint32(testBytes[i*4+1])<<16 | uint32(testBytes[i*4+2])<<8 | uint32(testBytes[i*4+3])
				}

				if !reflect.DeepEqual(tokens32, expectedTokens) {
					t.Errorf("Expected %v, got %v", expectedTokens, tokens32)
				}
			},
		},
		{
			name:        "Chat template input validation",
			description: "Test chat template input structure",
			testFunc: func(t *testing.T) {
				// Test the input structure that would be passed to tokenizeWithChatTemplate
				input := tokenization.TokenizeInput{
					Type:                tokenization.ChatInput,
					Messages:            []common.Message{{Role: "user", Content: "Hello"}},
					AddSpecialTokens:    false,
					AddGenerationPrompt: true,
					ReturnTokenStrings:  false,
				}

				// Verify the input structure is correctly formed
				if input.Type != tokenization.ChatInput {
					t.Errorf("Expected ChatInput type, got %v", input.Type)
				}

				if len(input.Messages) != 1 {
					t.Errorf("Expected 1 message, got %d", len(input.Messages))
				}

				if input.AddSpecialTokens != false {
					t.Error("Expected AddSpecialTokens to be false")
				}

				if input.AddGenerationPrompt != true {
					t.Error("Expected AddGenerationPrompt to be true")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.testFunc(t)
		})
	}
}

func TestKVCacheAware_Performance_Core(t *testing.T) {
	tests := []struct {
		name        string
		description string
		testFunc    func(t *testing.T)
	}{
		{
			name:        "Large token sequence processing",
			description: "Test processing of large token sequences",
			testFunc: func(t *testing.T) {
				processor := &TokenBlockProcessor{blockSize: 128}

				// Create a large token sequence (10,000 tokens)
				tokens := make([]uint32, 10000)
				for i := range tokens {
					tokens[i] = uint32(i % 1000) // Vary tokens to avoid identical blocks
				}

				start := time.Now()
				hashes := processor.TokensToBlockHashes(tokens, 1000)
				duration := time.Since(start)

				expectedBlocks := (len(tokens) + 127) / 128 // Ceiling division
				if len(hashes) != expectedBlocks {
					t.Errorf("Expected %d blocks, got %d", expectedBlocks, len(hashes))
				}

				// Performance check: should complete within reasonable time
				if duration > time.Second {
					t.Errorf("Processing took too long: %v", duration)
				}

				t.Logf("Processed %d tokens into %d blocks in %v", len(tokens), len(hashes), duration)
			},
		},
		{
			name:        "Hash collision resistance",
			description: "Test that different token sequences produce different hashes",
			testFunc: func(t *testing.T) {
				processor := &TokenBlockProcessor{blockSize: 4}

				// Create different token sequences
				sequences := [][]uint32{
					{1, 2, 3, 4},
					{1, 2, 3, 5},
					{1, 2, 4, 4},
					{2, 2, 3, 4},
					{4, 3, 2, 1},
				}

				hashes := make([]uint64, len(sequences))
				for i, seq := range sequences {
					blockHashes := processor.TokensToBlockHashes(seq, 100)
					if len(blockHashes) != 1 {
						t.Errorf("Expected 1 hash for sequence %d, got %d", i, len(blockHashes))
					}
					hashes[i] = blockHashes[0]
				}

				// Check for uniqueness
				seen := make(map[uint64]bool)
				for i, hash := range hashes {
					if seen[hash] {
						t.Errorf("Hash collision detected for sequence %d: %d", i, hash)
					}
					seen[hash] = true
				}
			},
		},
		{
			name:        "Memory efficiency",
			description: "Test memory usage with large inputs",
			testFunc: func(t *testing.T) {
				processor := &TokenBlockProcessor{blockSize: 1000}

				// Create a moderately large token sequence
				tokens := make([]uint32, 5000)
				for i := range tokens {
					tokens[i] = uint32(i)
				}

				// Process multiple times to check for memory leaks
				for i := 0; i < 100; i++ {
					hashes := processor.TokensToBlockHashes(tokens, 1000)
					if len(hashes) == 0 {
						t.Error("Expected non-empty hashes")
					}
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.testFunc(t)
		})
	}
}

func TestKVCacheAware_Integration_Core(t *testing.T) {
	// Integration-style tests that test multiple components together

	tests := []struct {
		name        string
		description string
		testFunc    func(t *testing.T)
	}{
		{
			name:        "End-to-end token processing",
			description: "Test complete flow from tokens to scores",
			testFunc: func(t *testing.T) {
				plugin := &KVCacheAware{
					name:             KVCacheAwarePluginName,
					maxBlocksToMatch: 10,
					keyPrefix:        kvCacheKeyPrefix,
					processor:        &TokenBlockProcessor{blockSize: 4},
				}

				// Test data
				tokens := []uint32{1, 2, 3, 4, 5, 6, 7, 8}
				blockHashes := plugin.processor.TokensToBlockHashes(tokens, 100)

				if len(blockHashes) != 2 {
					t.Errorf("Expected 2 blocks, got %d", len(blockHashes))
				}

				// Simulate Redis data
				blockToPods := map[uint64][]string{
					blockHashes[0]: {"pod1", "pod2"},
					blockHashes[1]: {"pod1"},
				}

				scores, _ := plugin.calculatePodScores(blockHashes, blockToPods)

				expectedScores := map[string]int{
					"pod1": 100, // 2/2 * 100
					"pod2": 50,  // 1/2 * 100
				}

				if !reflect.DeepEqual(scores, expectedScores) {
					t.Errorf("Expected scores %v, got %v", expectedScores, scores)
				}
			},
		},
		{
			name:        "Block size boundary conditions",
			description: "Test various block size scenarios",
			testFunc: func(t *testing.T) {
				testCases := []struct {
					blockSize      int
					tokenCount     int
					expectedBlocks int
				}{
					{1, 5, 5},    // One token per block
					{5, 5, 1},    // Exact fit
					{3, 10, 4},   // Partial last block
					{100, 10, 1}, // Block size larger than input
				}

				for _, tc := range testCases {
					processor := &TokenBlockProcessor{blockSize: tc.blockSize}
					tokens := make([]uint32, tc.tokenCount)
					for i := range tokens {
						tokens[i] = uint32(i + 1)
					}

					hashes := processor.TokensToBlockHashes(tokens, 1000)
					if len(hashes) != tc.expectedBlocks {
						t.Errorf("BlockSize %d, TokenCount %d: expected %d blocks, got %d",
							tc.blockSize, tc.tokenCount, tc.expectedBlocks, len(hashes))
					}
				}
			},
		},
		{
			name:        "Score calculation edge cases",
			description: "Test score calculation with various scenarios",
			testFunc: func(t *testing.T) {
				plugin := &KVCacheAware{}

				// Test with fractional scores
				blockHashes := []uint64{1, 2, 3}
				blockToPods := map[uint64][]string{
					1: {"pod1"},
					2: {"pod1"},
					// pod1 missing block 3
				}

				scores, _ := plugin.calculatePodScores(blockHashes, blockToPods)
				expected := map[string]int{
					"pod1": 66, // 2/3 * 100 = 66.666... -> 66
				}

				if !reflect.DeepEqual(scores, expected) {
					t.Errorf("Expected scores %v, got %v", expected, scores)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.testFunc(t)
		})
	}
}

func TestKVCacheAware_Constants_Core(t *testing.T) {
	// Test that constants have expected values
	tests := []struct {
		name     string
		actual   interface{}
		expected interface{}
	}{
		{
			name:     "Plugin name",
			actual:   KVCacheAwarePluginName,
			expected: "kvcache-aware",
		},
		{
			name:     "Key prefix",
			actual:   kvCacheKeyPrefix,
			expected: "matrix:kv:block:",
		},
		{
			name:     "Default block size",
			actual:   defaultBlockSizeToHash,
			expected: 16,
		},
		{
			name:     "Default max blocks",
			actual:   defaultMaxBlocksToMatch,
			expected: 128,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.actual != tt.expected {
				t.Errorf("Expected %v, got %v", tt.expected, tt.actual)
			}
		})
	}
}

// Test computeStandardizedHash function with various inputs
func TestComputeStandardizedHash_Advanced_Core(t *testing.T) {
	tests := []struct {
		name        string
		tokenIds    []uint32
		expectZero  bool
		description string
	}{
		{
			name:        "Empty token sequence",
			tokenIds:    []uint32{},
			expectZero:  true,
			description: "Should return 0 for empty input",
		},
		{
			name:        "Single token",
			tokenIds:    []uint32{1},
			expectZero:  false,
			description: "Should generate hash for single token",
		},
		{
			name:        "Multiple tokens",
			tokenIds:    []uint32{1, 2, 3, 4, 5},
			expectZero:  false,
			description: "Should generate hash for multiple tokens",
		},
		{
			name:        "Large token values",
			tokenIds:    []uint32{2147483647, 2147483646}, // Max int32 values
			expectZero:  false,
			description: "Should handle large token values",
		},
		{
			name:        "Zero tokens",
			tokenIds:    []uint32{0, 0, 0},
			expectZero:  false,
			description: "Should generate hash for zero tokens",
		},
		{
			name:        "Max uint32 tokens",
			tokenIds:    []uint32{4294967295, 4294967294, 4294967293},
			expectZero:  false,
			description: "Should handle max uint32 token values",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hash := computeStandardizedHash(tt.tokenIds)

			if tt.expectZero {
				if hash != 0 {
					t.Errorf("Expected hash 0 for empty input, got %d", hash)
				}
				return
			}

			// Verify hash is positive (MSB should be 0)
			if hash > 0x7FFFFFFFFFFFFFFF {
				t.Errorf("Hash should be positive, got %d", hash)
			}

			// Verify consistency
			hash2 := computeStandardizedHash(tt.tokenIds)
			if hash != hash2 {
				t.Errorf("Hash should be consistent, got %d and %d", hash, hash2)
			}

			// Verify non-zero for non-empty input
			if hash == 0 {
				t.Error("Hash should not be zero for non-empty input")
			}
		})
	}
}

// Test TokenBlockProcessor methods in detail
func TestTokenBlockProcessor_Advanced_Core(t *testing.T) {
	tests := []struct {
		name        string
		blockSize   int
		tokens      []uint32
		expectedLen int
		description string
	}{
		{
			name:        "Empty tokens",
			blockSize:   4,
			tokens:      []uint32{},
			expectedLen: 0,
			description: "Should return nil for empty tokens",
		},
		{
			name:        "Tokens less than block size",
			blockSize:   10,
			tokens:      []uint32{1, 2, 3},
			expectedLen: 1,
			description: "Should create one block for tokens less than block size",
		},
		{
			name:        "Tokens equal to block size",
			blockSize:   3,
			tokens:      []uint32{1, 2, 3},
			expectedLen: 1,
			description: "Should create one block for tokens equal to block size",
		},
		{
			name:        "Tokens more than block size",
			blockSize:   2,
			tokens:      []uint32{1, 2, 3, 4, 5},
			expectedLen: 3,
			description: "Should create multiple blocks",
		},
		{
			name:        "Block size 1",
			blockSize:   1,
			tokens:      []uint32{1, 2, 3, 4, 5},
			expectedLen: 5,
			description: "Should create one block per token",
		},
		{
			name:        "Large block size",
			blockSize:   1000,
			tokens:      []uint32{1, 2, 3, 4, 5},
			expectedLen: 1,
			description: "Should create one block for large block size",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := &TokenBlockProcessor{blockSize: tt.blockSize}

			// Test chunkTokens
			chunks := processor.chunkTokens(tt.tokens, 100)
			if len(chunks) != tt.expectedLen {
				t.Errorf("Expected %d chunks, got %d", tt.expectedLen, len(chunks))
			}

			// Test TokensToBlockHashes
			hashes := processor.TokensToBlockHashes(tt.tokens, 100)
			if tt.expectedLen == 0 {
				if hashes != nil {
					t.Errorf("Expected nil hashes for empty tokens, got %v", hashes)
				}
				return
			}

			if len(hashes) != tt.expectedLen {
				t.Errorf("Expected %d hashes, got %d", tt.expectedLen, len(hashes))
			}

			// Verify all hashes are positive
			for i, hash := range hashes {
				if hash > 0x7FFFFFFFFFFFFFFF {
					t.Errorf("Hash %d should be positive, got %d", i, hash)
				}
			}

			// Test computeBlockHashes directly
			if len(chunks) > 0 {
				directHashes := processor.computeBlockHashes(chunks)
				if !reflect.DeepEqual(hashes, directHashes) {
					t.Errorf("Direct hash computation should match TokensToBlockHashes")
				}
			}
		})
	}
}

// Test normalizeAndTokenizePrompt method branches
func TestKVCacheAware_NormalizeAndTokenizePrompt_Advanced_Core(t *testing.T) {
	tests := []struct {
		name        string
		context     *framework.Context
		setupPlugin func() *KVCacheAware
		expectError bool
		description string
	}{
		{
			name: "Text prompt with nil tokenizer",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Text: "Hello world",
				},
			},
			setupPlugin: func() *KVCacheAware {
				return &KVCacheAware{
					// tokenizerManager is nil
				}
			},
			expectError: true,
			description: "Should return error when tokenizer is nil",
		},
		{
			name: "Chat messages with nil tokenizer",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Messages: []common.Message{
						{Role: "user", Content: "Hello"},
					},
				},
			},
			setupPlugin: func() *KVCacheAware {
				return &KVCacheAware{
					// tokenizerManager is nil
				}
			},
			expectError: true,
			description: "Should return error when tokenizer is nil for chat messages",
		},
		{
			name: "Empty text and empty messages",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Text:     "",
					Messages: []common.Message{},
				},
			},
			setupPlugin: func() *KVCacheAware {
				return &KVCacheAware{
					// tokenizerManager is nil
				}
			},
			expectError: true,
			description: "Should return error for empty prompt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := tt.setupPlugin()
			result, err := plugin.normalizeAndTokenizePrompt(tt.context, []*datastore.PodInfo{})

			if tt.expectError {
				if err == nil {
					t.Error("Expected error but got none")
				}
				if result != nil {
					t.Errorf("Expected nil result on error, got %v", result)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
			}
		})
	}
}

// Test Score method with various Redis scenarios
func TestKVCacheAware_Score_Advanced_Core(t *testing.T) {
	pods := createTestPods("pod1", "pod2", "pod3")

	tests := []struct {
		name           string
		context        *framework.Context
		setupPlugin    func() *KVCacheAware
		expectedScores map[string]int
		description    string
	}{
		{
			name: "Score with processor nil",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Text: "Hello world",
				},
			},
			setupPlugin: func() *KVCacheAware {
				return &KVCacheAware{
					name:             KVCacheAwarePluginName,
					maxBlocksToMatch: 128,
					keyPrefix:        kvCacheKeyPrefix,
					// processor is nil
				}
			},
			expectedScores: map[string]int{},
			description:    "Should handle nil processor gracefully",
		},
		{
			name: "Score with maxBlocksToMatch limit",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Text: "Hello world",
				},
			},
			setupPlugin: func() *KVCacheAware {
				return &KVCacheAware{
					name:             KVCacheAwarePluginName,
					maxBlocksToMatch: 0, // Very small limit
					keyPrefix:        kvCacheKeyPrefix,
					processor:        &TokenBlockProcessor{blockSize: 1},
				}
			},
			expectedScores: map[string]int{},
			description:    "Should handle maxBlocksToMatch limit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := tt.setupPlugin()
			result := plugin.Score(tt.context, pods)

			// Convert result to map[string]int for easier comparison
			resultMap := make(map[string]int)
			for pod, score := range result {
				resultMap[pod.Pod.Name] = score
			}

			if !reflect.DeepEqual(resultMap, tt.expectedScores) {
				t.Errorf("Expected scores %v, got %v", tt.expectedScores, resultMap)
			}
		})
	}
}

// Test calculatePodScores with complex scenarios
func TestKVCacheAware_CalculatePodScores_Complex_Core(t *testing.T) {
	plugin := &KVCacheAware{}

	tests := []struct {
		name        string
		blockHashes []uint64
		blockToPods map[uint64][]string
		expected    map[string]int
		description string
	}{
		{
			name:        "Empty block hashes",
			blockHashes: []uint64{},
			blockToPods: map[uint64][]string{},
			expected:    map[string]int{},
			description: "Should return empty scores for empty block hashes",
		},
		{
			name:        "First block has no pods",
			blockHashes: []uint64{1, 2, 3},
			blockToPods: map[uint64][]string{
				2: {"pod1"},
				3: {"pod1"},
			},
			expected:    map[string]int{},
			description: "Should return empty scores when first block has no pods",
		},
		{
			name:        "Pods drop out at different stages",
			blockHashes: []uint64{1, 2, 3, 4, 5},
			blockToPods: map[uint64][]string{
				1: {"pod1", "pod2", "pod3", "pod4"},
				2: {"pod1", "pod2", "pod3"},
				3: {"pod1", "pod2"},
				4: {"pod1"},
				5: {"pod1"},
			},
			expected: map[string]int{
				"pod1": 100, // 5/5 * 100
				"pod2": 60,  // 3/5 * 100
				"pod3": 40,  // 2/5 * 100
				"pod4": 20,  // 1/5 * 100
			},
			description: "Should handle gradual pod elimination correctly",
		},
		{
			name:        "All pods drop out after first block",
			blockHashes: []uint64{1, 2, 3},
			blockToPods: map[uint64][]string{
				1: {"pod1", "pod2"},
				2: {"pod3"}, // Different pods, so all original pods drop out
				3: {"pod3"},
			},
			expected: map[string]int{
				"pod1": 33, // 1/3 * 100 = 33.33... -> 33
				"pod2": 33, // 1/3 * 100 = 33.33... -> 33
			},
			description: "Should handle all pods dropping out after first block",
		},
		{
			name:        "Single block, multiple pods",
			blockHashes: []uint64{1},
			blockToPods: map[uint64][]string{
				1: {"pod1", "pod2", "pod3"},
			},
			expected: map[string]int{
				"pod1": 100, // 1/1 * 100
				"pod2": 100, // 1/1 * 100
				"pod3": 100, // 1/1 * 100
			},
			description: "Should give 100% score for single block matches",
		},
		{
			name:        "Fractional scores",
			blockHashes: []uint64{1, 2, 3},
			blockToPods: map[uint64][]string{
				1: {"pod1"},
				2: {"pod1"},
				// pod1 missing block 3
			},
			expected: map[string]int{
				"pod1": 66, // 2/3 * 100 = 66.666... -> 66
			},
			description: "Should handle fractional scores correctly",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, _ := plugin.calculatePodScores(tt.blockHashes, tt.blockToPods)

			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("Expected %v, got %v", tt.expected, result)
			}
		})
	}
}

// TestKVCache_TokenizeWithChatTemplate_Advanced_Core has been removed as the tokenizeWithChatTemplate
// method has been moved to the tokenization package.

// Test KVCacheAwareBlock String method with various inputs
func TestKVCacheAwareBlock_String_Advanced_Core(t *testing.T) {
	tests := []struct {
		name     string
		block    KVCacheAwareBlock
		prefix   string
		expected string
	}{
		{
			name: "Normal case",
			block: KVCacheAwareBlock{
				ModelName: "test-model",
				ChunkHash: 12345,
			},
			prefix:   "prefix:",
			expected: "prefix:test-model@12345",
		},
		{
			name: "Empty prefix",
			block: KVCacheAwareBlock{
				ModelName: "test-model",
				ChunkHash: 12345,
			},
			prefix:   "",
			expected: "test-model@12345",
		},
		{
			name: "Model name with special characters",
			block: KVCacheAwareBlock{
				ModelName: "deepseek-ai/DeepSeek-R1-Distill-Qwen-7B",
				ChunkHash: 9876543210,
			},
			prefix:   "matrix:kv:block:",
			expected: "matrix:kv:block:deepseek-ai/DeepSeek-R1-Distill-Qwen-7B@9876543210",
		},
		{
			name: "Zero hash",
			block: KVCacheAwareBlock{
				ModelName: "test-model",
				ChunkHash: 0,
			},
			prefix:   "prefix:",
			expected: "prefix:test-model@0",
		},
		{
			name: "Maximum hash value",
			block: KVCacheAwareBlock{
				ModelName: "test-model",
				ChunkHash: 0x7FFFFFFFFFFFFFFF, // Max positive int64
			},
			prefix:   "prefix:",
			expected: "prefix:test-model@9223372036854775807",
		},
		{
			name: "Empty model name",
			block: KVCacheAwareBlock{
				ModelName: "",
				ChunkHash: 12345,
			},
			prefix:   "prefix:",
			expected: "prefix:@12345",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.block.String(tt.prefix)
			if result != tt.expected {
				t.Errorf("Expected %s, got %s", tt.expected, result)
			}
		})
	}
}

// Test error handling and edge cases in Score method
func TestKVCacheAware_Score_ErrorHandling_Core(t *testing.T) {
	pods := createTestPods("pod1", "pod2")

	tests := []struct {
		name        string
		context     *framework.Context
		setupPlugin func() *KVCacheAware
		description string
	}{
		{
			name: "Nil context",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Text: "Hello",
				},
			},
			setupPlugin: func() *KVCacheAware {
				return &KVCacheAware{
					name:             KVCacheAwarePluginName,
					maxBlocksToMatch: 128,
					keyPrefix:        kvCacheKeyPrefix,
					processor:        &TokenBlockProcessor{blockSize: 128},
				}
			},
			description: "Should handle normal case without panic",
		},
		{
			name: "Very small maxBlocksToMatch",
			context: &framework.Context{
				UpstreamModel: "test-model",
				Prompt: &common.ChatMessage{
					Text: "Hello world this is a longer text",
				},
			},
			setupPlugin: func() *KVCacheAware {
				return &KVCacheAware{
					name:             KVCacheAwarePluginName,
					maxBlocksToMatch: 1, // Very small limit
					keyPrefix:        kvCacheKeyPrefix,
					processor:        &TokenBlockProcessor{blockSize: 1}, // Small blocks
				}
			},
			description: "Should handle small maxBlocksToMatch limit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := tt.setupPlugin()

			// This should not panic
			result := plugin.Score(tt.context, pods)

			// Verify no panic and any returned scores are within bounds.
			for pod, score := range result {
				if score < 0 {
					t.Errorf("Score should be non-negative, got %d for pod %s", score, pod.Pod.Name)
				}
				if score > 100 {
					t.Errorf("Score should not exceed 100, got %d for pod %s", score, pod.Pod.Name)
				}
			}
		})
	}
}

// Test binary conversion logic in normalizeAndTokenizePrompt
func TestKVCacheAware_BinaryConversion_Core(t *testing.T) {
	tests := []struct {
		name        string
		inputBytes  []byte
		expected    []uint32
		description string
	}{
		{
			name:        "Empty bytes",
			inputBytes:  []byte{},
			expected:    []uint32{},
			description: "Should handle empty byte array",
		},
		{
			name:        "Single token",
			inputBytes:  []byte{0, 0, 0, 1},
			expected:    []uint32{1},
			description: "Should convert single token correctly",
		},
		{
			name:        "Multiple tokens",
			inputBytes:  []byte{0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0, 3},
			expected:    []uint32{1, 2, 3},
			description: "Should convert multiple tokens correctly",
		},
		{
			name:        "Large token values",
			inputBytes:  []byte{0xFF, 0xFF, 0xFF, 0xFF, 0x7F, 0xFF, 0xFF, 0xFF},
			expected:    []uint32{4294967295, 2147483647},
			description: "Should handle large token values",
		},
		{
			name:        "Incomplete last token (should be ignored)",
			inputBytes:  []byte{0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}, // Missing last byte
			expected:    []uint32{1, 2},
			description: "Should ignore incomplete tokens",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Simulate the binary conversion logic from normalizeAndTokenizePrompt
			tokens32 := make([]uint32, len(tt.inputBytes)/4)
			for i := 0; i < len(tokens32); i++ {
				tokens32[i] = binary.BigEndian.Uint32(tt.inputBytes[i*4 : (i+1)*4])
			}

			if !reflect.DeepEqual(tokens32, tt.expected) {
				t.Errorf("Expected %v, got %v", tt.expected, tokens32)
			}
		})
	}
}

// Test hash collision resistance and distribution
func TestComputeStandardizedHash_Distribution_Core(t *testing.T) {
	tests := []struct {
		name        string
		testFunc    func(t *testing.T)
		description string
	}{
		{
			name: "Different sequences produce different hashes",
			testFunc: func(t *testing.T) {
				sequences := [][]uint32{
					{1, 2, 3},
					{1, 2, 4},
					{1, 3, 3},
					{2, 2, 3},
					{3, 2, 1},
				}

				hashes := make([]uint64, len(sequences))
				for i, seq := range sequences {
					hashes[i] = computeStandardizedHash(seq)
				}

				// Check for uniqueness
				seen := make(map[uint64]bool)
				for i, hash := range hashes {
					if seen[hash] {
						t.Errorf("Hash collision detected for sequence %d: %v", i, sequences[i])
					}
					seen[hash] = true
				}
			},
			description: "Should produce unique hashes for different sequences",
		},
		{
			name: "Order matters",
			testFunc: func(t *testing.T) {
				seq1 := []uint32{1, 2, 3}
				seq2 := []uint32{3, 2, 1}

				hash1 := computeStandardizedHash(seq1)
				hash2 := computeStandardizedHash(seq2)

				if hash1 == hash2 {
					t.Error("Different order should produce different hashes")
				}
			},
			description: "Should produce different hashes for different orders",
		},
		{
			name: "Hash distribution",
			testFunc: func(t *testing.T) {
				// Generate many different sequences and check hash distribution
				hashes := make([]uint64, 100)
				for i := 0; i < 100; i++ {
					seq := []uint32{uint32(i), uint32(i + 1), uint32(i + 2)}
					hashes[i] = computeStandardizedHash(seq)
				}

				// Check that hashes are distributed (not all in same range)
				lowCount := 0
				highCount := 0
				midPoint := uint64(0x3FFFFFFFFFFFFFFF) // Half of max positive value

				for _, hash := range hashes {
					if hash < midPoint {
						lowCount++
					} else {
						highCount++
					}
				}

				// Expect some distribution (not all in one half)
				if lowCount == 0 || highCount == 0 {
					t.Errorf("Poor hash distribution: low=%d, high=%d", lowCount, highCount)
				}
			},
			description: "Should have good hash distribution",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.testFunc(t)
		})
	}
}

// Test concurrent access safety (basic test)
func TestKVCacheAware_Concurrency_Core(t *testing.T) {
	plugin := &KVCacheAware{
		name:             KVCacheAwarePluginName,
		maxBlocksToMatch: 128,
		keyPrefix:        kvCacheKeyPrefix,
		processor:        &TokenBlockProcessor{blockSize: 4},
	}

	pods := createTestPods("pod1", "pod2")
	ctx := &framework.Context{
		UpstreamModel: "",
		Prompt: &common.ChatMessage{
			Text: "",
		},
	}

	// Run multiple goroutines calling Score method
	done := make(chan bool, 10)
	for i := 0; i < 10; i++ {
		go func() {
			defer func() { done <- true }()
			_ = plugin.Score(ctx, pods)
		}()
	}

	// Wait for all goroutines to complete
	for i := 0; i < 10; i++ {
		<-done
	}
}

// Test Name method
func TestKVCacheAware_Name_Core(t *testing.T) {
	plugin := &KVCacheAware{
		name: KVCacheAwarePluginName,
	}

	if plugin.Name() != KVCacheAwarePluginName {
		t.Errorf("Expected name %s, got %s", KVCacheAwarePluginName, plugin.Name())
	}

	// Test with custom name
	customPlugin := &KVCacheAware{
		name: "custom-kvcache-aware",
	}

	if customPlugin.Name() != "custom-kvcache-aware" {
		t.Errorf("Expected name custom-kvcache-aware, got %s", customPlugin.Name())
	}
}

// Test comprehensive integration scenarios
func TestKVCacheAware_Integration_Comprehensive_Core(t *testing.T) {
	tests := []struct {
		name        string
		description string
		testFunc    func(t *testing.T)
	}{
		{
			name:        "Complete workflow simulation",
			description: "Simulate complete KV cache workflow",
			testFunc: func(t *testing.T) {
				// Create plugin with realistic configuration
				plugin := &KVCacheAware{
					name:             KVCacheAwarePluginName,
					maxBlocksToMatch: 10,
					keyPrefix:        kvCacheKeyPrefix,
					processor:        &TokenBlockProcessor{blockSize: 8},
				}

				// Test token processing pipeline
				tokens := []uint32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
				blockHashes := plugin.processor.TokensToBlockHashes(tokens, 100)

				if len(blockHashes) != 2 {
					t.Errorf("Expected 2 blocks, got %d", len(blockHashes))
				}

				// Test block key generation
				for i, hash := range blockHashes {
					block := KVCacheAwareBlock{ModelName: "test-model", ChunkHash: hash}
					key := block.String(plugin.keyPrefix)
					expectedPrefix := plugin.keyPrefix + "test-model@"
					if !strings.HasPrefix(key, expectedPrefix) {
						t.Errorf("Block %d key should start with %s, got %s", i, expectedPrefix, key)
					}
				}

				// Test score calculation
				blockToPods := map[uint64][]string{
					blockHashes[0]: {"pod1", "pod2"},
					blockHashes[1]: {"pod1"},
				}

				scores, _ := plugin.calculatePodScores(blockHashes, blockToPods)
				expectedScores := map[string]int{
					"pod1": 100, // 2/2 * 100
					"pod2": 50,  // 1/2 * 100
				}

				if !reflect.DeepEqual(scores, expectedScores) {
					t.Errorf("Expected scores %v, got %v", expectedScores, scores)
				}
			},
		},
		{
			name:        "Stress test with large data",
			description: "Test with large token sequences and many blocks",
			testFunc: func(t *testing.T) {
				plugin := &KVCacheAware{
					processor: &TokenBlockProcessor{blockSize: 10},
				}

				// Generate large token sequence
				tokens := make([]uint32, 1000)
				for i := range tokens {
					tokens[i] = uint32(i % 256) // Vary tokens to avoid identical blocks
				}

				start := time.Now()
				blockHashes := plugin.processor.TokensToBlockHashes(tokens, 1000)
				duration := time.Since(start)

				expectedBlocks := 100 // 1000 / 10
				if len(blockHashes) != expectedBlocks {
					t.Errorf("Expected %d blocks, got %d", expectedBlocks, len(blockHashes))
				}

				// Performance check
				if duration > time.Second {
					t.Errorf("Processing took too long: %v", duration)
				}

				// Verify all hashes are unique
				seen := make(map[uint64]bool)
				for i, hash := range blockHashes {
					if seen[hash] {
						t.Errorf("Duplicate hash found at index %d: %d", i, hash)
					}
					seen[hash] = true
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.testFunc(t)
		})
	}
}

func TestKVCacheAware_ScoreMetrics_TokenizeError(t *testing.T) {
	plugin := &KVCacheAware{
		name:             KVCacheAwarePluginName,
		maxBlocksToMatch: 128,
		keyPrefix:        kvCacheKeyPrefix,
		processor:        &TokenBlockProcessor{blockSize: 128},
		// tokenizerManager nil -> normalizeAndTokenizePrompt returns an error
	}

	const model = "kvmetrics-tokenize-error"
	recorder := metrics.NewRequestMetricsRecorder(metrics.DefaultMetrics, model, "/v1/chat/completions")
	ctx := &framework.Context{
		UpstreamModel:   model,
		Prompt:          &common.ChatMessage{Text: "hello world"},
		MetricsRecorder: recorder,
	}

	before := counterValue(t, &metrics.DefaultMetrics.KVCacheErrorsTotal, model, metrics.StageTokenize)
	plugin.Score(ctx, createTestPods("pod1"))
	if got := counterValue(t, &metrics.DefaultMetrics.KVCacheErrorsTotal, model, metrics.StageTokenize) - before; got != 1 {
		t.Errorf("kvcache tokenize errors delta = %v, want 1", got)
	}
}

// TestComputeStandardizedHashMultiModal pins the hashes of blocks holding
// media. The runtime sidecar asserts the same values for the blocks the engine
// reports, so the router and the sidecar agree on them.
func TestComputeStandardizedHashMultiModal(t *testing.T) {
	assert.Equal(t, uint64(619686922261892976), computeStandardizedHash([]uint32{1, 2, 9, 9}, multiModalBlockKey{identifier: "content:abc", offset: 2}))
	assert.Equal(t, uint64(8783969653476926990), computeStandardizedHash([]uint32{9, 9, 3, 4}, multiModalBlockKey{identifier: "content:abc", offset: -2}))
	assert.Equal(t, uint64(4363586767729316969), computeStandardizedHash([]uint32{9, 9, 8, 8},
		multiModalBlockKey{identifier: "content:abc", offset: -2},
		multiModalBlockKey{identifier: "uuid:x", offset: 2}))
	parent := uint64(619686922261892976)
	assert.Equal(t, uint64(5160667819634252354), computeStandardizedHashWithParent([]uint32{9, 9, 3, 4}, &parent,
		multiModalBlockKey{identifier: "content:abc", offset: -2}))
}

func TestTokenBlockProcessor_MultiModalTokensToBlockHashes(t *testing.T) {
	processor := &TokenBlockProcessor{blockSize: 4}
	// An image spans tokens [2, 6) and an audio clip [8, 10).
	tokens := []uint32{1, 2, 9, 9, 9, 9, 3, 4, 7, 7, 5}
	media := []tokenization.MultiModalPlaceholder{
		{Identifier: "image", Offset: 2, Length: 4},
		{Identifier: "audio", Offset: 8, Length: 2},
	}
	first := computeStandardizedHash(tokens[0:4], multiModalBlockKey{identifier: "image", offset: 2})
	want := []uint64{
		first,
		computeStandardizedHashWithParent(tokens[4:8], &first, multiModalBlockKey{identifier: "image", offset: -2}),
		// The short last block is hashed without its parent, as in TokensToBlockHashes.
		computeStandardizedHash(tokens[8:11], multiModalBlockKey{identifier: "audio", offset: 0}),
	}
	assert.Equal(t, want, processor.MultiModalTokensToBlockHashes(tokens, media, 100))
	assert.Equal(t, want[:2], processor.MultiModalTokensToBlockHashes(tokens, media, 2))
	assert.Equal(t, processor.TokensToBlockHashes(tokens, 100), processor.MultiModalTokensToBlockHashes(tokens, nil, 100))
}

func TestKVCacheAware_ScoreMultiModal(t *testing.T) {
	// The fake engine renders every prompt into an image of 4 placeholder
	// tokens after 2 text tokens, identified by the image URL.
	var renderBody map[string]interface{}
	var renderStatus int
	var renders atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		renders.Add(1)
		if r.URL.Path != "/v1/chat/completions/render" || renderStatus != http.StatusOK {
			http.Error(w, "render disabled", http.StatusForbidden)
			return
		}
		renderBody = nil
		_ = json.NewDecoder(r.Body).Decode(&renderBody)
		messages, _ := renderBody["messages"].([]interface{})
		content, _ := messages[0].(map[string]interface{})["content"].([]interface{})
		url := content[0].(map[string]interface{})["image_url"].(map[string]interface{})["url"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"token_ids":[1,2,9,9,9,9,3,4],"features":{"mm_hashes":{"image":["content:%s"]},`+
			`"mm_placeholders":{"image":[{"offset":2,"length":4}]}}}`, url)
	}))
	defer engine.Close()

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer redisClient.Close()

	const model = "kvcache-multimodal"
	newPod := func(name, engineType string) *datastore.PodInfo {
		return datastore.NewPodInfo(&v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Status:     v1.PodStatus{PodIP: "127.0.0.1"},
		}, engineType)
	}
	vllmPod := newPod("vllm-pod", tokenization.EngineVLLM)
	// The blocks the runtime reports for the cat image, hashed independently
	// of MultiModalTokensToBlockHashes.
	firstBlock := computeStandardizedHash([]uint32{1, 2, 9, 9}, multiModalBlockKey{identifier: "content:cat", offset: 2})
	for _, hash := range []uint64{
		firstBlock,
		computeStandardizedHashWithParent([]uint32{9, 9, 3, 4}, &firstBlock, multiModalBlockKey{identifier: "content:cat", offset: -2}),
	} {
		key := KVCacheAwareBlock{ModelName: model, ChunkHash: hash}.String(kvCacheKeyPrefix)
		require.NoError(t, redisClient.HSet(context.Background(), key, "vllm-pod.ns", time.Now().Unix()).Err())
	}

	plugin := &KVCacheAware{
		name:             KVCacheAwarePluginName,
		maxBlocksToMatch: 128,
		keyPrefix:        kvCacheKeyPrefix,
		redisClient:      redisClient,
		processor:        &TokenBlockProcessor{blockSize: 4},
		tokenizerManager: tokenization.NewTokenizerManager(tokenization.TokenizerManagerConfig{
			EndpointPorts: map[string]int{tokenization.EngineVLLM: engine.Listener.Addr().(*net.TCPAddr).Port},
		}),
	}
	recorder := metrics.NewRequestMetricsRecorder(metrics.DefaultMetrics, model, "/v1/chat/completions")
	newContext := func(image string) *framework.Context {
		return &framework.Context{
			UpstreamModel: model,
			Prompt: &common.ChatMessage{Messages: []common.Message{{
				Role:       "user",
				Content:    "What is in this image?",
				MultiModal: []common.MultiModalItem{{Modality: common.ModalityImage, Hash: 1}},
				ContentParts: []map[string]interface{}{
					{"type": "image_url", "image_url": map[string]interface{}{"url": image}},
					{"type": "text", "text": "What is in this image?"},
				},
			}}},
			MetricsRecorder: recorder,
		}
	}
	score := func(image string, pods ...*datastore.PodInfo) map[*datastore.PodInfo]int {
		return plugin.Score(newContext(image), pods)
	}

	t.Run("same media matches", func(t *testing.T) {
		renderStatus = http.StatusOK
		assert.Equal(t, map[*datastore.PodInfo]int{vllmPod: 100}, score("cat", vllmPod))
		assert.Equal(t, "none", renderBody["mm_payload"])
		assert.Equal(t, model, renderBody["model"])
	})

	t.Run("same tokens with other media do not match", func(t *testing.T) {
		renderStatus = http.StatusOK
		assert.Empty(t, score("dog", vllmPod))
	})

	t.Run("no vLLM pod to render on is a tokenize error", func(t *testing.T) {
		renderStatus = http.StatusOK
		before := counterValue(t, &metrics.DefaultMetrics.KVCacheErrorsTotal, model, metrics.StageTokenize)
		assert.Nil(t, score("cat", newPod("sglang-pod", tokenization.EngineSGLang)))
		assert.Equal(t, 1.0, counterValue(t, &metrics.DefaultMetrics.KVCacheErrorsTotal, model, metrics.StageTokenize)-before)
	})

	t.Run("render failure is a tokenize error", func(t *testing.T) {
		renderStatus = http.StatusForbidden
		before := counterValue(t, &metrics.DefaultMetrics.KVCacheErrorsTotal, model, metrics.StageTokenize)
		assert.Nil(t, score("cat", vllmPod))
		assert.Equal(t, 1.0, counterValue(t, &metrics.DefaultMetrics.KVCacheErrorsTotal, model, metrics.StageTokenize)-before)
	})

	t.Run("the prompt is rendered once per request", func(t *testing.T) {
		// PD scheduling scores decode pods, then the prefill pods of several
		// decode candidates, with one context.
		for _, status := range []int{http.StatusOK, http.StatusForbidden} {
			renderStatus = status
			ctx := newContext("cat")
			before := renders.Load()
			first := plugin.Score(ctx, []*datastore.PodInfo{vllmPod})
			assert.Equal(t, first, plugin.Score(ctx, []*datastore.PodInfo{vllmPod}))
			assert.Equal(t, int32(1), renders.Load()-before, "status %d", status)
		}
	})
}

func TestKVCacheAware_CalculatePodScoresAndMatch_LongestMatch(t *testing.T) {
	plugin := &KVCacheAware{}
	blockHashes := []uint64{1, 2, 3, 4}
	blockToPods := map[uint64][]string{
		1: {"pod1", "pod2"},
		2: {"pod1", "pod2"},
		3: {"pod1"},
		4: {"pod1"},
	}
	scores, longest := plugin.calculatePodScores(blockHashes, blockToPods)
	if scores["pod1"] != 100 {
		t.Errorf("pod1 score = %d, want 100", scores["pod1"])
	}
	if longest != 4 {
		t.Errorf("longest match = %d, want 4", longest)
	}
}
func TestKVCacheAware_CandidateFilteringRestrictsLongestMatch(t *testing.T) {
	plugin := &KVCacheAware{}
	blockHashes := []uint64{10, 20, 30, 40}
	// pod3 (not a candidate) holds all 4 blocks; candidate pod1 holds only the first 2.
	blockToPods := map[uint64][]string{
		10: {"pod1", "pod3"},
		20: {"pod1", "pod3"},
		30: {"pod3"},
		40: {"pod3"},
	}

	if _, clusterLongest := plugin.calculatePodScores(blockHashes, blockToPods); clusterLongest != 4 {
		t.Fatalf("unfiltered longestMatch = %d, want 4 (inflated by non-candidate pod3)", clusterLongest)
	}

	// After Score() filters to candidates {pod1, pod2}, pod3 is gone and blocks 30/40 drop out.
	candidateScoped := map[uint64][]string{
		10: {"pod1"},
		20: {"pod1"},
	}
	if _, candidateLongest := plugin.calculatePodScores(blockHashes, candidateScoped); candidateLongest != 2 {
		t.Errorf("candidate-restricted longestMatch = %d, want 2 (pod1 holds only the first 2 blocks)", candidateLongest)
	}
}

// startedPod builds a candidate whose containers report the given start times. A nil entry
// stands for a container that is not running.
func startedPod(name, namespace string, starts ...*time.Time) *datastore.PodInfo {
	statuses := make([]v1.ContainerStatus, 0, len(starts))
	for _, at := range starts {
		cs := v1.ContainerStatus{}
		if at != nil {
			cs.State.Running = &v1.ContainerStateRunning{StartedAt: metav1.NewTime(*at)}
		}
		statuses = append(statuses, cs)
	}
	return &datastore.PodInfo{
		Pod: &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Status:     v1.PodStatus{ContainerStatuses: statuses},
		},
	}
}

func TestPodLastContainerStartUnix(t *testing.T) {
	older := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	newer := time.Now().Add(-time.Minute).Truncate(time.Second)

	tests := []struct {
		name string
		pod  *v1.Pod
		want int64
	}{
		{name: "nil pod", pod: nil, want: 0},
		{name: "no container statuses", pod: &v1.Pod{}, want: 0},
		{
			name: "single running container",
			pod:  startedPod("p", "ns", &older).Pod,
			want: older.Unix(),
		},
		{
			// A sidecar restart moves this forward even though the engine did not restart.
			name: "newest start across containers wins",
			pod:  startedPod("p", "ns", &older, &newer).Pod,
			want: newer.Unix(),
		},
		{
			name: "container that is not running is ignored",
			pod:  startedPod("p", "ns", &older, nil).Pod,
			want: older.Unix(),
		},
		{
			name: "no running container",
			pod:  startedPod("p", "ns", nil).Pod,
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := podLastContainerStartUnix(tt.pod); got != tt.want {
				t.Errorf("podLastContainerStartUnix() = %d, want %d", got, tt.want)
			}
		})
	}
}

// Readiness flaps without a restart must not be mistaken for one, otherwise ownership that is
// still valid gets discarded and a warm pod is treated as cold.
func TestPodLastContainerStartUnixIgnoresReadinessFlap(t *testing.T) {
	started := time.Now().Add(-time.Hour).Truncate(time.Second)
	flapped := time.Now().Add(-time.Minute)

	pod := startedPod("p", "ns", &started).Pod
	pod.Status.Conditions = []v1.PodCondition{{
		Type:               v1.PodReady,
		Status:             v1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(flapped),
	}}

	if got := podLastContainerStartUnix(pod); got != started.Unix() {
		t.Errorf("readiness transition leaked into the restart signal: got %d, want %d", got, started.Unix())
	}
}

func TestOwnerStartTimes(t *testing.T) {
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	other := time.Now().Add(-time.Hour).Truncate(time.Second)

	// The same pod name in two namespaces must stay distinct.
	got := ownerStartTimes([]*datastore.PodInfo{
		startedPod("pod-1", "ns-a", &at),
		startedPod("pod-1", "ns-b", &other),
		startedPod("pod-2", "ns-a", nil),
	})

	want := map[string]int64{
		"pod-1.ns-a": at.Unix(),
		"pod-1.ns-b": other.Unix(),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ownerStartTimes() = %v, want %v", got, want)
	}
}

func TestFreshOwners(t *testing.T) {
	const startedAt = int64(1000)

	tests := []struct {
		name           string
		entries        map[string]string
		ownerStartedAt map[string]int64
		want           []string
	}{
		{
			name:           "ownership written before the restart is dropped",
			entries:        map[string]string{"pod-1.default": "999"},
			ownerStartedAt: map[string]int64{"pod-1.default": startedAt},
			want:           []string{},
		},
		{
			name:           "ownership written after the restart is kept",
			entries:        map[string]string{"pod-1.default": "1001"},
			ownerStartedAt: map[string]int64{"pod-1.default": startedAt},
			want:           []string{"pod-1.default"},
		},
		{
			// Both timestamps are second-truncated, so a write in the restart's own second may
			// have preceded it. Dropping costs a cache miss; keeping can route to a lost cache.
			name:           "ownership written in the restart's second is dropped",
			entries:        map[string]string{"pod-1.default": "1000"},
			ownerStartedAt: map[string]int64{"pod-1.default": startedAt},
			want:           []string{},
		},
		{
			name:           "untracked owner is kept",
			entries:        map[string]string{"pod-2.default": "1"},
			ownerStartedAt: map[string]int64{"pod-1.default": startedAt},
			want:           []string{"pod-2.default"},
		},
		{
			name:           "unparsable timestamp is kept",
			entries:        map[string]string{"pod-1.default": "not-a-number"},
			ownerStartedAt: map[string]int64{"pod-1.default": startedAt},
			want:           []string{"pod-1.default"},
		},
		{
			// Identical names in different namespaces must not share a start time.
			name:           "same name in another namespace is unaffected",
			entries:        map[string]string{"pod-1.other": "999"},
			ownerStartedAt: map[string]int64{"pod-1.default": startedAt},
			want:           []string{"pod-1.other"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := freshOwners(tt.entries, tt.ownerStartedAt)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("freshOwners() = %v, want %v", got, tt.want)
			}
		})
	}
}

// A restarted pod keeps its name and comes back Ready, so candidate filtering cannot drop it
// and its ownership is too recent for gcStaleFields. Only the write timestamp separates the
// pod that still holds the blocks from the one that lost them.
func TestKVCacheAware_QueryRedisForBlocks_DropsOwnershipFromBeforeRestart(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	plugin := &KVCacheAware{keyPrefix: kvCacheKeyPrefix, redisClient: client}

	ctx := context.Background()
	hash := uint64(222)
	key := KVCacheAwareBlock{ModelName: "qwen", ChunkHash: hash}.String(kvCacheKeyPrefix)

	now := time.Now()
	writtenAt := now.Add(-10 * time.Minute)
	restartedAt := now.Add(-5 * time.Minute)
	longRunning := now.Add(-24 * time.Hour)

	if err := client.HSet(ctx, key,
		"restarted.default", fmt.Sprintf("%d", writtenAt.Unix()),
		"stable.default", fmt.Sprintf("%d", writtenAt.Unix()),
	).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	owners := ownerStartTimes([]*datastore.PodInfo{
		startedPod("restarted", "default", &restartedAt),
		startedPod("stable", "default", &longRunning),
	})

	result, err := plugin.queryRedisForBlocks([]uint64{hash}, "qwen", owners)
	if err != nil {
		t.Fatalf("queryRedisForBlocks returned error: %v", err)
	}

	if want := []string{"stable.default"}; !reflect.DeepEqual(result[hash], want) {
		t.Errorf("queryRedisForBlocks() = %v, want %v", result[hash], want)
	}
}

// The restart happened well beyond the GC freshness window, so no timing shortcut can be used
// to skip the check: gcStaleFields scans a bounded slice of the keyspace per tick and may not
// have reached this entry yet.
func TestKVCacheAware_QueryRedisForBlocks_DropsOldOwnershipAfterLongAgoRestart(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer client.Close()

	plugin := &KVCacheAware{keyPrefix: kvCacheKeyPrefix, redisClient: client}

	ctx := context.Background()
	hash := uint64(333)
	key := KVCacheAwareBlock{ModelName: "qwen", ChunkHash: hash}.String(kvCacheKeyPrefix)

	now := time.Now()
	writtenAt := now.Add(-40 * 24 * time.Hour)
	restartedAt := now.Add(-30 * 24 * time.Hour)

	if err := client.HSet(ctx, key, "restarted.default", fmt.Sprintf("%d", writtenAt.Unix())).Err(); err != nil {
		t.Fatalf("failed to seed redis: %v", err)
	}

	owners := ownerStartTimes([]*datastore.PodInfo{startedPod("restarted", "default", &restartedAt)})

	result, err := plugin.queryRedisForBlocks([]uint64{hash}, "qwen", owners)
	if err != nil {
		t.Fatalf("queryRedisForBlocks returned error: %v", err)
	}

	if len(result[hash]) != 0 {
		t.Errorf("stale ownership survived a long-ago restart: got %v, want none", result[hash])
	}
}

// benchPodScoreInput builds a prefix-matching workload: matchFrac of the blocks are held by
// every pod, and the rest by an unrelated pod so the intersection empties there.
func benchPodScoreInput(blocks, pods int, matchFrac float64) ([]uint64, map[uint64][]string) {
	hashes := make([]uint64, blocks)
	blockToPods := make(map[uint64][]string, blocks)
	names := make([]string, pods)
	for p := 0; p < pods; p++ {
		names[p] = fmt.Sprintf("vllm-decode-%d.default", p)
	}
	cut := int(float64(blocks) * matchFrac)
	for b := 0; b < blocks; b++ {
		hashes[b] = uint64(b + 1)
		if b < cut {
			owners := make([]string, pods)
			copy(owners, names)
			blockToPods[hashes[b]] = owners
			continue
		}
		blockToPods[hashes[b]] = []string{"other.default"}
	}
	return hashes, blockToPods
}

// TestKVCacheAware_QueryRedisForBlocks_PipelineErrors is a table-driven test covering three
// pipeline error scenarios for queryRedisForBlocks:
//
//   - partial_wrongtype: one key holds a plain string (WRONGTYPE); HGETALL on that key
//     returns a per-command error. The valid block's owners must be kept and the WRONGTYPE
//     block must be omitted. The function must return nil error (server-side per-key error).
//
//   - complete_outage: Redis is closed before the query. All pipeline commands fail with a
//     connection/EOF error (not a redis.Error). The function must return a non-nil error so
//     Score can call RecordKVCacheError(StageRedis) and log the outage.
//
//   - empty_hit: the queried key does not exist. HGETALL returns an empty map without an
//     error. The function must return an empty result with nil error (genuine cache miss).
func TestKVCacheAware_QueryRedisForBlocks_PipelineErrors(t *testing.T) {
	type setupFunc func(t *testing.T, mr *miniredis.Miniredis, client *redis.Client, ctx context.Context) []uint64

	tests := []struct {
		name       string
		clientOpts func(addr string) *redis.Options // nil → default (just addr)
		closeFirst bool                             // close miniredis before the query
		setup      setupFunc                        // nil → no data seeded
		wantErr    bool
		check      func(t *testing.T, result map[uint64][]string)
	}{
		{
			name: "partial_wrongtype_keeps_valid_blocks",
			setup: func(t *testing.T, _ *miniredis.Miniredis, client *redis.Client, ctx context.Context) []uint64 {
				t.Helper()
				goodHash := uint64(1001)
				badHash := uint64(1002)
				goodKey := KVCacheAwareBlock{ModelName: "m", ChunkHash: goodHash}.String(kvCacheKeyPrefix)
				badKey := KVCacheAwareBlock{ModelName: "m", ChunkHash: badHash}.String(kvCacheKeyPrefix)
				now := fmt.Sprintf("%d", time.Now().Unix())
				if err := client.HSet(ctx, goodKey, "pod-ok.default", now).Err(); err != nil {
					t.Fatalf("HSet goodKey: %v", err)
				}
				// Plain string under badKey forces HGETALL to return WRONGTYPE.
				if err := client.Set(ctx, badKey, "not-a-hash", 0).Err(); err != nil {
					t.Fatalf("Set badKey: %v", err)
				}
				return []uint64{goodHash, badHash}
			},
			wantErr: false,
			check: func(t *testing.T, result map[uint64][]string) {
				t.Helper()
				if len(result[1001]) == 0 {
					t.Errorf("expected pod-ok.default in goodHash(1001) result, got empty")
				}
				if len(result[1002]) != 0 {
					t.Errorf("expected no results for WRONGTYPE key (1002), got %v", result[1002])
				}
			},
		},
		{
			name:       "complete_outage_returns_error",
			closeFirst: true,
			clientOpts: func(addr string) *redis.Options {
				return &redis.Options{
					Addr:        addr,
					DialTimeout: 50 * time.Millisecond,
					ReadTimeout: 50 * time.Millisecond,
				}
			},
			setup: func(_ *testing.T, _ *miniredis.Miniredis, _ *redis.Client, _ context.Context) []uint64 {
				return []uint64{9999}
			},
			wantErr: true,
		},
		{
			name: "empty_hit_returns_empty_no_error",
			setup: func(_ *testing.T, _ *miniredis.Miniredis, _ *redis.Client, _ context.Context) []uint64 {
				// No data seeded — HGETALL on a missing key returns an empty map, not redis.Nil.
				return []uint64{8888}
			},
			wantErr: false,
			check: func(t *testing.T, result map[uint64][]string) {
				t.Helper()
				if len(result) != 0 {
					t.Errorf("expected empty result for missing key, got %v", result)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mr, err := miniredis.Run()
			if err != nil {
				t.Fatalf("miniredis.Run: %v", err)
			}
			addr := mr.Addr() // capture before any Close()
			if tt.closeFirst {
				mr.Close()
			} else {
				defer mr.Close()
			}

			opts := &redis.Options{Addr: addr}
			if tt.clientOpts != nil {
				opts = tt.clientOpts(addr)
			}
			client := redis.NewClient(opts)
			defer client.Close()

			ctx := context.Background()
			var hashes []uint64
			if tt.setup != nil {
				hashes = tt.setup(t, mr, client, ctx)
			}

			plugin := &KVCacheAware{keyPrefix: kvCacheKeyPrefix, redisClient: client}
			result, err := plugin.queryRedisForBlocks(hashes, "m", nil)

			if tt.wantErr && err == nil {
				t.Errorf("expected non-nil error, got nil (result=%v)", result)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("expected nil error, got %v", err)
			}
			if tt.check != nil {
				tt.check(t, result)
			}
		})
	}
}

func BenchmarkCalculatePodScores(b *testing.B) {
	cases := []struct {
		pods      int
		matchFrac float64
	}{
		{2, 1.0},
		{8, 1.0},
		{32, 1.0},
		{8, 0.3},
		{32, 0.3},
	}

	for _, c := range cases {
		name := fmt.Sprintf("blocks=%d/pods=%d/match=%.0f%%", defaultMaxBlocksToMatch, c.pods, c.matchFrac*100)
		b.Run(name, func(b *testing.B) {
			blockHashes, blockToPods := benchPodScoreInput(defaultMaxBlocksToMatch, c.pods, c.matchFrac)
			plugin := &KVCacheAware{}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				plugin.calculatePodScores(blockHashes, blockToPods)
			}
		})
	}
}

func TestKVCacheAware_Close(t *testing.T) {
	t.Run("memory mode stops workers and unregisters", func(t *testing.T) {
		store := datastore.New()
		meta, ok := GetPlugin(KVCacheAwarePluginName)
		if !ok {
			t.Fatalf("plugin %s not registered", KVCacheAwarePluginName)
		}
		plugin, err := meta.NewScore(BuildContext{Store: store, Args: runtime.RawExtension{
			Raw: []byte(`{"indexMode": "memory"}`),
		}})
		if err != nil {
			t.Fatalf("failed to create kvcache-aware plugin: %v", err)
		}
		kv := plugin.(*KVCacheAware)
		if kv.modeStop == nil {
			t.Fatal("memory mode must have started its workers")
		}

		if err := kv.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		if kv.modeStop != nil {
			t.Error("Close must clear the stop hook")
		}
		if err := kv.Close(); err != nil {
			t.Errorf("Close must be idempotent, got error %v", err)
		}
	})

	t.Run("redis mode closes its client", func(t *testing.T) {
		mr, err := miniredis.Run()
		if err != nil {
			t.Fatalf("failed to start miniredis: %v", err)
		}
		defer mr.Close()

		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		kv := &KVCacheAware{keyPrefix: kvCacheKeyPrefix, redisClient: client}

		if err := kv.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		// Each chain owns its client; Close must release it.
		if err := client.Ping(context.Background()).Err(); err == nil {
			t.Fatal("Close must close the chain's redis client")
		}
		// Idempotent: closing an already-closed client is tolerated.
		if err := kv.Close(); err != nil {
			t.Errorf("Close must be idempotent, got error %v", err)
		}
	})
}
