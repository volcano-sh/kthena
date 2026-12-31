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

type Config struct {
	EnableLeaderElection         bool
	Workers                      int
	Kubeconfig                   string
	MasterURL                    string
	Controllers                  map[string]bool
	KubeAPIQPS                   float32
	KubeAPIBurst                 int
	DebugPort                    int
	AutoscalingSyncPeriodSeconds int
	// ModelExpressServerAddress is the gRPC host:port of the ModelExpress server
	// injected as MX_SERVER_ADDRESS into engine containers of ModelServings that
	// enable bootstrapAccelerateStrategy. Empty leaves the variable unset.
	ModelExpressServerAddress string
	// ConfiguratorHintsEnabled reserves the hints gate; hints are not implemented yet.
	ConfiguratorHintsEnabled bool
	// CorrectionFeedbackEnabled reserves the feedback gate; feedback is not implemented yet.
	CorrectionFeedbackEnabled bool
}
