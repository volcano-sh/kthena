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

package controller

import "time"

const (
	maxRetries = 5

	// profileResolutionPollInterval re-checks pending profile builds so a
	// build voided by profile deletion still resolves.
	profileResolutionPollInterval = time.Second

	// statusUpdateTimeout bounds each ModelServer status write.
	statusUpdateTimeout = 5 * time.Second

	// DefaultGatewayClassName is the name of the default GatewayClass for kthena-router
	DefaultGatewayClassName = "kthena-router"
	// ControllerName is the controller name for kthena-router GatewayClass
	ControllerName = "volcano.sh/kthena-router"
)

// profileStatusSweepInterval is the cadence of the slow sweep a key is
// demoted to after its fast retries are exhausted. Var so tests can shrink it.
var profileStatusSweepInterval = time.Minute

// this is the signal used to indicate that the controllers has reconciled all the initial resources.
var initialSyncSignal = struct{}{}
