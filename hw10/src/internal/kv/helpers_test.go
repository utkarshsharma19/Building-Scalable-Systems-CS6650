package kv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// cluster is a set of node URLs. urls[0] is the Leader in Leader-Follower mode.
//
// By default the tests start 5 real HTTP servers in this process (httptest), wired to each other exactly
// like the Docker deployment, with the real 200/100/50 ms delays. Set KV_LF_NODES / KV_LL_NODES to a
// comma-separated list of base URLs (Leader first) to run the same tests against a deployed cluster:
//
//	KV_LF_NODES=http://localhost:8081,...,http://localhost:8085 go test ./...
type cluster struct {
	urls    []string
	servers []*httptest.Server // nil when remote
	nodes   []*Node            // nil when remote
}

func (c *cluster) remote() bool { return c.servers == nil }

func (c *cluster) leader() string      { return c.urls[0] }
func (c *cluster) followers() []string { return c.urls[1:] }

func newCluster(t *testing.T, mode string) *cluster {
	t.Helper()
	envName := "KV_LF_NODES"
	if mode == ModeLeaderless {
		envName = "KV_LL_NODES"
	}
	if v := os.Getenv(envName); v != "" {
		return &cluster{urls: strings.Split(v, ",")}
	}
	if os.Getenv("KV_LF_NODES")+os.Getenv("KV_LL_NODES") != "" {
		t.Skipf("remote run: %s not set", envName)
	}

	const n = 5
	c := &cluster{}
	handlers := make([]http.Handler, n)
	var mu sync.RWMutex
	for i := 0; i < n; i++ {
		i := i
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.RLock()
			h := handlers[i]
			mu.RUnlock()
			h.ServeHTTP(w, r)
		}))
		c.servers = append(c.servers, srv)
		c.urls = append(c.urls, srv.URL)
	}
	for i := 0; i < n; i++ {
		cfg := Config{ID: i, Retries: 0, RPCTimeout: time.Second}
		DefaultDelays(&cfg)
		for j := 0; j < n; j++ {
			if j != i {
				cfg.Peers = append(cfg.Peers, c.urls[j])
			}
		}
		switch {
		case mode == ModeLeaderless:
			cfg.Mode = ModeLeaderless
		case i == 0:
			cfg.Mode = ModeLeader
		default:
			cfg.Mode, cfg.Leader = ModeFollower, c.urls[0]
		}
		node, err := NewNode(cfg)
		if err != nil {
			t.Fatal(err)
		}
		c.nodes = append(c.nodes, node)
		mu.Lock()
		handlers[i] = node.Handler()
		mu.Unlock()
	}
	t.Cleanup(func() {
		for _, s := range c.servers {
			s.Close()
		}
	})
	return c
}

var httpc = &http.Client{Timeout: 10 * time.Second}

type setResult struct {
	status  int
	version Version
}

func set(t *testing.T, base, key, value string) setResult {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"key": key, "value": value})
	resp, err := httpc.Post(base+"/set", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Errorf("set %s: %v", key, err)
		return setResult{}
	}
	defer resp.Body.Close()
	var out struct {
		Version Version `json:"version"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return setResult{resp.StatusCode, out.Version}
}

type readResult struct {
	status int
	ReadResp
}

func read(t *testing.T, base, path, key string) readResult {
	t.Helper()
	resp, err := httpc.Get(base + path + "?key=" + url.QueryEscape(key))
	if err != nil {
		t.Errorf("%s %s: %v", path, key, err)
		return readResult{}
	}
	defer resp.Body.Close()
	var out ReadResp
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return readResult{resp.StatusCode, out}
}

func get(t *testing.T, base, key string) readResult       { return read(t, base, "/get", key) }
func localRead(t *testing.T, base, key string) readResult { return read(t, base, "/local_read", key) }

func configure(t *testing.T, base string, w, r int) {
	t.Helper()
	body, _ := json.Marshal(map[string]int{"w": w, "r": r})
	resp, err := httpc.Post(base+"/config", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("config W=%d R=%d: status %d", w, r, resp.StatusCode)
	}
}

func uniqueKey(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// waitConverged polls local_read on every node until they all hold value (or the deadline passes).
func waitConverged(t *testing.T, c *cluster, key, value string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		all := true
		for _, u := range c.urls {
			if r := localRead(t, u, key); r.status != 200 || r.Value != value {
				all = false
				break
			}
		}
		if all {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}
