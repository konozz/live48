package cmd

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseWatchOwners(t *testing.T) {
	owners, err := parseWatchOwners(" 1,2,1,,3 ")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"1", "2", "3"}
	if !reflect.DeepEqual(owners, want) {
		t.Fatalf("owners = %#v, want %#v", owners, want)
	}
}

func TestWatchCandidatesFirstRunUsesInitialRecentLives(t *testing.T) {
	lives := []historyLive{
		{ID: "105", Title: "newest"},
		{ID: "103", Title: "middle"},
		{ID: "101", Title: "oldest"},
	}

	candidates, err := watchCandidates(lives, 0, true, 2)
	if err != nil {
		t.Fatal(err)
	}

	got := candidateIDs(candidates)
	want := []int64{103, 105}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidate ids = %#v, want %#v", got, want)
	}
}

func TestWatchCandidatesExistingCacheUsesNewerLives(t *testing.T) {
	lives := []historyLive{
		{ID: "105"},
		{ID: "103"},
		{ID: "101"},
	}

	candidates, err := watchCandidates(lives, 102, false, 1)
	if err != nil {
		t.Fatal(err)
	}

	got := candidateIDs(candidates)
	want := []int64{103, 105}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidate ids = %#v, want %#v", got, want)
	}
}

func TestWatchCacheRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live48.json")
	cache := watchCache{"owner1": 123, "owner2": 456}

	if err := saveWatchCache(path, cache); err != nil {
		t.Fatal(err)
	}
	got, err := loadWatchCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, cache) {
		t.Fatalf("cache = %#v, want %#v", got, cache)
	}
}

func candidateIDs(candidates []watchLive) []int64 {
	ids := make([]int64, len(candidates))
	for i, candidate := range candidates {
		ids[i] = candidate.numericID
	}
	return ids
}
