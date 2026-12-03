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

package cache

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewLRUCacheRejectsNonPositiveSize(t *testing.T) {
	_, err := NewLRUCache[string, int](0, nil)
	assert.Error(t, err)
}

func TestLRUCacheBasicOperations(t *testing.T) {
	c, err := NewLRUCache[string, int](2, nil)
	require.NoError(t, err)

	c.Add("a", 1)
	v, ok := c.Get("a")
	assert.True(t, ok)
	assert.Equal(t, 1, v)
	assert.True(t, c.Contains("a"))
	assert.Equal(t, 1, c.Len())

	c.Remove("a")
	assert.False(t, c.Contains("a"))
	_, ok = c.Get("a")
	assert.False(t, ok)

	c.Add("b", 2)
	c.Add("c", 3)
	c.Clear()
	assert.Equal(t, 0, c.Len())
	assert.Empty(t, c.Keys())
}

func TestLRUCacheEvictsLeastRecentlyUsed(t *testing.T) {
	evicted := map[string]int{}
	c, err := NewLRUCache[string, int](2, func(k string, v int) { evicted[k] = v })
	require.NoError(t, err)

	c.Add("a", 1)
	c.Add("b", 2)
	_, _ = c.Get("a") // "a" becomes most recently used
	c.Add("c", 3)     // evicts "b"

	assert.Equal(t, map[string]int{"b": 2}, evicted)
	assert.Equal(t, []string{"a", "c"}, c.Keys(), "keys are ordered oldest to newest")
}

func TestLRUCacheContainsDoesNotUpdateRecency(t *testing.T) {
	c, err := NewLRUCache[string, int](2, nil)
	require.NoError(t, err)

	c.Add("a", 1)
	c.Add("b", 2)
	assert.True(t, c.Contains("a"))
	c.Add("c", 3) // "a" is still the oldest and is evicted

	assert.False(t, c.Contains("a"))
	assert.Equal(t, []string{"b", "c"}, c.Keys())
}
