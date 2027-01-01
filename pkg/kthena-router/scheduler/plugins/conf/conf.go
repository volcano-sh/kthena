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

package conf

import (
	"fmt"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	yaml "sigs.k8s.io/yaml/goyaml.v3"

	"github.com/volcano-sh/kthena/pkg/kthena-router/accesslog"
)

type RouterConfiguration struct {
	Scheduler     SchedulerConfiguration `yaml:"scheduler"`
	Auth          AuthenticationConfig   `yaml:"auth"`
	SessionSticky *SessionStickyConfig   `yaml:"sessionSticky,omitempty"`
	AccessLog     AccessLogConfig        `yaml:"accessLog,omitempty"`
	// WatchScope is read only at startup; changing it requires a restart.
	WatchScope *WatchScopeConfig `yaml:"watchScope,omitempty"`
}

// AccessLogConfig holds access-log options that do not fit the ACCESS_LOG_*
// environment variables, which keep controlling enablement, format and output.
type AccessLogConfig struct {
	// IncludeUpstreamUsage records the input and cached-input token counts the
	// upstream reports in its usage as upstream_input_tokens and
	// cached_input_tokens.
	IncludeUpstreamUsage bool `yaml:"includeUpstreamUsage"`
	// ClaimFields maps access log field names to top-level JWT claim names.
	// Values are taken only from a JWT the router has validated.
	ClaimFields map[string]string `yaml:"claimFields,omitempty"`
}

// SessionStickyConfig selects the session affinity backing store for the router.
type SessionStickyConfig struct {
	// Backend is "memory" (default) or "redis".
	Backend string              `yaml:"backend"`
	Redis   *SessionStickyRedis `yaml:"redis,omitempty"`
}

// SessionStickyRedis holds Redis connection settings for shared session stickiness.
// TODO(FAUST-BENCHOU): Support Redis password via a Kubernetes Secret reference when auth is required.
type SessionStickyRedis struct {
	Address string `yaml:"address"`
}

type SchedulerConfiguration struct {
	PluginConfig []PluginConfig `yaml:"pluginConfig"`
	Plugins      Plugins        `yaml:"plugins"`
}

type Plugins struct {
	Filter Filter `yaml:"Filter"`
	Score  Score  `yaml:"Score"`
}

type Filter struct {
	Enabled  []string `yaml:"enabled"`
	Disabled []string `yaml:"disabled"`
}

type Score struct {
	Enabled  []PluginWithWeight `yaml:"enabled"`
	Disabled []PluginWithWeight `yaml:"disabled"`
}

type PluginWithWeight struct {
	Name   string `yaml:"name"`
	Weight int    `yaml:"weight"`
}

type PluginConfig struct {
	Name string               `yaml:"name"`
	Args runtime.RawExtension `yaml:"args,omitempty"`
}

// UnmarshalYAML preserves plugin arguments as YAML. Parsing the outer
// configuration through JSON rejects valid YAML scalar values such as .nan and
// .inf before the plugin has a chance to validate or default them.
func (p *PluginConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("plugin configuration must be a mapping")
	}

	p.Args = runtime.RawExtension{}
	var seenName, seenArgs bool
	for i := 0; i < len(value.Content); i += 2 {
		key, field := value.Content[i], value.Content[i+1]
		switch key.Value {
		case "name":
			if seenName {
				return fmt.Errorf("line %d: duplicate plugin configuration field %q", key.Line, key.Value)
			}
			seenName = true
			if err := field.Decode(&p.Name); err != nil {
				return fmt.Errorf("decode plugin name: %w", err)
			}
		case "args":
			if seenArgs {
				return fmt.Errorf("line %d: duplicate plugin configuration field %q", key.Line, key.Value)
			}
			seenArgs = true
			args, err := yaml.Marshal(field)
			if err != nil {
				return fmt.Errorf("marshal plugin arguments: %w", err)
			}
			p.Args.Raw = args
		}
	}
	return nil
}

type AuthenticationConfig struct {
	Issuer    string   `yaml:"issuer"`
	Audiences []string `yaml:"audiences"`
	JwksUri   string   `yaml:"jwksUri"`
}

func ParseRouterConfig(configMapPath string) (*RouterConfiguration, error) {
	data, err := os.ReadFile(configMapPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file %s: %w", configMapPath, err)
	}
	var routerConfig RouterConfiguration
	if err := yaml.Unmarshal(data, &routerConfig); err != nil {
		klog.Errorf("failed to Unmarshal routerConfiguration: %v", err)
		return nil, fmt.Errorf("failed to Unmarshal routerConfiguration: %v", err)
	}
	if err := accesslog.ValidateClaimFields(routerConfig.AccessLog.ClaimFields); err != nil {
		return nil, fmt.Errorf("invalid accessLog.claimFields: %w", err)
	}
	if err := validateWatchScope(routerConfig.WatchScope); err != nil {
		return nil, fmt.Errorf("invalid watchScope: %w", err)
	}
	return &routerConfig, nil
}

func LoadSchedulerConfig(schedulerConfig *SchedulerConfiguration) (map[string]int, []string, map[string]runtime.RawExtension, error) {
	if schedulerConfig == nil {
		return nil, nil, nil, fmt.Errorf("schedulerConfig is nil")
	}
	scorePluginMap := make(map[string]int, len(schedulerConfig.Plugins.Score.Enabled))
	for i, plugin := range schedulerConfig.Plugins.Score.Enabled {
		if _, exists := scorePluginMap[plugin.Name]; exists {
			return nil, nil, nil, fmt.Errorf("plugins.Score.enabled[%d]: duplicate score plugin %q", i, plugin.Name)
		}
		scorePluginMap[plugin.Name] = plugin.Weight
	}

	filterPlugins := schedulerConfig.Plugins.Filter.Enabled
	seenFilters := sets.New[string]()
	for i, name := range filterPlugins {
		if seenFilters.Has(name) {
			return nil, nil, nil, fmt.Errorf("plugins.Filter.enabled[%d]: duplicate filter plugin %q", i, name)
		}
		seenFilters.Insert(name)
	}

	pluginsArgMap := make(map[string]runtime.RawExtension, len(schedulerConfig.PluginConfig))
	for i, plugin := range schedulerConfig.PluginConfig {
		if _, exists := pluginsArgMap[plugin.Name]; exists {
			return nil, nil, nil, fmt.Errorf("pluginConfig[%d]: duplicate pluginConfig entry for %q", i, plugin.Name)
		}
		pluginsArgMap[plugin.Name] = plugin.Args
	}
	return scorePluginMap, filterPlugins, pluginsArgMap, nil
}
