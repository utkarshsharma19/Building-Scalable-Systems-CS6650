package kv

import (
	"encoding/json"
	"io"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLeaderlessInconsistencyWindow (W=N=5, R=1):
//  1. write to a random node, which becomes the Write Coordinator;
//  2. while it is replicating, plain get requests to the other nodes return the old value (inconsistent);
//  3. after the Coordinator acknowledges, a get from the Coordinator returns the new value;
//  4. after the Coordinator acknowledges, a get from any other node returns the new value.
func TestLeaderlessInconsistencyWindow(t *testing.T) {
	c := newCluster(t, ModeLeaderless)
	configure(t, c.urls[0], 5, 1)
	const rounds = 5
	inconsistentRounds := 0
	for round := 0; round < rounds; round++ {
		key := uniqueKey("ll")
		coord := rand.IntN(len(c.urls))
		set(t, c.urls[coord], key, "old")

		done := make(chan setResult, 1)
		go func() { done <- set(t, c.urls[coord], key, "new") }()

		stale := 0
		var w setResult
	window:
		for {
			select {
			case w = <-done:
				break window
			default:
			}
			for i, u := range c.urls {
				if i == coord {
					continue
				}
				if r := get(t, u, key); r.Value != "new" {
					stale++
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if w.status != 201 {
			t.Fatalf("set: status %d", w.status)
		}
		if stale > 0 {
			inconsistentRounds++
		}

		if r := get(t, c.urls[coord], key); r.Value != "new" || r.Version != w.version {
			t.Errorf("read from Coordinator after ack: %+v", r)
		}
		for i, u := range c.urls {
			if i == coord {
				continue
			}
			if r := get(t, u, key); r.Value != "new" || r.Version != w.version {
				t.Errorf("read from node %d after ack: %+v", i, r)
			}
		}
		t.Logf("round %d: coordinator node %d, %d stale gets during the window", round, coord, stale)
	}
	if inconsistentRounds == 0 {
		t.Errorf("expected stale reads inside the update window")
	}
}

// TestLeaderlessConcurrentWritersConverge: two different coordinators write the same key at the same
// time. Both writes are acknowledged; afterwards every node holds the same winner, the one with the
// higher (counter, node ID) version.
func TestLeaderlessConcurrentWritersConverge(t *testing.T) {
	c := newCluster(t, ModeLeaderless)
	configure(t, c.urls[0], 5, 1)
	key := uniqueKey("ll-conflict")
	var wg sync.WaitGroup
	results := make([]setResult, 2)
	for i, node := range []int{1, 3} {
		wg.Add(1)
		go func(i, node int) {
			defer wg.Done()
			results[i] = set(t, c.urls[node], key, "from-node-"+string(rune('0'+node)))
		}(i, node)
	}
	wg.Wait()
	winner := results[0].version
	if winner.Less(results[1].version) {
		winner = results[1].version
	}
	time.Sleep(300 * time.Millisecond)
	var first ReadResp
	for i, u := range c.urls {
		r := localRead(t, u, key)
		if i == 0 {
			first = r.ReadResp
		}
		if r.Version != winner || r.Value != first.Value {
			t.Errorf("node %d holds %+v, want version %v", i, r.ReadResp, winner)
		}
	}
}

func stringsReader(s string) io.Reader { return strings.NewReader(s) }

func jsonDecode(r io.Reader, v any) error { return json.NewDecoder(r).Decode(v) }
