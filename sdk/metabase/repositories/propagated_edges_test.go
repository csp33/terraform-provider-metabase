// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package repositories

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

func TestPropagatedEdges(t *testing.T) {
	// 1 ── 2 ── 3 ── 4 ── 5
	//  └── 6
	tree := []Descendant{
		{Id: "2", Ancestors: []string{"1"}},
		{Id: "3", Ancestors: []string{"1", "2"}},
		{Id: "4", Ancestors: []string{"1", "2", "3"}},
		{Id: "5", Ancestors: []string{"1", "2", "3", "4"}},
		{Id: "6", Ancestors: []string{"1"}},
		{Id: "7", Ancestors: []string{"1", "2"}, Archived: true},
	}
	for name, tc := range map[string]struct {
		overrides map[string]string
		want      map[string]string
	}{
		"none":            {nil, map[string]string{"2": "read", "3": "read", "4": "read", "5": "read", "6": "read"}},
		"covers below":    {map[string]string{"3": "none"}, map[string]string{"2": "read", "3": "none", "4": "none", "5": "none", "6": "read"}},
		"nearest wins":    {map[string]string{"2": "none", "4": "write"}, map[string]string{"2": "none", "3": "none", "4": "write", "5": "write", "6": "read"}},
		"three levels":    {map[string]string{"2": "none", "3": "read", "5": "none"}, map[string]string{"2": "none", "3": "read", "4": "read", "5": "none", "6": "read"}},
		"archived is out": {map[string]string{"7": "none"}, map[string]string{"2": "read", "3": "read", "4": "read", "5": "read", "6": "read"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := PropagatedEdges(tree, "read", tc.overrides); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// Against the plain definition: applying the overrides one by one, each on its
// whole subtree, from the top of the tree down.
func TestPropagatedEdges_random(t *testing.T) {
	levels := []string{"none", "read", "write"}
	for seed := range int64(500) {
		rnd := rand.New(rand.NewSource(seed))
		tree := []Descendant{}
		path := map[string][]string{"0": nil}
		ids := []string{"0"}
		for i := 1; i < 40; i++ {
			parent := ids[rnd.Intn(len(ids))]
			id := strconv.Itoa(i)
			path[id] = append(slices.Clone(path[parent]), parent)
			ids = append(ids, id)
			tree = append(tree, Descendant{Id: id, Ancestors: path[id]})
		}
		overrides := map[string]string{}
		for range rnd.Intn(10) {
			overrides[ids[1+rnd.Intn(len(ids)-1)]] = levels[rnd.Intn(3)]
		}

		want := map[string]string{}
		for _, d := range tree {
			want[d.Id] = "read"
		}
		for _, id := range ids { // a parent always comes before its children
			if own, ok := overrides[id]; ok {
				for _, d := range tree {
					if d.Id == id || slices.Contains(d.Ancestors, id) {
						want[d.Id] = own
					}
				}
			}
		}
		if got := PropagatedEdges(tree, "read", overrides); !reflect.DeepEqual(got, want) {
			t.Fatalf("seed %d: overrides %v\n got %v\nwant %v", seed, overrides, fmt.Sprint(got), fmt.Sprint(want))
		}
	}
}
