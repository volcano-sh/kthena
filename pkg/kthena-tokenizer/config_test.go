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

package tokenizer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestConfigFromEnvDefaults(t *testing.T) {
	cfg := ConfigFromEnv()
	assert.Equal(t, "0.0.0.0", cfg.Host)
	assert.Equal(t, 8100, cfg.Port)
	assert.Empty(t, cfg.ModelTokenizers)
	assert.Equal(t, 8, cfg.MaxTokenizers)
	assert.Equal(t, []string{"vllm", "launch", "render"}, cfg.RendererCommand)
	assert.Empty(t, cfg.RendererExtraArgs)
	assert.Equal(t, 10*time.Minute, cfg.RendererStartupTimeout)
	assert.Equal(t, 5*time.Second, cfg.ProxyTimeout)
	assert.Equal(t, int64(10<<20), cfg.MaxRequestBodyBytes)
}

func TestConfigFromEnvOverrides(t *testing.T) {
	t.Setenv("TOKENIZER_PORT", "9000")
	t.Setenv("MODEL_TOKENIZERS", `{"deepseek-v3": "deepseek-ai/DeepSeek-V3", "empty": ""}`)
	t.Setenv("VLLM_RENDER_EXTRA_ARGS", "--trust-remote-code")
	t.Setenv("MAX_REQUEST_BODY_BYTES", "67108864")
	cfg := ConfigFromEnv()
	assert.Equal(t, 9000, cfg.Port)
	assert.Equal(t, map[string]string{"deepseek-v3": "deepseek-ai/DeepSeek-V3"}, cfg.ModelTokenizers)
	assert.Equal(t, []string{"--trust-remote-code"}, cfg.RendererExtraArgs)
	assert.Equal(t, int64(64<<20), cfg.MaxRequestBodyBytes)
}

func TestConfigFromEnvInvalidValues(t *testing.T) {
	t.Setenv("TOKENIZER_PORT", "not-a-number")
	t.Setenv("MODEL_TOKENIZERS", "not-json")
	cfg := ConfigFromEnv()
	assert.Equal(t, 8100, cfg.Port)
	assert.Empty(t, cfg.ModelTokenizers)
}

func TestConfigFromEnvRejectsNonPositiveValues(t *testing.T) {
	for _, v := range []string{"0", "-1"} {
		t.Run(v, func(t *testing.T) {
			t.Setenv("TOKENIZER_PORT", v)
			t.Setenv("MAX_TOKENIZERS", v)
			t.Setenv("RENDERER_BASE_PORT", v)
			t.Setenv("RENDERER_STARTUP_TIMEOUT_SECONDS", v)
			t.Setenv("PROXY_TIMEOUT_SECONDS", v)

			cfg := ConfigFromEnv()
			assert.Equal(t, 8100, cfg.Port)
			assert.Equal(t, 8, cfg.MaxTokenizers)
			assert.Equal(t, 8200, cfg.RendererBasePort)
			assert.Equal(t, 600*time.Second, cfg.RendererStartupTimeout)
			assert.Equal(t, 5*time.Second, cfg.ProxyTimeout)
		})
	}
}

func TestConfigFromEnvAllowsZeroRestarts(t *testing.T) {
	t.Setenv("RENDERER_MAX_RESTARTS", "0")
	assert.Equal(t, 0, ConfigFromEnv().RendererMaxRestarts)
}

func TestConfigFromEnvPortRange(t *testing.T) {
	for _, tt := range []struct {
		value              string
		frontend, renderer int
	}{
		{value: "65535", frontend: 65535, renderer: 65535},
		{value: "65536", frontend: 8100, renderer: 8200},
	} {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv("TOKENIZER_PORT", tt.value)
			t.Setenv("RENDERER_BASE_PORT", tt.value)
			cfg := ConfigFromEnv()
			assert.Equal(t, tt.frontend, cfg.Port)
			assert.Equal(t, tt.renderer, cfg.RendererBasePort)
		})
	}
}
