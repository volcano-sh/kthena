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

package utils

import (
	"fmt"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/intstr"
)

// ParseMaxSkewPercent reads a coordinated Role rollout percentage in the range 1–100.
func ParseMaxSkewPercent(value *intstr.IntOrString) (int, error) {
	if value == nil || value.Type != intstr.String || !strings.HasSuffix(value.StrVal, "%") {
		return 0, fmt.Errorf("maxSkew must be a percentage string")
	}
	percent, err := strconv.Atoi(strings.TrimSuffix(value.StrVal, "%"))
	if err != nil || percent <= 0 || percent > 100 {
		return 0, fmt.Errorf("maxSkew must be greater than 0%% and no greater than 100%%")
	}
	return percent, nil
}
