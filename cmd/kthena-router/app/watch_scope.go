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

package app

import (
	"fmt"

	"github.com/volcano-sh/kthena/pkg/kthena-router/controller"
	"github.com/volcano-sh/kthena/pkg/kthena-router/scheduler/plugins/conf"
)

// validateWatchScope rejects a watch scope combined with a mode that does not
// support it: the file source watches no API server, and the Gateway API
// controllers are not scoped yet.
func validateWatchScope(scope *conf.WatchScopeConfig, configSource string, enableGatewayAPI bool) error {
	if !scope.IsSet() {
		return nil
	}
	if configSource == ConfigSourceFile {
		return fmt.Errorf("watchScope is not supported with --config-source=%s", ConfigSourceFile)
	}
	if enableGatewayAPI {
		return fmt.Errorf("watchScope is not supported with --enable-gateway-api")
	}
	return nil
}

func newControllerWatchScope(scope *conf.WatchScopeConfig) controller.WatchScope {
	if !scope.IsSet() {
		return controller.WatchScope{}
	}
	return controller.WatchScope{Namespace: scope.Namespace, LabelSelector: scope.Selector()}
}
