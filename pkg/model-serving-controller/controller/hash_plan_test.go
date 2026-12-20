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

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHashVersionPlan(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		n, p, s, u             int
		versions               string
		wantCreate, wantRetire string
	}{
		{"first surge", 3, 0, 1, 0, "AAA", "B", ""},
		{"keep first ready target", 3, 0, 1, 0, "AAAB", "", "A0"},
		{"partition increase", 5, 3, 1, 0, "AABBB", "A", ""},
		{"partition already met", 5, 3, 1, 0, "AAABB", "", ""},
		{"intermediate has no quota", 4, 2, 1, 0, "AXBB", "A", ""},
		{"prefer intermediate", 4, 2, 1, 0, "AXABB", "", "X1"},
		{"terminating occupies slot", 3, 0, 1, 0, "AABT", "", ""},
		{"regrowth waits for termination", 3, 0, 1, 0, "BBT", "", ""},
		{"regrowth with version deficit and surge", 3, 0, 1, 0, "AAT", "B", ""},
		{"regrowth without surge", 3, 0, 0, 1, "AAT", "", ""},
		{"regrowth with exact stable quota", 3, 2, 1, 0, "AAT", "", ""},
		{"regrowth with surplus stable", 3, 1, 1, 0, "AAT", "B", ""},
		{"pending target gives no credit", 3, 0, 1, 0, "AAAb", "", ""},
		{"unavailable protected", 3, 1, 0, 1, "aAA", "", "a0"},
		{"unavailable target gives no exit credit", 3, 0, 0, 1, "abb", "", ""},
		{"can still surge without exit credit", 3, 0, 1, 1, "abb", "B", ""},
		{"protected loss consumes budget", 3, 1, 0, 1, "aXX", "", ""},
		{"explicit shrink preserves version quota", 2, 1, 0, 0, "ABB", "", "B1"},
		{"shrink unschedulable replicas", 2, 0, 1, 0, "bbb", "", "b0"},
		{"shrink unschedulable stable replicas", 2, 2, 1, 0, "aaa", "", "a0"},
		{"partitioned surge still needs credit", 3, 1, 1, 0, "Aabb", "", ""},
		{"empty", 0, 0, 0, 0, "B", "", "B0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := hashPool{n: tc.n, partition: tc.p, surge: tc.s, unavailable: tc.u, stable: "A", target: "B"}
			for i, v := range tc.versions {
				version := map[rune]hashVersion{'A': hashStable, 'a': hashStable, 'X': hashOther}[v]
				p.add(&hashUnit{id: fmt.Sprintf("%c%d", v, i), version: version, ready: v != 'b' && v != 'a', leaving: v == 'T'})
			}
			action := p.next(false)
			require.Equal(t, tc.wantCreate, action.create)
			if tc.wantRetire != "" {
				require.NotNil(t, action.retire)
				require.Equal(t, tc.wantRetire, action.retire.id)
			} else {
				require.Nil(t, action.retire)
			}
		})
	}
}

// With fixed quotas and healthy synchronous arrivals/departures, every
// action must decrease the exact distance to the final multiset by one.
func TestHashPoolMinimumReplacements(t *testing.T) {
	for n := 1; n <= 6; n++ {
		for partition := 0; partition <= n; partition++ {
			for _, budget := range [][2]int{{0, 1}, {1, 0}, {1, 1}} {
				for a := 0; a <= n+2; a++ {
					for b := 0; b <= n+2-a; b++ {
						for x := 0; x <= n+2-a-b; x++ {
							count := [3]int{b, a, x}
							kept := min(a, partition) + min(b, n-partition)
							steps := a + b + x + n - 2*kept
							for ; steps >= 0; steps-- {
								pool := hashPool{n: n, partition: partition, unavailable: budget[0], surge: budget[1], target: "B", stable: "A"}
								for v, num := range count {
									for range num {
										pool.add(&hashUnit{version: hashVersion(v), ready: true})
									}
								}
								if pool.exact() != (steps == 0) {
									t.Fatalf("wrong distance %d for %v N=%d P=%d", steps, count, n, partition)
								}
								if steps == 0 {
									break
								}
								action := pool.next(false)
								switch {
								case action.create == "A":
									count[hashStable]++
								case action.create == "B":
									count[hashTarget]++
								case action.retire != nil:
									count[action.retire.version]--
								default:
									t.Fatalf("blocked at %v N=%d P=%d budget=%v", count, n, partition, budget)
								}
							}
						}
					}
				}
			}
		}
	}
}

func TestHashScaleToZeroWhileUpdating(t *testing.T) {
	pool := hashPool{}
	updating := &hashUnit{updating: true, version: hashOther}
	pool.add(updating)
	require.Same(t, updating, pool.next(true).retire)
}
