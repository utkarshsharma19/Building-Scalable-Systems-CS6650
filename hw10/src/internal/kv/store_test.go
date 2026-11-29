package kv

import (
	"sync"
	"testing"
)

func TestVersionOrder(t *testing.T) {
	cases := []struct {
		a, b Version
		less bool
	}{
		{Version{1, 0}, Version{2, 0}, true},
		{Version{2, 0}, Version{1, 4}, false},
		{Version{3, 1}, Version{3, 2}, true}, // same counter: higher node ID wins (Leaderless tie-break)
		{Version{3, 2}, Version{3, 2}, false},
	}
	for _, c := range cases {
		if got := c.a.Less(c.b); got != c.less {
			t.Errorf("%v.Less(%v) = %v, want %v", c.a, c.b, got, c.less)
		}
	}
}

func TestApplyNeverGoesBackwards(t *testing.T) {
	s := NewStore()
	if !s.Apply("k", Entry{"new", Version{5, 0}}) {
		t.Fatal("first apply should store")
	}
	if s.Apply("k", Entry{"old", Version{4, 0}}) {
		t.Fatal("an older version must not overwrite a newer one (out-of-order replication)")
	}
	if s.Apply("k", Entry{"dup", Version{5, 0}}) {
		t.Fatal("the same version must not be applied twice")
	}
	if e, _ := s.Get("k"); e.Value != "new" {
		t.Fatalf("got %q, want new", e.Value)
	}
}

func TestNextVersionIsUniqueUnderConcurrency(t *testing.T) {
	s := NewStore()
	const n = 500
	seen := make(chan Version, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seen <- s.NextVersion("hot", "x", 0)
		}()
	}
	wg.Wait()
	close(seen)
	got := map[Version]bool{}
	for v := range seen {
		if got[v] {
			t.Fatalf("version %v handed out twice", v)
		}
		got[v] = true
	}
	if e, _ := s.Get("hot"); e.Version.C != n {
		t.Fatalf("final counter %d, want %d", e.Version.C, n)
	}
}

func TestLamportClockMovesPastReplicatedWrites(t *testing.T) {
	s := NewStore()
	s.Apply("a", Entry{"from node 3", Version{10, 3}})
	// A new local write on another key must still be newer than anything this node has seen.
	if v := s.NextVersion("b", "x", 1); v.C != 11 {
		t.Fatalf("got counter %d, want 11", v.C)
	}
	if v := s.NextVersion("a", "y", 1); !(Version{10, 3}).Less(v) {
		t.Fatalf("local write %v should beat replicated {10 3}", v)
	}
}
