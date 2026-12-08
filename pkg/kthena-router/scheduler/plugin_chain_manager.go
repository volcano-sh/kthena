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
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	aiv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	"github.com/volcano-sh/kthena/pkg/kthena-router/datastore"
	"github.com/volcano-sh/kthena/pkg/kthena-router/metrics"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/framework"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

// reconcileStripes is the number of striped locks serializing per-profile
// reconcile decisions; the same key always hashes to the same stripe.
const reconcileStripes = 16

// configReloadPeriod is how often the router config file's mtime is polled.
const configReloadPeriod = 5 * time.Second

// PluginChainManager resolves ModelServers to their plugin chains: one chain
// per referenced SchedulerProfile, and one global chain for the rest.
type PluginChainManager struct {
	// Profiles caches one chain per SchedulerProfile.
	Profiles *profileChainManager
	// Configs holds the chain built from the router scheduler config.
	Configs *configChainManager
}

// NewPluginChainManager builds the global chain from routerConfig and returns
// a manager ready to serve it and per-profile chains.
func NewPluginChainManager(store datastore.Store, routerConfig *conf.RouterConfiguration) (*PluginChainManager, error) {
	configChain, err := initGlobalPluginChain(store, routerConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build global plugin chain: %w", err)
	}
	p := &profileChainManager{
		store:           store,
		chains:          make(map[types.NamespacedName]*PluginChain),
		buildErrs:       make(map[types.NamespacedName]error),
		pendingNotifies: make(map[types.NamespacedName]struct{}),
		statusNotify:    make(chan struct{}, 1),
	}
	p.notificationsEnabled.Store(true)
	store.RegisterCallback("SchedulerProfile", p.onProfileEvent)
	store.RegisterCallback("SchedulerProfileReference", p.onProfileReferenceEvent)
	return &PluginChainManager{
		Profiles: p,
		Configs:  &configChainManager{store: store, chain: configChain, builtFrom: routerConfig},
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
		return m.Configs.acquire(), nil
	}
	name := *ms.Spec.TrafficPolicy.LoadBalancer.SchedulerProfile
	key := types.NamespacedName{Namespace: ms.Namespace, Name: name}
	klog.V(4).Infof("modelserver %s/%s: uses SchedulerProfile chain %s", ms.Namespace, ms.Name, name)
	if chain, err := m.Profiles.acquireCached(key); chain != nil || err != nil {
		return chain, err
	}

	// Store callbacks are asynchronous. Build synchronously on a referenced
	// cache miss so the first request need not wait for callback scheduling.
	m.Profiles.reconcileProfile(key, false)
	if chain, err := m.Profiles.acquireCached(key); chain != nil || err != nil {
		return chain, err
	}
	return nil, fmt.Errorf("SchedulerProfile %q not found in namespace %q", name, ms.Namespace)
}

// profileChainManager caches one plugin chain per SchedulerProfile.
type profileChainManager struct {
	store datastore.Store

	// reconcileLocks serializes build/retire decisions per profile stripe.
	// Every decision reads the current Store state while holding its stripe,
	// so delayed callbacks are harmless and cannot apply an obsolete
	// reference snapshot.
	reconcileLocks [reconcileStripes]sync.Mutex

	// mu guards chains and buildErrs as one unit: a build's commit (record
	// error, or swap chain and drop the previous error) is atomic for
	// readers.
	mu        sync.RWMutex
	chains    map[types.NamespacedName]*PluginChain
	buildErrs map[types.NamespacedName]error

	// notifyMu guards pendingNotifies: the profiles whose build status
	// changed and still need their ModelServer condition re-reported.
	// statusNotify coalesces the wake; disabled means no wake is ever sent.
	notifyMu             sync.Mutex
	pendingNotifies      map[types.NamespacedName]struct{}
	statusNotify         chan struct{}
	notificationsEnabled atomic.Bool
}

// reconcileStripe returns the stripe serializing decisions for key.
func (p *profileChainManager) reconcileStripe(key types.NamespacedName) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(key.Namespace))
	h.Write([]byte{0})
	h.Write([]byte(key.Name))
	return &p.reconcileLocks[h.Sum32()%reconcileStripes]
}

// BuildStatus returns the profile's build outcome: built, or the last build
// error. A failed rebuild is reported even while the previous chain serves.
func (p *profileChainManager) BuildStatus(key types.NamespacedName) (built bool, buildErr error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if err, ok := p.buildErrs[key]; ok {
		return false, err
	}
	_, ok := p.chains[key]
	return ok, nil
}

// DisableNotifications stops signaling build-status changes.
func (p *profileChainManager) DisableNotifications() {
	p.notificationsEnabled.Store(false)
}

// StatusNotify signals that at least one profile's build status changed;
// nothing is sent while notifications are disabled.
func (p *profileChainManager) StatusNotify() <-chan struct{} {
	return p.statusNotify
}

// TakePendingNotifies returns and clears the profiles whose build status
// changed.
func (p *profileChainManager) TakePendingNotifies() []types.NamespacedName {
	p.notifyMu.Lock()
	defer p.notifyMu.Unlock()
	if len(p.pendingNotifies) == 0 {
		return nil
	}
	keys := make([]types.NamespacedName, 0, len(p.pendingNotifies))
	for key := range p.pendingNotifies {
		keys = append(keys, key)
	}
	clear(p.pendingNotifies)
	return keys
}

// notifyStatusNotify marks the profile and wakes the reporter; a full channel
// only coalesces the wake, the key is never dropped.
func (p *profileChainManager) notifyStatusNotify(key types.NamespacedName) {
	if !p.notificationsEnabled.Load() {
		return
	}
	p.notifyMu.Lock()
	p.pendingNotifies[key] = struct{}{}
	p.notifyMu.Unlock()
	select {
	case p.statusNotify <- struct{}{}:
	default:
	}
}

// onProfileEvent reconciles only this profile. A profile is built only while
// at least one ModelServer references it.
func (p *profileChainManager) onProfileEvent(data datastore.EventData) {
	key := data.SchedulerProfileKey
	if key.Namespace == "" && key.Name == "" {
		return
	}
	klog.V(4).Infof("SchedulerPluginChain %s: received %s event", key.String(), data.EventType)
	p.reconcileProfile(key, data.EventType != datastore.EventDelete)
}

// onProfileReferenceEvent reconciles the one profile whose reference set
// changed, using its current reference count from Store.
func (p *profileChainManager) onProfileReferenceEvent(data datastore.EventData) {
	key := data.SchedulerProfileKey
	if key.Namespace == "" && key.Name == "" {
		return
	}
	p.reconcileProfile(key, false)
}

// reconcileProfile makes the cached chain match the current Store state.
// profileChanged is true for Profile add/update events, which must build from
// the new Profile even when a chain or previous build error is already cached.
// Reference events and AcquireProfile pass false to build only on a cache miss.
func (p *profileChainManager) reconcileProfile(key types.NamespacedName, profileChanged bool) {
	stripe := p.reconcileStripe(key)
	stripe.Lock()
	defer stripe.Unlock()

	profile := p.store.GetSchedulerProfile(key)
	refCount := p.store.GetModelServerCountForSchedulerProfile(key)
	// The profile is gone or unreferenced: drop its cached chain.
	if profile == nil || refCount == 0 {
		p.removeCachedChain(key)
		return
	}

	// A reference event or AcquireProfile (profileChanged == false) only builds
	// on a cache miss; skip when there is already a cached result.
	if !profileChanged && p.hasCachedResult(key) {
		return
	}

	// Skip when the serving chain already matches the current spec, clearing
	// any stale build error.
	if p.keepServingChainIfSpecMatches(key, profile) {
		return
	}
	p.buildAndCommit(key, profile)
}

// removeCachedChain drops key's cached chain and build error, retiring the old
// chain once it is no longer reachable. A no-op when nothing is cached.
func (p *profileChainManager) removeCachedChain(key types.NamespacedName) {
	if !p.hasCachedResult(key) {
		return
	}
	p.mu.Lock()
	old, hadChain := p.chains[key]
	_, hadErr := p.buildErrs[key]
	delete(p.chains, key)
	delete(p.buildErrs, key)
	p.mu.Unlock()
	// Unreachable once deleted — must retire unconditionally.
	if old != nil {
		old.retire()
	}
	if hadChain || hadErr {
		p.notifyStatusNotify(key)
	}
}

// hasCachedResult reports whether key already has a cached outcome: a built
// chain or a recorded build error.
func (p *profileChainManager) hasCachedResult(key types.NamespacedName) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, hasChain := p.chains[key]
	_, hasErr := p.buildErrs[key]
	return hasChain || hasErr
}

// keepServingChainIfSpecMatches reports whether profile's spec equals the spec the
// serving chain was built from, clearing any stale build error when it does.
func (p *profileChainManager) keepServingChainIfSpecMatches(key types.NamespacedName, profile *aiv1alpha1.SchedulerProfile) bool {
	p.mu.RLock()
	chain, hasChain := p.chains[key]
	_, hasErr := p.buildErrs[key]
	p.mu.RUnlock()

	if !hasChain || !reflect.DeepEqual(chain.builtFrom.Spec, profile.Spec) {
		return false
	}
	// The spec matches the serving chain: clear any stale build error.
	if hasErr {
		p.mu.Lock()
		delete(p.buildErrs, key)
		p.mu.Unlock()
		p.notifyStatusNotify(key)
	}
	return true
}

// buildAndCommit builds the profile's chain and commits it (or records the
// build error) if the current Store state still calls for this version, retiring
// the previous chain once it is no longer reachable. The caller holds the stripe
// lock.
func (p *profileChainManager) buildAndCommit(key types.NamespacedName, profile *aiv1alpha1.SchedulerProfile) {
	chain, err := p.buildChain(profile)
	// Only commit if the current Store state still calls for this version.
	cur := p.store.GetSchedulerProfile(key)
	stillReferenced := p.store.GetModelServerCountForSchedulerProfile(key) > 0
	stale := cur == nil || !reflect.DeepEqual(cur.Spec, profile.Spec) || !stillReferenced
	p.mu.Lock()
	if stale {
		p.mu.Unlock()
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
		p.buildErrs[key] = err
	} else {
		delete(p.buildErrs, key)
		retired = p.chains[key]
		p.chains[key] = chain
	}
	p.mu.Unlock()
	// Same rule: retired unconditionally once removed, no early return
	// between the swap above and here.
	if retired != nil {
		retired.retire()
	}

	if err != nil {
		metrics.DefaultMetrics.RecordSchedulerChainBuild(metrics.ChainScopeProfile, metrics.ChainBuildFailure)
		klog.Warningf("SchedulerPluginChain %s: failed to build plugin chain: %v", key.String(), err)
		p.notifyStatusNotify(key)
		return
	}
	metrics.DefaultMetrics.RecordSchedulerChainBuild(metrics.ChainScopeProfile, metrics.ChainBuildSuccess)
	klog.Infof("SchedulerPluginChain %s: chain built (filters: [%s], scores: [%s])",
		key.String(), pluginNames(chain.filters), scorePluginNames(chain.scores))
	p.notifyStatusNotify(key)
}

// buildChain validates the profile's plugins and instantiates the chain.
// Validation is re-run even though the webhook already checked the same
// rules, guarding against webhook/binary version skew or objects written
// while the webhook was down. On failure, already-constructed plugin
// instances are closed so a rejected profile leaks nothing.
func (p *profileChainManager) buildChain(profile *aiv1alpha1.SchedulerProfile) (chain *PluginChain, buildErr error) {
	var filters []framework.FilterPlugin
	var scores []framework.WeightedScorePlugin
	base := plugins.BuildContext{
		Profile: types.NamespacedName{Namespace: profile.Namespace, Name: profile.Name},
		Store:   p.store,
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

// acquireCached performs a cache lookup and increments the chain's usage
// count while holding the same lock used by retirement.
func (p *profileChainManager) acquireCached(key types.NamespacedName) (*PluginChain, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	chain, ok := p.chains[key]
	if ok {
		chain.Acquire()
		return chain, nil
	}
	if buildErr := p.buildErrs[key]; buildErr != nil {
		return nil, fmt.Errorf("SchedulerProfile %q failed to build: %w", key.String(), buildErr)
	}
	return nil, nil
}

// configChainManager holds the plugin chain built from the router scheduler
// config, serving ModelServers without a profile reference.
type configChainManager struct {
	store datastore.Store

	mu sync.RWMutex
	// chain is the serving global chain.
	chain *PluginChain
	// builtFrom is the router config chain was built from, used to skip
	// reloads whose scheduler section is unchanged.
	builtFrom *conf.RouterConfiguration
}

// StartConfigReload starts the watcher that rebuilds the global chain when
// the router config file at path changes; the watcher stops when ctx is done.
func (c *configChainManager) StartConfigReload(ctx context.Context, path string) {
	watcher := conf.NewWatcher(path, configReloadPeriod)
	watcher.Register(c.reconcileGlobalChain)
	go watcher.Run(ctx)
}

// acquire returns the serving global chain with its usage count incremented.
// The swap in ReconcileGlobalChain happens under the same write lock, so a
// chain handed out here is guaranteed not retired yet.
func (c *configChainManager) acquire() *PluginChain {
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.chain.Acquire()
	return c.chain
}

// reconcileGlobalChain rebuilds the global chain from cfg's scheduler
// section, keeping the serving chain when unchanged or on failure. Registered
// with the router config watcher by the server, which owns the watcher's
// lifecycle.
func (c *configChainManager) reconcileGlobalChain(cfg *conf.RouterConfiguration) {
	if cfg == nil {
		klog.Error("SchedulerPluginChain global: reloaded config is nil, keeping the serving chain")
		return
	}
	c.mu.RLock()
	builtFrom := c.builtFrom
	c.mu.RUnlock()
	if builtFrom != nil && reflect.DeepEqual(builtFrom.Scheduler, cfg.Scheduler) {
		klog.V(4).Info("SchedulerPluginChain global: scheduler section unchanged, keeping the serving chain")
		return
	}

	scorePluginMap, filterPlugins, pluginsArgMap, err := conf.LoadSchedulerConfig(&cfg.Scheduler)
	if err != nil {
		metrics.DefaultMetrics.RecordSchedulerChainBuild(metrics.ChainScopeGlobal, metrics.ChainBuildFailure)
		klog.Errorf("SchedulerPluginChain global: failed to load scheduler config: %v; keeping the serving chain", err)
		return
	}
	chain, err := buildGlobalPluginChain(c.store, scorePluginMap, filterPlugins, pluginsArgMap)
	if err != nil {
		metrics.DefaultMetrics.RecordSchedulerChainBuild(metrics.ChainScopeGlobal, metrics.ChainBuildFailure)
		klog.Errorf("SchedulerPluginChain global: failed to build plugin chain: %v; keeping the serving chain", err)
		return
	}
	metrics.DefaultMetrics.RecordSchedulerChainBuild(metrics.ChainScopeGlobal, metrics.ChainBuildSuccess)

	c.mu.Lock()
	retired := c.chain
	c.chain = chain
	c.builtFrom = cfg
	c.mu.Unlock()
	if retired != nil {
		retired.retire()
	}
	klog.Infof("SchedulerPluginChain global: chain replaced (filters: [%s], scores: [%s])",
		pluginNames(chain.filters), scorePluginNames(chain.scores))
}

// initGlobalPluginChain builds the initial global chain from the scheduler
// section of routerConfig, or the default plugin set when no configuration
// was provided. Initialization-only: ReconcileGlobalChain never falls back
// to the defaults.
func initGlobalPluginChain(store datastore.Store, routerConfig *conf.RouterConfiguration) (*PluginChain, error) {
	if routerConfig == nil {
		klog.Warning("No scheduler configuration found, using default configuration")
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
		return buildGlobalPluginChain(store, scorePluginMap, filterPlugins, pluginsArgMap)
	}
	scorePluginMap, filterPlugins, pluginsArgMap, err := conf.LoadSchedulerConfig(&routerConfig.Scheduler)
	if err != nil {
		return nil, fmt.Errorf("failed to load scheduler config: %w", err)
	}
	return buildGlobalPluginChain(store, scorePluginMap, filterPlugins, pluginsArgMap)
}

func buildGlobalPluginChain(store datastore.Store, scorePluginMap map[string]int, filterPlugins []string, pluginsArgMap map[string]runtime.RawExtension) (*PluginChain, error) {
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
		if err := plugins.ValidatePluginArgsLenient(name, arg); err != nil {
			return nil, fmt.Errorf("invalid %s plugin configuration: %w", name, err)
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
