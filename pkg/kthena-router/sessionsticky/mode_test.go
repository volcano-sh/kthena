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

package sessionsticky

import (
	"testing"

	"github.com/stretchr/testify/require"

	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
)

func TestSoft(t *testing.T) {
	require.False(t, Soft(nil))
	require.False(t, Soft(&networkingv1alpha1.SessionSticky{}))
	require.False(t, Soft(&networkingv1alpha1.SessionSticky{Mode: networkingv1alpha1.SessionAffinityModeHard}))
	require.True(t, Soft(&networkingv1alpha1.SessionSticky{Mode: networkingv1alpha1.SessionAffinityModeSoft}))
}

func TestSoftWeight(t *testing.T) {
	weight := func(v int32) *int32 { return &v }

	require.Equal(t, 2, SoftWeight(nil))
	require.Equal(t, 2, SoftWeight(&networkingv1alpha1.SessionSticky{}))
	require.Equal(t, 2, SoftWeight(&networkingv1alpha1.SessionSticky{Weight: weight(0)}))
	require.Equal(t, 4, SoftWeight(&networkingv1alpha1.SessionSticky{Weight: weight(4)}))
}
