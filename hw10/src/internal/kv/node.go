package kv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// Modes a node can run in.
const (
	ModeLeader     = "leader"
	ModeFollower   = "follower"
	ModeLeaderless = "leaderless"
)

// Config is everything a node needs to know at start-up. Discoverability is static: every node is told
// the addresses of all the other nodes (docker-compose service names, or Cloud Map DNS names on AWS).
type Config struct {
	Mode   string
	ID     int      // unique per node; written into Version.N
	Peers  []string // base URLs of every OTHER node. The Leader / Write Coordinator replicates in this order.
	Leader string   // Leader-Follower followers only: Leader base URL, used to redirect writes

	W, R int // replication settings; N is always len(Peers)+1

	LeaderSendDelay    time.Duration // coordinator sleeps this long after each replication message (200 ms)
	FollowerWriteDelay time.Duration // a node sleeps this long when it receives a replicated write (100 ms)
	FollowerReadDelay  time.Duration // a follower sleeps this long when another node asks it for a value (50 ms)

	RPCTimeout time.Duration // per internal request
	Retries    int           // extra attempts for an internal request that fails
}

// DefaultDelays are the delays the assignment asks for.
func DefaultDelays(c *Config) {
	c.LeaderSendDelay = 200 * time.Millisecond
	c.FollowerWriteDelay = 100 * time.Millisecond
	c.FollowerReadDelay = 50 * time.Millisecond
}

// Node is one member of the cluster.
type Node struct {
	cfg    Config
	store  *Store
	client *http.Client

	mu   sync.RWMutex // guards w, r (they can change at run time through /config)
	w, r int

	// counters for /stats
	writes, writeFails, reads, quorumReads, disagreements, replIn, replApplied, replFailed atomic.Int64
}

// NewNode validates cfg and builds a node. W and R default to W=N, R=1.
func NewNode(cfg Config) (*Node, error) {
	switch cfg.Mode {
	case ModeLeader, ModeFollower, ModeLeaderless:
	default:
		return nil, fmt.Errorf("unknown mode %q", cfg.Mode)
	}
	if cfg.Mode == ModeFollower && cfg.Leader == "" {
		return nil, errors.New("a follower needs the Leader address")
	}
	if cfg.RPCTimeout == 0 {
		cfg.RPCTimeout = 3 * time.Second
	}
	n := len(cfg.Peers) + 1
	if cfg.W == 0 {
		cfg.W = n
	}
	if cfg.R == 0 {
		cfg.R = 1
	}
	if err := checkWR(cfg.W, cfg.R, n); err != nil {
		return nil, err
	}
	return &Node{
		cfg:   cfg,
		store: NewStore(),
		w:     cfg.W,
		r:     cfg.R,
		client: &http.Client{Transport: &http.Transport{
			MaxIdleConns:        1000,
			MaxIdleConnsPerHost: 200, // the default is 2, which forces new TCP connections under load
			IdleConnTimeout:     90 * time.Second,
		}},
	}, nil
}

func checkWR(w, r, n int) error {
	if w < 1 || w > n || r < 1 || r > n {
		return fmt.Errorf("need 1 <= W,R <= N (got W=%d R=%d N=%d)", w, r, n)
	}
	return nil
}

// N is the number of nodes in the cluster.
func (n *Node) N() int { return len(n.cfg.Peers) + 1 }

// WR returns the current W and R.
func (n *Node) WR() (int, int) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.w, n.r
}

// Store exposes the local store (tests use it).
func (n *Node) Store() *Store { return n.store }

// Handler returns the HTTP API.
//
// Client API:   POST /set {"key","value"} -> 201   GET /get?key=K -> 200 | 404
// Testing API:  GET /local_read?key=K (this node's own copy, no delay, no quorum)
// Cluster API:  GET|POST /config {"w","r"}   GET /health   GET /stats
// Internal:     POST /internal/replicate   GET /internal/read   POST /internal/config
func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /set", n.handleSet)
	mux.HandleFunc("GET /get", n.handleGet)
	mux.HandleFunc("GET /local_read", n.handleLocalRead)
	mux.HandleFunc("GET /config", n.handleGetConfig)
	mux.HandleFunc("POST /config", n.handleSetConfig)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "ok", "mode": n.cfg.Mode, "id": n.cfg.ID})
	})
	mux.HandleFunc("GET /stats", n.handleStats)
	mux.HandleFunc("POST /internal/replicate", n.handleReplicate)
	mux.HandleFunc("GET /internal/read", n.handleInternalRead)
	mux.HandleFunc("POST /internal/config", n.handleInternalConfig)
	return mux
}

// ---------- client API ----------

type setReq struct {
	Key   string  `json:"key"`
	Value *string `json:"value"` // pointer so a missing value is an error but "" is a valid value
}

// ReadResp is the body of /get, /local_read and /internal/read.
type ReadResp struct {
	Key       string  `json:"key"`
	Found     bool    `json:"found"`
	Value     string  `json:"value"`
	Version   Version `json:"version"`
	Node      int     `json:"node"`                // node that answered the client
	Replicas  int     `json:"replicas,omitempty"`  // how many copies were compared (R)
	Disagreed bool    `json:"disagreed,omitempty"` // the R copies were not all the same version
}

func (n *Node) handleSet(w http.ResponseWriter, req *http.Request) {
	if n.cfg.Mode == ModeFollower {
		// All writes go to the Leader. A redirect would not work here: the Leader's address is an internal
		// name (a Docker service name / private DNS) that the client often can't resolve. So the follower
		// forwards the request and passes the Leader's answer back unchanged.
		n.forwardToLeader(w, req)
		return
	}
	var body setReq
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeErr(w, 400, "body must be JSON {\"key\":..., \"value\":...}")
		return
	}
	if body.Key == "" {
		writeErr(w, 400, "key cannot be empty")
		return
	}
	if body.Value == nil {
		writeErr(w, 400, "value is required (the empty string is allowed)")
		return
	}
	v, acks, err := n.CoordinateWrite(body.Key, *body.Value)
	if err != nil {
		n.writeFails.Add(1)
		writeJSON(w, 503, map[string]any{"error": err.Error(), "key": body.Key, "version": v, "acks": acks})
		return
	}
	n.writes.Add(1)
	writeJSON(w, 201, map[string]any{"key": body.Key, "version": v, "acks": acks, "node": n.cfg.ID})
}

func (n *Node) forwardToLeader(w http.ResponseWriter, req *http.Request) {
	var body bytes.Buffer
	if _, err := body.ReadFrom(req.Body); err != nil {
		writeErr(w, 400, "could not read body")
		return
	}
	fwd, _ := http.NewRequestWithContext(req.Context(), http.MethodPost, n.cfg.Leader+"/set", &body)
	fwd.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(fwd)
	if err != nil {
		writeErr(w, 502, "leader unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// CoordinateWrite runs the write on this node (the Leader, or the Leaderless Write Coordinator).
//
//  1. Pick a new version and store the value locally (this is ack #1).
//  2. A background goroutine sends the write to every peer ONE AT A TIME, in Peers order, sleeping
//     LeaderSendDelay after each message, and reports each result on a channel.
//  3. This function returns as soon as W nodes (including this one) have the value. The goroutine keeps
//     going, so every node gets every write even when W < N; that's what "replicates to all nodes" means.
//
// If the peers run out before W acks, the write returns an error. The value is NOT rolled back on the
// nodes that did get it (same as Dynamo-style systems); a later write with a higher version replaces it.
func (n *Node) CoordinateWrite(key, value string) (Version, int, error) {
	v := n.store.NextVersion(key, value, n.cfg.ID)
	want, _ := n.WR()
	acks := 1
	if acks >= want || len(n.cfg.Peers) == 0 {
		go n.replicateAll(key, Entry{Value: value, Version: v}, nil)
		return v, acks, nil
	}
	results := make(chan bool, len(n.cfg.Peers)) // buffered: the goroutine never blocks after we return
	go n.replicateAll(key, Entry{Value: value, Version: v}, results)
	for acks < want {
		ok, more := <-results
		if !more {
			return v, acks, fmt.Errorf("only %d of W=%d nodes acknowledged the write", acks, want)
		}
		if ok {
			acks++
		}
	}
	return v, acks, nil
}

func (n *Node) replicateAll(key string, e Entry, results chan<- bool) {
	body, _ := json.Marshal(map[string]any{"key": key, "value": e.Value, "version": e.Version})
	for _, peer := range n.cfg.Peers {
		ok := n.post(peer+"/internal/replicate", body)
		if !ok {
			n.replFailed.Add(1)
			log.Printf("replicate %s v%d.%d to %s failed", key, e.Version.C, e.Version.N, peer)
		}
		time.Sleep(n.cfg.LeaderSendDelay)
		if results != nil {
			results <- ok
		}
	}
	if results != nil {
		close(results)
	}
}

func (n *Node) handleGet(w http.ResponseWriter, req *http.Request) {
	key := req.URL.Query().Get("key")
	if key == "" {
		writeErr(w, 400, "key cannot be empty")
		return
	}
	n.reads.Add(1)
	_, r := n.WR()
	var resp ReadResp
	if r <= 1 {
		resp = n.local(key)
	} else {
		var err error
		resp, err = n.QuorumRead(key, r)
		if err != nil {
			writeJSON(w, 503, map[string]any{"error": err.Error(), "key": key})
			return
		}
	}
	if !resp.Found {
		writeJSON(w, 404, resp)
		return
	}
	writeJSON(w, 200, resp)
}

// QuorumRead reads this node's copy plus R-1 copies from other nodes (picked at random, asked in
// parallel) and returns the one with the highest version. If a peer fails, the next random peer is asked
// instead, so one dead node doesn't fail the read as long as R nodes are still up.
//
// Why random peers are enough: a write is acknowledged once W nodes have it, and R + W > N means any
// R nodes overlap any W nodes in at least one node. So for W=1/R=5 (we read everyone, including the
// Leader) and W=3/R=3 (3+3 > 5), the newest acknowledged version is always in the set we read.
func (n *Node) QuorumRead(key string, r int) (ReadResp, error) {
	n.quorumReads.Add(1)
	copies := []ReadResp{n.local(key)}
	peers := append([]string(nil), n.cfg.Peers...)
	rand.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })

	type result struct {
		resp ReadResp
		err  error
	}
	ch := make(chan result, len(peers))
	ask := func(peer string) {
		resp, err := n.fetch(peer + "/internal/read?key=" + url.QueryEscape(key))
		ch <- result{resp, err}
	}
	need, next, inflight := r-1, 0, 0
	for ; next < len(peers) && inflight < need; next++ {
		go ask(peers[next])
		inflight++
	}
	for got := 0; got < need; {
		if inflight == 0 {
			return ReadResp{}, fmt.Errorf("only %d of R=%d nodes answered", got+1, r)
		}
		res := <-ch
		inflight--
		if res.err != nil {
			log.Printf("read %s: %v", key, res.err)
			if next < len(peers) {
				go ask(peers[next])
				next++
				inflight++
			}
			continue
		}
		copies = append(copies, res.resp)
		got++
	}

	best := copies[0]
	disagreed := false
	for _, c := range copies[1:] {
		if c.Found != best.Found || c.Version != best.Version {
			disagreed = true
		}
		if c.Found && (!best.Found || best.Version.Less(c.Version)) {
			best = c
		}
	}
	if disagreed {
		n.disagreements.Add(1)
	}
	best.Key, best.Node, best.Replicas, best.Disagreed = key, n.cfg.ID, r, disagreed
	return best, nil
}

func (n *Node) local(key string) ReadResp {
	e, ok := n.store.Get(key)
	return ReadResp{Key: key, Found: ok, Value: e.Value, Version: e.Version, Node: n.cfg.ID}
}

// handleLocalRead is the "sneaky" testing endpoint: this node's own copy, no delay, no quorum.
func (n *Node) handleLocalRead(w http.ResponseWriter, req *http.Request) {
	key := req.URL.Query().Get("key")
	if key == "" {
		writeErr(w, 400, "key cannot be empty")
		return
	}
	resp := n.local(key)
	if !resp.Found {
		writeJSON(w, 404, resp)
		return
	}
	writeJSON(w, 200, resp)
}

// ---------- internal API ----------

func (n *Node) handleReplicate(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Key     string  `json:"key"`
		Value   string  `json:"value"`
		Version Version `json:"version"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Key == "" {
		writeErr(w, 400, "bad replicate body")
		return
	}
	n.replIn.Add(1)
	time.Sleep(n.cfg.FollowerWriteDelay) // simulated write to storage
	applied := n.store.Apply(body.Key, Entry{Value: body.Value, Version: body.Version})
	if applied {
		n.replApplied.Add(1)
	}
	writeJSON(w, 200, map[string]any{"applied": applied})
}

func (n *Node) handleInternalRead(w http.ResponseWriter, req *http.Request) {
	if n.cfg.Mode != ModeLeader {
		time.Sleep(n.cfg.FollowerReadDelay) // a follower answering another node's read
	}
	writeJSON(w, 200, n.local(req.URL.Query().Get("key")))
}

// ---------- configuration ----------

type wrBody struct {
	W int `json:"w"`
	R int `json:"r"`
}

func (n *Node) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	wv, rv := n.WR()
	writeJSON(w, 200, map[string]any{"mode": n.cfg.Mode, "id": n.cfg.ID, "n": n.N(), "w": wv, "r": rv, "peers": n.cfg.Peers})
}

// handleSetConfig changes W and R on this node and pushes the change to every other node, so a single
// call (to any node) reconfigures the whole cluster. Every node needs R because any node can serve a read.
func (n *Node) handleSetConfig(w http.ResponseWriter, req *http.Request) {
	var body wrBody
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeErr(w, 400, "body must be JSON {\"w\":3,\"r\":3}")
		return
	}
	if err := n.setWR(body); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	raw, _ := json.Marshal(body)
	failed := []string{}
	for _, p := range n.cfg.Peers {
		if !n.post(p+"/internal/config", raw) {
			failed = append(failed, p)
		}
	}
	status := 200
	if len(failed) > 0 {
		status = 502 // this node changed, some peers didn't: the cluster is mixed until you retry
	}
	writeJSON(w, status, map[string]any{"n": n.N(), "w": body.W, "r": body.R, "failed_peers": failed})
}

func (n *Node) handleInternalConfig(w http.ResponseWriter, req *http.Request) {
	var body wrBody
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeErr(w, 400, "bad config body")
		return
	}
	if err := n.setWR(body); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, body)
}

func (n *Node) setWR(b wrBody) error {
	if err := checkWR(b.W, b.R, n.N()); err != nil {
		return err
	}
	n.mu.Lock()
	n.w, n.r = b.W, b.R
	n.mu.Unlock()
	log.Printf("config: N=%d W=%d R=%d", n.N(), b.W, b.R)
	return nil
}

func (n *Node) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{
		"id": n.cfg.ID, "mode": n.cfg.Mode, "keys": n.store.Len(),
		"writes": n.writes.Load(), "write_failures": n.writeFails.Load(),
		"reads": n.reads.Load(), "quorum_reads": n.quorumReads.Load(), "quorum_disagreements": n.disagreements.Load(),
		"replicate_in": n.replIn.Load(), "replicate_applied": n.replApplied.Load(), "replicate_failed_out": n.replFailed.Load(),
	})
}

// ---------- HTTP helpers ----------

// post sends an internal POST, retrying on network errors and 5xx. It returns true on a 2xx.
func (n *Node) post(url string, body []byte) bool {
	for attempt := 0; attempt <= n.cfg.Retries; attempt++ {
		if attempt > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), n.cfg.RPCTimeout)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := n.client.Do(req)
		if err == nil {
			_, _ = drain(resp)
			cancel()
			if resp.StatusCode < 300 {
				return true
			}
			if resp.StatusCode < 500 {
				return false // a 4xx won't get better on retry
			}
			continue
		}
		cancel()
	}
	return false
}

func (n *Node) fetch(url string) (ReadResp, error) {
	var out ReadResp
	var lastErr error
	for attempt := 0; attempt <= n.cfg.Retries; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), n.cfg.RPCTimeout)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := n.client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		err = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		cancel()
		if err == nil && resp.StatusCode == 200 {
			return out, nil
		}
		lastErr = fmt.Errorf("%s: status %d %v", url, resp.StatusCode, err)
	}
	return out, lastErr
}

func drain(resp *http.Response) (int64, error) {
	defer resp.Body.Close()
	var buf bytes.Buffer
	return buf.ReadFrom(resp.Body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
