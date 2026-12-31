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

package main

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/volcano-sh/kthena/pkg/controller"
)

func TestConfiguratorFeatureGateFlags(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		hints    bool
		feedback bool
	}{
		{name: "defaults"},
		{name: "explicit false", args: []string{"--configurator-hints-enabled=false", "--correction-feedback-enabled=false"}},
		{name: "hints only", args: []string{"--configurator-hints-enabled"}, hints: true},
		{name: "feedback only", args: []string{"--correction-feedback-enabled"}, feedback: true},
		{name: "both", args: []string{"--configurator-hints-enabled=true", "--correction-feedback-enabled=true"}, hints: true, feedback: true},
		{name: "independent explicit false", args: []string{"--configurator-hints-enabled=true", "--correction-feedback-enabled=false"}, hints: true},
		{name: "independent reverse", args: []string{"--configurator-hints-enabled=false", "--correction-feedback-enabled=true"}, feedback: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Nonzero initial values ensure registration itself establishes the defaults.
			cc := controller.Config{ConfiguratorHintsEnabled: true, CorrectionFeedbackEnabled: true}
			flags := pflag.NewFlagSet(tt.name, pflag.ContinueOnError)
			addConfiguratorFeatureGateFlags(flags, &cc)
			require.NotNil(t, flags.Lookup("configurator-hints-enabled"))
			require.NotNil(t, flags.Lookup("correction-feedback-enabled"))
			assert.Equal(t, "false", flags.Lookup("configurator-hints-enabled").DefValue)
			assert.Equal(t, "false", flags.Lookup("correction-feedback-enabled").DefValue)
			require.NoError(t, flags.Parse(tt.args))
			assert.Equal(t, tt.hints, cc.ConfiguratorHintsEnabled)
			assert.Equal(t, tt.feedback, cc.CorrectionFeedbackEnabled)
		})
	}
}
