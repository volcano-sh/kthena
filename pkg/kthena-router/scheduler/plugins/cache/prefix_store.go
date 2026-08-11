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

package cache

import (
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
)

// hashModelKey represents a composite key combining hash and model name
type hashModelKey struct {
	hash  uint64
	model string
}

const (
	// numShards is the number of shards to use for the modelHashes map.
	// Using a power of 2 can be slightly more efficient for the modulo operation.
	numShards = 32
)

// modelHashesShard holds a shard of the hashes for a specific model.
type modelHashesShard struct {
	mu     sync.RWMutex
	hashes map[uint64]sets.Set[types.NamespacedName]
}

// modelHashes holds the sharded hashes for a specific model.
type modelHashes struct {
	shards [numShards]*modelHashesShard
}

// newModelHashes creates a new sharded modelHashes struct.
func newModelHashes() *modelHashes {
	mh := &modelHashes{}
	for i := 0; i < numShards; i++ {
		mh.shards[i] = &modelHashesShard{
			hashes: make(map[uint64]sets.Set[types.NamespacedName]),
		}
	}
	return mh
}

// getShard returns the appropriate shard for a given hash.
func (mh *modelHashes) getShard(hash uint64) *modelHashesShard {
	return mh.shards[hash%numShards]
}

// ModelPrefixStore manages a three-level map structure for model inference requests
type ModelPrefixStore struct {
	// Mutex to protect the entries map itself
	entriesMu sync.RWMutex
	// map: model -> modelHashes
	entries map[string]*modelHashes

	// Mutex to protect podHashes access
	podHashesMu  sync.RWMutex
	podHashes    map[types.NamespacedName]Cache[hashModelKey, struct{}] // Map of pod to its hash LRU
	topK         int                                                    // Each match returns at most topK pods.
	hashCapacity int                                                    // Capacity for each pod's hash LRU
	store        datastore.Store                                        // Liveness source for Add's registration gate

	// unregisterPodCallback removes the pod-deletion callback; set at construction.
	unregisterPodCallback func()
}

// NewModelPrefixStore creates a new ModelPrefixStore with the specified capacity and topK
func NewModelPrefixStore(store datastore.Store, hashCapacity, topK int) *ModelPrefixStore {
	s := &ModelPrefixStore{
		entries:      make(map[string]*modelHashes),
		podHashes:    make(map[types.NamespacedName]Cache[hashModelKey, struct{}]),
		topK:         topK,
		hashCapacity: hashCapacity,
		store:        store,
	}

	// Register callback for pod deletion
	s.unregisterPodCallback = store.RegisterCallback("Pod", s.onPodDeleted)

	return s
}

// Close unregisters the pod-deletion callback. The hash data stays readable
// for in-flight requests; it just stops tracking pod deletions.
func (s *ModelPrefixStore) Close() error {
	if s.unregisterPodCallback != nil {
		s.unregisterPodCallback()
		s.unregisterPodCallback = nil
	}
	return nil
}

// onPodDeleted is called when a pod is deleted
func (s *ModelPrefixStore) onPodDeleted(data datastore.EventData) {
	if data.EventType != datastore.EventDelete {
		return
	}

	s.podHashesMu.Lock()
	podLRU, exists := s.podHashes[data.Pod]
	if exists {
		delete(s.podHashes, data.Pod)
	}
	s.podHashesMu.Unlock()

	if exists {
		hashByModel := make(map[string][]uint64)
		for _, key := range podLRU.Keys() {
			hashByModel[key.model] = append(hashByModel[key.model], key.hash)
		}
		for model, hashSlice := range hashByModel {
			s.purgeModelHashes(model, hashSlice, data.Pod)
		}
	}
}

// purgeModelHashes removes the pod's entries for the given hashes and drops the model when it
// empties. Shared by pod deletion and Add's undo; must not take podHashesMu.
func (s *ModelPrefixStore) purgeModelHashes(model string, hashes []uint64, nsName types.NamespacedName) {
	s.onHashEvicted(model, hashes, nsName)
	// check whether we need to delete entries
	s.entriesMu.Lock()
	if modelCache, exists := s.entries[model]; exists && isModelHashShardEmpty(modelCache) {
		delete(s.entries, model)
	}
	s.entriesMu.Unlock()
}

func isModelHashShardEmpty(model *modelHashes) bool {
	for _, shard := range model.shards {
		shard.mu.RLock()
		if len(shard.hashes) != 0 {
			shard.mu.RUnlock()
			return false
		}
		shard.mu.RUnlock()
	}
	return true
}

// FindTopMatches finds the topK pods with the longest matching prefixes for given model and hashes.
// Only pods present in the pods argument are considered as candidates.
// It returns a map of NamespacedName to match length for the topK matching pods.
func (s *ModelPrefixStore) FindTopMatches(model string, hashes []uint64, pods []*datastore.PodInfo) map[types.NamespacedName]int {
	s.entriesMu.RLock()
	modelCache, exists := s.entries[model]
	s.entriesMu.RUnlock()

	if !exists {
		return nil
	}

	// Build a set of candidate pods from the pods argument so that only
	// pods in the scheduling candidate pool are returned.
	candidatePods := sets.New[types.NamespacedName]()
	for _, pod := range pods {
		candidatePods.Insert(pod.GetPodNamespacedName())
	}

	matches := make(map[types.NamespacedName]int, s.topK)

	// Start matching from the end of hashes
	// This works because each hash depends on the previous hash in hashPrompt
	for i := len(hashes) - 1; i >= 0; i-- {
		hash := hashes[i]
		shard := modelCache.getShard(hash)
		shard.mu.RLock()
		podSet, exists := shard.hashes[hash]
		if exists {
			// The set is the live map, not a copy; iteration is safe because the shard
			// read lock is held until the loop ends.
			for pod := range podSet {
				// Skip if pod is not in the candidate set or already matched
				if !candidatePods.Has(pod) {
					continue
				}
				if _, alreadyMatched := matches[pod]; alreadyMatched {
					continue
				}

				// If we found a match at position i, we know all previous hashes must match
				// because each hash depends on the previous one in hashPrompt
				matches[pod] = i + 1

				// Return if we have enough matches
				if len(matches) >= s.topK {
					shard.mu.RUnlock()
					return matches
				}
			}
		}
		shard.mu.RUnlock()
	}

	return matches
}

// Add adds new hash->pod mappings to cache, using LRU for eviction
func (s *ModelPrefixStore) Add(model string, hashes []uint64, pod *datastore.PodInfo) {
	nsName := pod.GetPodNamespacedName()

	s.podHashesMu.Lock()
	podLRU, exists := s.podHashes[nsName]
	if !exists {
		// Add runs after the proxied request completes, possibly long after the pod is
		// gone. Re-registering it then would leave entries nothing can evict. The gate is
		// sound because the store removes a pod before dispatching its delete event: a miss
		// here means the purge has fired or will fire.
		if s.store.GetPodInfo(nsName) == nil {
			s.podHashesMu.Unlock()
			return
		}
		var err error
		podLRU, err = NewLRUCache(s.hashCapacity, func(key hashModelKey, value struct{}) {
			// Only capacity-driven evictions reach this callback; pod deletion removes
			// entries via onHashEvicted directly, so this is the right place to count them.
			metrics.DefaultMetrics.RecordPrefixCacheEviction(key.model)
			// Safe to call synchronously: golang-lru v2 runs it outside its own lock, and
			// podLRU.Add() is invoked after shard.mu.Unlock().
			s.onHashEvicted(key.model, []uint64{key.hash}, nsName)
		})
		if err != nil {
			// Only reachable with a non-positive capacity; without the log this would
			// silently disable caching.
			klog.Errorf("ModelPrefixStore: failed to create pod LRU (capacity %d): %v", s.hashCapacity, err)
			s.podHashesMu.Unlock()
			return
		}
		s.podHashes[nsName] = podLRU
	}
	s.podHashesMu.Unlock()

	// Note there could a be case where Add and Evict happen concurrently.
	// The modelHash could be deleted, that does not matter much, since the prefix cache is an approximate cache.
	s.entriesMu.Lock()
	modelCache, exists := s.entries[model]
	if !exists {
		modelCache = newModelHashes()
		s.entries[model] = modelCache
	}
	s.entriesMu.Unlock()

	// Add hashes from the end to the beginning to avoid
	// the situation where a long prefix can be matched but a shorter prefix cannot.
	for i := len(hashes) - 1; i >= 0; i-- {
		hash := hashes[i]
		shard := modelCache.getShard(hash)
		shard.mu.Lock()
		if _, exists := shard.hashes[hash]; !exists {
			shard.hashes[hash] = sets.New[types.NamespacedName]()
		}
		shard.hashes[hash].Insert(nsName)
		shard.mu.Unlock()
		podLRU.Add(hashModelKey{hash: hash, model: model}, struct{}{})
	}

	// A deletion that ran meanwhile purged what it saw, not what we kept inserting, so
	// take ours back out. Pointer compare, not presence: a recreated pod's new LRU is
	// not ours, and mistaking it for ours would leave this call's entries behind.
	s.podHashesMu.RLock()
	current, registered := s.podHashes[nsName]
	s.podHashesMu.RUnlock()
	if !registered || current != podLRU {
		s.purgeModelHashes(model, hashes, nsName)
	}
}

// EntryCount sums the number of (block-hash, pod) entries across all per-pod caches; read by the prefix_cache_entries gauge at scrape time.
func (s *ModelPrefixStore) EntryCount() float64 {
	s.podHashesMu.RLock()
	defer s.podHashesMu.RUnlock()
	total := 0
	for _, podLRU := range s.podHashes {
		total += podLRU.Len()
	}
	return float64(total)
}

// onHashEvicted handles the eviction of a hash from a pod's LRU cache
func (s *ModelPrefixStore) onHashEvicted(model string, hashSlice []uint64, nsName types.NamespacedName) {
	s.entriesMu.RLock()
	modelCache, exists := s.entries[model]
	s.entriesMu.RUnlock()
	if !exists {
		return
	}

	for _, hash := range hashSlice {
		shard := modelCache.getShard(hash)
		shard.mu.Lock()
		if podSet, exists := shard.hashes[hash]; exists {
			podSet.Delete(nsName)
			if podSet.Len() == 0 {
				delete(shard.hashes, hash)
			}
		}
		shard.mu.Unlock()
	}
}
