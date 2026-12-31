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

package configurator

import "time"

// ProfileBundle is the minimal strategy payload consumed by Configurator.
type ProfileBundle struct {
	Name      string    `json:"name"`
	Version   string    `json:"version"`
	Generated time.Time `json:"generated"`
	Hints     []Hint    `json:"hints"`
}

// Hint captures one configuration suggestion in a transport-friendly shape.
type Hint struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Reason   string `json:"reason,omitempty"`
	Required bool   `json:"required,omitempty"`
}
