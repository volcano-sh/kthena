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

package scheduler

import (
	"fmt"
	"hash/fnv"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

// reconcileStripes is the number of striped locks serializing per-profile
// reconcile decisions. The same key always hashes to the same stripe, so one
// profile's read-decide-commit sequence stays atomic; different profiles run
// in parallel unless their hashes collide on a stripe (harmless — they only
// occasionally serialize).
const reconcileStripes = 16

// PluginChainManager builds one plugin chain per SchedulerProfile and
// resolves ModelServer references to them.
type PluginChainManager struct {
	store datastore.Store

	// reconcileLocks serializes build/retire decisions per profile stripe.
	// Every decision reads the current Store state while holding its stripe,
	// so delayed callbacks are harmless and cannot apply an obsolete
	// reference snapshot.
	reconcileLocks [reconcileStripes]sync.Mutex

	// mu guards chains and buildErrs as one unit: a build's commit (record
	// error, or swap chain and drop the previous error) is atomic for
	// readers.
	mu          sync.RWMutex
	chains      map[types.NamespacedName]*PluginChain
	buildErrs   map[types.NamespacedName]error
	globalChain *PluginChain

	// notifyMu guards pendingNotifies: the profiles whose build status
	// changed and still need their ModelServer condition re-reported.
	// statusNotify coalesces the wake; disabled means no wake is ever sent.
	notifyMu             sync.Mutex
	pendingNotifies      map[types.NamespacedName]struct{}
	statusNotify         chan struct{}
	notificationsEnabled atomic.Bool
}

// reconcileStripe returns the stripe serializing decisions for key.
func (m *PluginChainManager) reconcileStripe(key types.NamespacedName) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(key.Namespace))
	h.Write([]byte{0})
	h.Write([]byte(key.Name))
	return &m.reconcileLocks[h.Sum32()%reconcileStripes]
}

// NewPluginChainManager builds the global chain from routerConfig and returns
// a manager ready to serve it and per-profile chains.
func NewPluginChainManager(store datastore.Store, routerConfig *conf.RouterConfiguration) (*PluginChainManager, error) {
	globalChain, err := buildGlobalPluginChain(store, routerConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build global plugin chain: %w", err)
	}

	m := &PluginChainManager{
		store:           store,
		chains:          make(map[types.NamespacedName]*PluginChain),
		buildErrs:       make(map[types.NamespacedName]error),
		pendingNotifies: make(map[types.NamespacedName]struct{}),
		statusNotify:    make(chan struct{}, 1),
		globalChain:     globalChain,
	}
	m.notificationsEnabled.Store(true)
	store.RegisterCallback("SchedulerProfile", m.onProfileEvent)
	store.RegisterCallback("SchedulerProfileReference", m.onProfileReferenceEvent)
	return m, nil
}

// DisableNotifications stops signaling build-status changes; the file source
// only builds chains and nothing would consume them. Must not be called
// concurrently with itself.
func (m *PluginChainManager) DisableNotifications() {
	m.notificationsEnabled.Store(false)
}

// StatusNotify signals that at least one profile's build status changed;
// nothing is sent while notifications are disabled.
func (m *PluginChainManager) StatusNotify() <-chan struct{} {
	return m.statusNotify
}

// TakePendingNotifies returns and clears the profiles whose build status
// changed.
func (m *PluginChainManager) TakePendingNotifies() []types.NamespacedName {
	m.notifyMu.Lock()
	defer m.notifyMu.Unlock()
	if len(m.pendingNotifies) == 0 {
		return nil
	}
	keys := make([]types.NamespacedName, 0, len(m.pendingNotifies))
	for key := range m.pendingNotifies {
		keys = append(keys, key)
	}
	clear(m.pendingNotifies)
	return keys
}

// notifyStatusNotify marks the profile and wakes the reporter; a full channel
// only coalesces the wake, the key is never dropped.
func (m *PluginChainManager) notifyStatusNotify(key types.NamespacedName) {
	if !m.notificationsEnabled.Load() {
		return
	}
	m.notifyMu.Lock()
	m.pendingNotifies[key] = struct{}{}
	m.notifyMu.Unlock()
	select {
	case m.statusNotify <- struct{}{}:
	default:
	}
}

// BuildStatus returns the profile's build outcome: built, or the last build
// error. A failed rebuild is reported even while the previous chain serves.
func (m *PluginChainManager) BuildStatus(key types.NamespacedName) (built bool, buildErr error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err, ok := m.buildErrs[key]; ok {
		return false, err
	}
	_, ok := m.chains[key]
	return ok, nil
}

// onProfileEvent reconciles only this profile. A profile is built only while
// at least one ModelServer references it.
func (m *PluginChainManager) onProfileEvent(data datastore.EventData) {
	key := data.SchedulerProfileKey
	if key.Namespace == "" && key.Name == "" {
		return
	}
	klog.V(4).Infof("SchedulerPluginChain %s: received %s event", key.String(), data.EventType)
	m.reconcileProfile(key, data.EventType != datastore.EventDelete)
}

// onProfileReferenceEvent reconciles the one profile whose reference set
// changed, using its current reference count from Store.
func (m *PluginChainManager) onProfileReferenceEvent(data datastore.EventData) {
	key := data.SchedulerProfileKey
	if key.Namespace == "" && key.Name == "" {
		return
	}
	m.reconcileProfile(key, false)
}

// reconcileProfile makes the cached chain match the current Store state.
// profileChanged is true for Profile add/update events, which must build from
// the new Profile even when a chain or previous build error is already cached.
// Reference events and AcquireProfile pass false to build only on a cache miss.
func (m *PluginChainManager) reconcileProfile(key types.NamespacedName, profileChanged bool) {
	stripe := m.reconcileStripe(key)
	stripe.Lock()
	defer stripe.Unlock()

	profile := m.store.GetSchedulerProfile(key)
	refCount := m.store.GetModelServerCountForSchedulerProfile(key)
	// The profile is gone or unreferenced: drop its cached chain.
	if profile == nil || refCount == 0 {
		m.removeCachedChain(key)
		return
	}

	// A reference event or AcquireProfile (profileChanged == false) only builds
	// on a cache miss; skip when there is already a cached result.
	if !profileChanged && m.hasCachedResult(key) {
		return
	}

	// Skip when the serving chain already matches the current spec, clearing
	// any stale build error.
	if m.keepServingChainIfSpecMatches(key, profile) {
		return
	}
	m.buildAndCommit(key, profile)
}

// removeCachedChain drops key's cached chain and build error, retiring the old
// chain once it is no longer reachable. A no-op when nothing is cached.
func (m *PluginChainManager) removeCachedChain(key types.NamespacedName) {
	if !m.hasCachedResult(key) {
		return
	}
	m.mu.Lock()
	old, hadChain := m.chains[key]
	_, hadErr := m.buildErrs[key]
	delete(m.chains, key)
	delete(m.buildErrs, key)
	m.mu.Unlock()
	// Unreachable once deleted — must retire unconditionally.
	if old != nil {
		old.retire()
	}
	if hadChain || hadErr {
		m.notifyStatusNotify(key)
	}
}

// hasCachedResult reports whether key already has a cached outcome: a built
// chain or a recorded build error.
func (m *PluginChainManager) hasCachedResult(key types.NamespacedName) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, hasChain := m.chains[key]
	_, hasErr := m.buildErrs[key]
	return hasChain || hasErr
}

// keepServingChainIfSpecMatches reports whether profile's spec equals the spec the
// serving chain was built from, clearing any stale build error when it does.
func (m *PluginChainManager) keepServingChainIfSpecMatches(key types.NamespacedName, profile *aiv1alpha1.SchedulerProfile) bool {
	m.mu.RLock()
	chain, hasChain := m.chains[key]
	_, hasErr := m.buildErrs[key]
	m.mu.RUnlock()

	if !hasChain || !reflect.DeepEqual(chain.builtFrom.Spec, profile.Spec) {
		return false
	}
	// The spec matches the serving chain: clear any stale build error.
	if hasErr {
		m.mu.Lock()
		delete(m.buildErrs, key)
		m.mu.Unlock()
		m.notifyStatusNotify(key)
	}
	return true
}

// buildAndCommit builds the profile's chain and commits it (or records the
// build error) if the current Store state still calls for this version, retiring
// the previous chain once it is no longer reachable. The caller holds the stripe
// lock.
func (m *PluginChainManager) buildAndCommit(key types.NamespacedName, profile *aiv1alpha1.SchedulerProfile) {
	chain, err := m.buildChain(profile)
	// Only commit if the current Store state still calls for this version.
	cur := m.store.GetSchedulerProfile(key)
	stillReferenced := m.store.GetModelServerCountForSchedulerProfile(key) > 0
	stale := cur == nil || !reflect.DeepEqual(cur.Spec, profile.Spec) || !stillReferenced
	m.mu.Lock()
	if stale {
		m.mu.Unlock()
		if err == nil {
			chain.retire()
		}
		return
	}
	if err == nil {
		chain.builtFrom = cur
	}
	var retired *PluginChain
	if err != nil {
		m.buildErrs[key] = err
	} else {
		delete(m.buildErrs, key)
		retired = m.chains[key]
		m.chains[key] = chain
	}
	m.mu.Unlock()
	// Same rule: retired unconditionally once removed, no early return
	// between the swap above and here.
	if retired != nil {
		retired.retire()
	}

	if err != nil {
		klog.Warningf("SchedulerPluginChain %s: failed to build plugin chain: %v", key.String(), err)
		m.notifyStatusNotify(key)
		return
	}
	klog.Infof("SchedulerPluginChain %s: chain built (filters: [%s], scores: [%s])",
		key.String(), pluginNames(chain.filters), scorePluginNames(chain.scores))
	m.notifyStatusNotify(key)
}

// buildChain validates the profile's plugins and instantiates the chain.
// Validation is re-run even though the webhook already checked the same
// rules, guarding against webhook/binary version skew or objects written
// while the webhook was down. On failure, already-constructed plugin
// instances are closed so a rejected profile leaks nothing.
func (m *PluginChainManager) buildChain(profile *aiv1alpha1.SchedulerProfile) (chain *PluginChain, buildErr error) {
	var filters []framework.FilterPlugin
	var scores []framework.WeightedScorePlugin
	base := plugins.BuildContext{
		Profile: types.NamespacedName{Namespace: profile.Namespace, Name: profile.Name},
		Store:   m.store,
	}
	//If chain construction fails, close the already constructed plugin instance.
	defer func() {
		if chain == nil {
			closeBuiltPlugins(profile.Namespace+"/"+profile.Name, filters, scores)
		}
	}()

	argsByPlugin := make(map[string]runtime.RawExtension, len(profile.Spec.PluginConfig))
	seenConfig := sets.New[string]()
	for i, pc := range profile.Spec.PluginConfig {
		if !plugins.IsKnownPlugin(pc.Name) {
			return nil, fmt.Errorf("pluginConfig[%d]: unknown plugin %q", i, pc.Name)
		}
		if seenConfig.Has(pc.Name) {
			return nil, fmt.Errorf("pluginConfig[%d]: duplicate plugin %q", i, pc.Name)
		}
		seenConfig.Insert(pc.Name)
		if err := plugins.ValidatePluginArgs(pc.Name, pc.Args); err != nil {
			return nil, fmt.Errorf("pluginConfig[%d] (%s): %w", i, pc.Name, err)
		}
		argsByPlugin[pc.Name] = pc.Args
	}

	seenFilters := sets.New[string]()
	for i, name := range profile.Spec.Plugins.Filter {
		meta, ok := plugins.GetPlugin(name)
		if !ok || meta.NewFilter == nil {
			return nil, fmt.Errorf("plugins.filter[%d]: plugin %q cannot be used as a filter", i, name)
		}
		if seenFilters.Has(name) {
			return nil, fmt.Errorf("plugins.filter[%d]: duplicate plugin %q", i, name)
		}
		seenFilters.Insert(name)
		pluginCtx := base
		pluginCtx.Args = argsByPlugin[name]
		f, err := meta.NewFilter(pluginCtx)
		if err != nil {
			return nil, fmt.Errorf("plugins.filter[%d] (%s): %w", i, name, err)
		}
		if f == nil {
			return nil, fmt.Errorf("plugins.filter[%d] (%s): builder returned nil", i, name)
		}
		filters = append(filters, f)
	}

	seenScores := sets.New[string]()
	enabledScoreNames := make([]string, 0, len(profile.Spec.Plugins.Score))
	for i, pw := range profile.Spec.Plugins.Score {
		meta, ok := plugins.GetPlugin(pw.Name)
		if !ok || meta.NewScore == nil {
			return nil, fmt.Errorf("plugins.score[%d]: plugin %q cannot be used as a score plugin", i, pw.Name)
		}
		if seenScores.Has(pw.Name) {
			return nil, fmt.Errorf("plugins.score[%d]: duplicate plugin %q", i, pw.Name)
		}
		seenScores.Insert(pw.Name)
		if pw.Weight <= 0 {
			return nil, fmt.Errorf("plugins.score[%d] (%s): weight must be greater than 0, got %d", i, pw.Name, pw.Weight)
		}
		pluginCtx := base
		pluginCtx.Args = argsByPlugin[pw.Name]
		sc, err := meta.NewScore(pluginCtx)
		if err != nil {
			return nil, fmt.Errorf("plugins.score[%d] (%s): %w", i, pw.Name, err)
		}
		if sc == nil {
			return nil, fmt.Errorf("plugins.score[%d] (%s): builder returned nil", i, pw.Name)
		}
		scores = append(scores, framework.WeightedScorePlugin{
			Plugin: sc,
			Weight: int(pw.Weight),
		})
		enabledScoreNames = append(enabledScoreNames, pw.Name)
	}

	if err := plugins.ValidateScorePluginCombination(enabledScoreNames); err != nil {
		return nil, fmt.Errorf("plugins.score: %w", err)
	}

	return &PluginChain{
		filters:           filters,
		scores:            scores,
		preScheduleHooks:  getPreScheduleHooks(scores),
		postScheduleHooks: getPostScheduleHooks(scores),
		builtFrom:         profile,
	}, nil
}

// AcquireProfile returns the chain for this ModelServer — its referenced
// profile chain, or the global chain when none is referenced — and marks it
// in use atomically so an already-retired chain is never handed out.
func (m *PluginChainManager) AcquireProfile(ms *aiv1alpha1.ModelServer) (*PluginChain, error) {
	if ms == nil || ms.Spec.TrafficPolicy == nil ||
		ms.Spec.TrafficPolicy.LoadBalancer == nil ||
		ms.Spec.TrafficPolicy.LoadBalancer.SchedulerProfile == nil ||
		*ms.Spec.TrafficPolicy.LoadBalancer.SchedulerProfile == "" {
		if ms != nil {
			klog.V(4).Infof("modelserver %s/%s: uses the global plugin chain", ms.Namespace, ms.Name)
		}
		return m.globalChain, nil
	}
	name := *ms.Spec.TrafficPolicy.LoadBalancer.SchedulerProfile
	key := types.NamespacedName{Namespace: ms.Namespace, Name: name}
	klog.V(4).Infof("modelserver %s/%s: uses SchedulerProfile chain %s", ms.Namespace, ms.Name, name)
	if chain, err := m.acquireCachedProfile(key); chain != nil || err != nil {
		return chain, err
	}

	// Store callbacks are asynchronous. Build synchronously on a referenced
	// cache miss so the first request need not wait for callback scheduling.
	m.reconcileProfile(key, false)
	if chain, err := m.acquireCachedProfile(key); chain != nil || err != nil {
		return chain, err
	}
	return nil, fmt.Errorf("SchedulerProfile %q not found in namespace %q", name, ms.Namespace)
}

// acquireCachedProfile performs a cache lookup and increments the chain's
// usage count while holding the same lock used by retirement.
func (m *PluginChainManager) acquireCachedProfile(key types.NamespacedName) (*PluginChain, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	chain, ok := m.chains[key]
	if ok {
		chain.Acquire()
		return chain, nil
	}
	if buildErr := m.buildErrs[key]; buildErr != nil {
		return nil, fmt.Errorf("SchedulerProfile %q failed to build: %w", key.String(), buildErr)
	}
	return nil, nil
}

// buildGlobalPluginChain builds the global chain from the router scheduler
// config, the legacy lenient path kept separate from the per-profile build:
// unknown plugins are skipped, a random plugin conflicting with other score
// plugins is removed, and only the least-latency and least-request plugin
// arguments are validated. The default plugin set is used when routerConfig
// is nil. The returned chain has no builtFrom, marking it as the global chain.
func buildGlobalPluginChain(store datastore.Store, routerConfig *conf.RouterConfiguration) (*PluginChain, error) {
	scorePluginMap := map[string]int{
		"least-request": 1,
		"least-latency": 1,
		"prefix-cache":  1,
	}
	filterPlugins := []string{
		"least-request",
	}
	pluginsArgMap := map[string]runtime.RawExtension{
		"least-request": {Raw: []byte(`{"maxWaitingRequests": 10}`)},
		"least-latency": {Raw: []byte(`{"TTFTTPOTWeightFactor": 0.5}`)},
		"prefix-cache":  {Raw: []byte(`{"blockSizeToHash": 64, "maxBlocksToMatch": 128, "maxHashCacheSize": 50000, "topKMatches": 5}`)},
	}
	var err error
	if routerConfig == nil {
		// If no scheduler configuration is provided, use the default configuration
		klog.Warning("No scheduler configuration found, using default configuration")
	} else {
		scorePluginMap, filterPlugins, pluginsArgMap, err = conf.LoadSchedulerConfig(&routerConfig.Scheduler)
		if err != nil {
			return nil, fmt.Errorf("failed to load scheduler config: %w", err)
		}
	}

	scoreNames := slices.Collect(maps.Keys(scorePluginMap))
	if err := plugins.ValidateScorePluginCombination(scoreNames); err != nil {
		klog.Warningf("Random plugin is configured along with other score plugins and will be removed: %v", err)
		delete(scorePluginMap, plugins.RandomPluginName)
	}

	// A non-positive weight leaves the plugin enabled but drops its scores
	// from pod selection, so it is rejected rather than guessed at.
	for name, weight := range scorePluginMap {
		if weight <= 0 {
			return nil, fmt.Errorf("score plugin %q must set a weight greater than 0, got %d", name, weight)
		}
	}

	for name, arg := range pluginsArgMap {
		if name == plugins.LeastLatencyPluginName || name == plugins.LeastRequestPluginName {
			if err := plugins.ValidatePluginArgsLenient(name, arg); err != nil {
				return nil, fmt.Errorf("invalid %s plugin configuration: %w", name, err)
			}
		}
	}

	base := plugins.BuildContext{Store: store}
	var filters []framework.FilterPlugin
	var scores []framework.WeightedScorePlugin

	for _, pluginName := range filterPlugins {
		meta, ok := plugins.GetPlugin(pluginName)
		if !ok || meta.NewFilter == nil {
			klog.Errorf("Failed to get plugin %s.", pluginName)
			continue
		}
		pluginCtx := base
		pluginCtx.Args = pluginsArgMap[pluginName]
		f, err := meta.NewFilter(pluginCtx)
		if err != nil {
			return nil, fmt.Errorf("failed to build filter plugin %s: %w", pluginName, err)
		}
		if f == nil {
			return nil, fmt.Errorf("failed to build filter plugin %s: builder returned nil", pluginName)
		}
		filters = append(filters, f)
	}
	for pluginName, weight := range scorePluginMap {
		meta, ok := plugins.GetPlugin(pluginName)
		if !ok || meta.NewScore == nil {
			klog.Errorf("Failed to get plugin %s.", pluginName)
			continue
		}
		pluginCtx := base
		pluginCtx.Args = pluginsArgMap[pluginName]
		sc, err := meta.NewScore(pluginCtx)
		if err != nil {
			return nil, fmt.Errorf("failed to build score plugin %s: %w", pluginName, err)
		}
		if sc == nil {
			return nil, fmt.Errorf("failed to build score plugin %s: builder returned nil", pluginName)
		}
		scores = append(scores, framework.WeightedScorePlugin{Plugin: sc, Weight: weight})
	}
	return &PluginChain{
		filters:           filters,
		scores:            scores,
		preScheduleHooks:  getPreScheduleHooks(scores),
		postScheduleHooks: getPostScheduleHooks(scores),
	}, nil
}
