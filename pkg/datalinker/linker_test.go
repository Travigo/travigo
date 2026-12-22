package datalinker

import (
	"reflect"
	"testing"
)

func TestMergeOverlappingIdentifierGroupsBuildsConnectedComponents(t *testing.T) {
	groups := [][]string{
		{"a", "b"},
		{"d", "e"},
		{"b", "c"},
		{"x"},
		{"c", "d"},
	}

	merged := mergeOverlappingIdentifierGroups(groups)
	expected := [][]string{
		{"a", "b", "c", "d", "e"},
		{"x"},
	}
	if !reflect.DeepEqual(merged, expected) {
		t.Fatalf("expected %v, got %v", expected, merged)
	}
}

func TestMergeOverlappingIdentifierGroupsRemovesDuplicates(t *testing.T) {
	merged := mergeOverlappingIdentifierGroups([][]string{{"a", "a", "b"}, {"b", "c"}})
	expected := [][]string{{"a", "b", "c"}}
	if !reflect.DeepEqual(merged, expected) {
		t.Fatalf("expected %v, got %v", expected, merged)
	}
}

func TestLinkerBatchPreservesConnectedGroups(t *testing.T) {
	groups := mergeOverlappingIdentifierGroups([][]string{{"a", "b"}, {"c", "d"}, {"e", "f"}, {"d", "g", "h"}, {"i"}})
	for _, want := range []int{1, 1, 2} {
		n := linkerBatchLength(groups, 3)
		if n != want {
			t.Fatalf("batch of %v has %d groups, want %d", groups, n, want)
		}
		groups = groups[n:]
	}
	if len(groups) != 0 {
		t.Fatal(groups)
	}
}

func mergeOverlappingIdentifierGroups(groups [][]string) [][]string {
	index := newIdentifierGroups()
	for _, group := range groups {
		index.add(group)
	}
	return index.finish()
}
