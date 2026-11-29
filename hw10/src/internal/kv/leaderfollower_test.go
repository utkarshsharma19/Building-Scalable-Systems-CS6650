package kv

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// The three Leader-Follower configurations from the assignment (N = 5).
var lfConfigs = []struct {
	name string
	w, r int
}{
	{"W5R1", 5, 1},
	{"W1R5", 1, 5},
	{"W3R3", 3, 3},
}

// TestLeaderFollowerConsistency: after the Leader acknowledges a write, a read from the Leader and a
// read from every Follower return the new value, in all three configurations.
func TestLeaderFollowerConsistency(t *testing.T) {
	c := newCluster(t, ModeLeader)
	for _, cfg := range lfConfigs {
		t.Run(cfg.name, func(t *testing.T) {
			configure(t, c.leader(), cfg.w, cfg.r)
			for _, u := range c.urls { // the config reached every node
				if n := nodeConfig(t, u); n.w != cfg.w || n.r != cfg.r {
					t.Fatalf("%s has W=%d R=%d, want W=%d R=%d", u, n.w, n.r, cfg.w, cfg.r)
				}
			}
			for round := 0; round < 3; round++ {
				key := uniqueKey("lf-" + cfg.name)
				// Write twice so "consistent" means "the second value", not just "some value".
				set(t, c.leader(), key, "first")
				value := fmt.Sprintf("second-%d", round)
				w := set(t, c.leader(), key, value)
				if w.status != 201 {
					t.Fatalf("set: status %d", w.status)
				}
				if r := get(t, c.leader(), key); r.status != 200 || r.Value != value || r.Version != w.version {
					t.Errorf("read from Leader: %+v, want %q %v", r, value, w.version)
				}
				for _, f := range c.followers() {
					if r := get(t, f, key); r.status != 200 || r.Value != value || r.Version != w.version {
						t.Errorf("read from Follower %s: %+v, want %q %v", f, r, value, w.version)
					}
				}
			}
		})
	}
}

// TestLeaderFollowerInconsistencyWindow uses the sneaky local_read endpoint to look at each Follower's
// own copy while the Leader is still replicating. The Leader updates Followers one at a time
// (100 ms follower write + 200 ms leader sleep each), so Follower 4 is behind for about 1.2 s.
func TestLeaderFollowerInconsistencyWindow(t *testing.T) {
	c := newCluster(t, ModeLeader)
	for _, cfg := range lfConfigs {
		t.Run(cfg.name, func(t *testing.T) {
			configure(t, c.leader(), cfg.w, cfg.r)
			const rounds = 5
			staleSeen := 0
			for round := 0; round < rounds; round++ {
				key := uniqueKey("window-" + cfg.name)
				set(t, c.leader(), key, "old")
				if !waitConverged(t, c, key, "old", 3*time.Second) {
					t.Fatalf("cluster never converged on the old value")
				}

				done := make(chan setResult, 1)
				go func() { done <- set(t, c.leader(), key, "new") }()

				// Poll every Follower's local copy until the write is acknowledged AND has reached everyone.
				stale := 0
				acked := false
				for !acked || !allHave(t, c, key, "new") {
					select {
					case w := <-done:
						if w.status != 201 {
							t.Fatalf("set new: status %d", w.status)
						}
						acked = true
					default:
					}
					for _, f := range c.followers() {
						if r := localRead(t, f, key); r.Value != "new" {
							stale++
						}
					}
					time.Sleep(20 * time.Millisecond)
				}
				if stale > 0 {
					staleSeen++
				}
			}
			t.Logf("%s: inconsistency seen through local_read in %d of %d writes", cfg.name, staleSeen, rounds)
			if staleSeen == 0 {
				t.Errorf("expected local_read to expose the update window at least once")
			}
		})
	}
}

// TestLeaderFollowerInconsistencyUnderLoad repeats the window test with many concurrent writers on a
// few keys ("high load") and counts how many local_reads saw a Follower behind the Leader.
func TestLeaderFollowerInconsistencyUnderLoad(t *testing.T) {
	c := newCluster(t, ModeLeader)
	configure(t, c.leader(), 5, 1)
	keys := []string{uniqueKey("load-a"), uniqueKey("load-b"), uniqueKey("load-c")}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				set(t, c.leader(), keys[(i+j)%len(keys)], fmt.Sprintf("w%d-%d", i, j))
			}
		}(i)
	}
	behind, total := 0, 0
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, k := range keys {
			l := localRead(t, c.leader(), k)
			for _, f := range c.followers() {
				total++
				if r := localRead(t, f, k); r.Version.Less(l.Version) {
					behind++
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	t.Logf("under load: %d of %d follower local_reads were behind the Leader", behind, total)
	if behind == 0 {
		t.Errorf("expected stale follower copies under load")
	}
}

// TestFollowerForwardsWrites: a write sent to a Follower is forwarded to the Leader.
func TestFollowerForwardsWrites(t *testing.T) {
	c := newCluster(t, ModeLeader)
	configure(t, c.leader(), 5, 1)
	key := uniqueKey("forward")
	if w := set(t, c.followers()[0], key, "v"); w.status != 201 {
		t.Fatalf("set via follower: status %d", w.status)
	}
	if r := localRead(t, c.leader(), key); r.Value != "v" {
		t.Fatalf("leader has %+v", r)
	}
}

// TestAPIValidation checks the edge cases in the spec: empty key, empty value, missing key, bad config.
func TestAPIValidation(t *testing.T) {
	c := newCluster(t, ModeLeader)
	configure(t, c.leader(), 5, 1)
	if w := set(t, c.leader(), "", "x"); w.status != 400 {
		t.Errorf("empty key: status %d, want 400", w.status)
	}
	key := uniqueKey("empty-value")
	if w := set(t, c.leader(), key, ""); w.status != 201 {
		t.Errorf("empty value: status %d, want 201", w.status)
	}
	if r := get(t, c.followers()[2], key); r.status != 200 || r.Value != "" {
		t.Errorf("empty value read: %+v", r)
	}
	if r := get(t, c.leader(), uniqueKey("missing")); r.status != 404 {
		t.Errorf("missing key: status %d, want 404", r.status)
	}
	if r := get(t, c.leader(), ""); r.status != 400 {
		t.Errorf("get empty key: status %d, want 400", r.status)
	}
	for _, bad := range [][2]int{{0, 1}, {6, 1}, {3, 0}, {3, 6}} {
		body := fmt.Sprintf(`{"w":%d,"r":%d}`, bad[0], bad[1])
		resp, err := httpc.Post(c.leader()+"/config", "application/json", stringsReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("config %s: status %d, want 400", body, resp.StatusCode)
		}
	}
	// a missing key on a quorum read is still a 404
	configure(t, c.leader(), 3, 3)
	if r := get(t, c.followers()[0], uniqueKey("missing")); r.status != 404 {
		t.Errorf("quorum read of missing key: status %d, want 404", r.status)
	}
}

// TestFollowerDown shows the error handling: with one Follower dead, W=5 writes fail with 503
// (only 4 acks are possible) but W=3 writes and R=3 reads still work.
func TestFollowerDown(t *testing.T) {
	c := newCluster(t, ModeLeader)
	if c.remote() {
		t.Skip("needs to stop a node; in-process only")
	}
	configure(t, c.leader(), 5, 1)
	c.servers[2].Close() // follower 2 dies

	if w := set(t, c.leader(), uniqueKey("down"), "x"); w.status != 503 {
		t.Errorf("W=5 with a dead follower: status %d, want 503", w.status)
	}

	// /config now reports the dead peer but still configures the rest.
	body := `{"w":3,"r":3}`
	resp, err := httpc.Post(c.leader()+"/config", "application/json", stringsReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Errorf("config with dead peer: status %d, want 502", resp.StatusCode)
	}
	key := uniqueKey("down")
	if w := set(t, c.leader(), key, "y"); w.status != 201 {
		t.Fatalf("W=3 with a dead follower: status %d, want 201", w.status)
	}
	for i, u := range c.urls {
		if i == 2 {
			continue
		}
		for j := 0; j < 5; j++ { // random peers: some reads will pick the dead node first and must retry
			if r := get(t, u, key); r.status != 200 || r.Value != "y" {
				t.Errorf("R=3 read from %s with a dead follower: %+v", u, r)
			}
		}
	}
}

func nodeConfig(t *testing.T, base string) struct{ w, r int } {
	t.Helper()
	resp, err := httpc.Get(base + "/config")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ W, R int }
	if err := jsonDecode(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	return struct{ w, r int }{out.W, out.R}
}

func allHave(t *testing.T, c *cluster, key, value string) bool {
	for _, u := range c.urls {
		if localRead(t, u, key).Value != value {
			return false
		}
	}
	return true
}
