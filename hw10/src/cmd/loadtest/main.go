// loadtest drives a Leader-Follower or Leaderless cluster with a mix of reads and writes and records
// every request (latency, which node answered, version returned, whether it was stale).
//
// How keys are chosen ("local-in-time" traffic):
//   - a small key space (default 100 keys) with a Zipf distribution (s=1.1): the hottest key gets about
//     1 in 4 requests, the top 10 keys about 60%;
//   - and, for reads only, a "recent writes" buffer: with probability -recent the read picks one of the
//     last 16 keys that were written, so many reads land on a key while its write is still replicating.
//
// Requests are sent open-loop at a fixed rate (-rate per second), each in its own goroutine, so a slow
// write does not hold back the requests behind it (no coordinated omission).
//
// Staleness: the client keeps, per key, the newest version it has seen from any write ack or read.
// A read is "stale" if it returns an older version than that (or 404 when a version is known).
// "stale_acked" is stricter: older than the newest write that was already acknowledged when the read was sent.
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type version struct {
	C int64 `json:"c"`
	N int   `json:"n"`
}

func (v version) less(o version) bool { return v.C < o.C || (v.C == o.C && v.N < o.N) }

type keyState struct {
	mu          sync.Mutex
	lastWrite   time.Time // when the most recent write to this key was sent
	lastRead    time.Time
	lastCoord   int // node that coordinated the most recent write
	maxSeen     version
	maxAcked    version
	hasWritten  bool
	hasReadOnce bool
}

type record struct {
	op        string
	key       string
	node      int
	role      string
	startMs   float64
	latencyMs float64
	status    int
	ver       version
	stale     bool
	staleAck  bool
	gapMs     float64 // read: ms since the last write to this key was sent; write: ms since the last read
	disagreed bool
}

func main() {
	db := flag.String("db", "lf", "lf (Leader-Follower: first node is the Leader) or ll (Leaderless)")
	nodesFlag := flag.String("nodes", "http://localhost:8081,http://localhost:8082,http://localhost:8083,http://localhost:8084,http://localhost:8085", "comma-separated node URLs")
	wr := flag.String("config", "", "W,R to set on the cluster before the run (e.g. 3,3); empty = leave as is")
	writeRatio := flag.Float64("writes", 0.1, "fraction of requests that are writes")
	rate := flag.Float64("rate", 200, "requests per second (open loop)")
	dur := flag.Duration("duration", 60*time.Second, "how long to send requests")
	nKeys := flag.Int("keys", 100, "number of distinct keys")
	zipfS := flag.Float64("zipf", 1.1, "Zipf skew s (> 1); higher = hotter hot keys")
	recentP := flag.Float64("recent", 0.5, "probability a read picks one of the last 16 written keys")
	label := flag.String("label", "", "run name (default db-config-writes)")
	outDir := flag.String("out", "results", "directory for <label>.csv.gz and summary.jsonl")
	seed := flag.Uint64("seed", 1, "random seed")
	flag.Parse()

	nodes := strings.Split(*nodesFlag, ",")
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConns: 2000, MaxIdleConnsPerHost: 500}}

	w, r := currentConfig(client, nodes[0])
	if *wr != "" {
		parts := strings.Split(*wr, ",")
		w, _ = strconv.Atoi(parts[0])
		r, _ = strconv.Atoi(parts[1])
		body, _ := json.Marshal(map[string]int{"w": w, "r": r})
		resp, err := client.Post(nodes[0]+"/config", "application/json", bytes.NewReader(body))
		if err != nil || resp.StatusCode != 200 {
			log.Fatalf("config %s: %v %v", *wr, err, resp)
		}
		resp.Body.Close()
	}
	if *label == "" {
		*label = fmt.Sprintf("%s-W%dR%d-w%02.0f", *db, w, r, *writeRatio*100)
	}

	keys := make([]string, *nKeys)
	states := make([]*keyState, *nKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s-k%03d", *label, i) // fresh keys per run so runs don't affect each other
		states[i] = &keyState{}
	}

	// Preload every key once so reads of cold keys aren't just 404s, then let replication finish.
	log.Printf("%s: preloading %d keys", *label, len(keys))
	var pre sync.WaitGroup
	for i := range keys {
		pre.Go(func() {
			node := 0
			if *db == "ll" {
				node = i % len(nodes)
			}
			v, st := doSet(client, nodes[node], keys[i], "init")
			if st == 201 {
				states[i].maxSeen, states[i].maxAcked, states[i].lastCoord = v, v, node
			}
		})
	}
	pre.Wait()
	time.Sleep(2 * time.Second)

	rng := rand.New(rand.NewPCG(*seed, 42))
	var rngMu sync.Mutex
	zipf := rand.NewZipf(rng, *zipfS, 1, uint64(*nKeys-1))
	var recentMu sync.Mutex
	recent := make([]int, 0, 16)

	var (
		recMu   sync.Mutex
		recs    []record
		seq     atomic.Int64
		running sync.WaitGroup
	)
	start := time.Now()
	interval := time.Duration(float64(time.Second) / *rate)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	log.Printf("%s: %.0f req/s for %s, %.0f%% writes, W=%d R=%d", *label, *rate, *dur, *writeRatio*100, w, r)

	for now := range ticker.C {
		if now.Sub(start) >= *dur {
			break
		}
		rngMu.Lock()
		isWrite := rng.Float64() < *writeRatio
		useRecent := rng.Float64() < *recentP
		ki := int(zipf.Uint64())
		pick := rng.IntN(len(nodes))
		ri := rng.IntN(16)
		rngMu.Unlock()

		if isWrite {
			recentMu.Lock()
			if len(recent) == 16 {
				recent = recent[1:]
			}
			recent = append(recent, ki)
			recentMu.Unlock()
		} else if useRecent {
			recentMu.Lock()
			if len(recent) > 0 {
				ki = recent[ri%len(recent)]
			}
			recentMu.Unlock()
		}

		running.Add(1)
		go func(isWrite bool, ki, pick int) {
			defer running.Done()
			st := states[ki]
			rec := record{key: keys[ki], gapMs: -1}
			t0 := time.Now()
			rec.startMs = ms(t0.Sub(start))

			if isWrite {
				node := pick
				if *db == "lf" {
					node = 0 // all writes go to the Leader
				}
				st.mu.Lock()
				if st.hasReadOnce {
					rec.gapMs = ms(t0.Sub(st.lastRead))
				}
				st.lastWrite, st.hasWritten, st.lastCoord = t0, true, node
				st.mu.Unlock()

				v, code := doSet(client, nodes[node], keys[ki], fmt.Sprintf("v%d", seq.Add(1)))
				rec.op, rec.node, rec.status, rec.ver = "write", node, code, v
				rec.latencyMs = ms(time.Since(t0))
				rec.role = role(*db, node, node)
				if code == 201 {
					st.mu.Lock()
					if st.maxSeen.less(v) {
						st.maxSeen = v
					}
					if st.maxAcked.less(v) {
						st.maxAcked = v
					}
					st.mu.Unlock()
				}
			} else {
				node := pick // reads go to any node
				st.mu.Lock()
				seenAtSend, ackedAtSend, coord := st.maxSeen, st.maxAcked, st.lastCoord
				if st.hasWritten {
					rec.gapMs = ms(t0.Sub(st.lastWrite))
				}
				st.lastRead, st.hasReadOnce = t0, true
				st.mu.Unlock()

				resp, code := doGet(client, nodes[node], keys[ki])
				rec.op, rec.node, rec.status, rec.ver = "read", node, code, resp.Version
				rec.latencyMs = ms(time.Since(t0))
				rec.role = role(*db, node, coord)
				rec.disagreed = resp.Disagreed
				if code == 200 || code == 404 {
					rec.stale = resp.Version.less(seenAtSend)
					rec.staleAck = resp.Version.less(ackedAtSend)
					st.mu.Lock()
					if st.maxSeen.less(resp.Version) {
						st.maxSeen = resp.Version
					}
					st.mu.Unlock()
				}
			}
			recMu.Lock()
			recs = append(recs, rec)
			recMu.Unlock()
		}(isWrite, ki, pick)
	}
	log.Printf("%s: waiting for in-flight requests", *label)
	running.Wait()
	elapsed := time.Since(start)

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		log.Fatal(err)
	}
	slices.SortFunc(recs, func(a, b record) int {
		if a.startMs < b.startMs {
			return -1
		}
		return 1
	})
	writeCSV(filepath.Join(*outDir, *label+".csv.gz"), recs)
	sum := summarize(*label, *db, w, r, *writeRatio, *rate, elapsed, recs)
	line, _ := json.Marshal(sum)
	f, err := os.OpenFile(filepath.Join(*outDir, "summary.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	f.Write(append(line, '\n'))
	f.Close()
	fmt.Println(string(line))
}

func role(db string, node, coord int) string {
	if db == "lf" {
		if node == 0 {
			return "leader"
		}
		return "follower"
	}
	if node == coord {
		return "coordinator"
	}
	return "non-coordinator"
}

func currentConfig(c *http.Client, base string) (int, int) {
	resp, err := c.Get(base + "/config")
	if err != nil {
		log.Fatalf("cluster not reachable at %s: %v", base, err)
	}
	defer resp.Body.Close()
	var out struct{ W, R int }
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.W, out.R
}

func doSet(c *http.Client, base, key, value string) (version, int) {
	body, _ := json.Marshal(map[string]string{"key": key, "value": value})
	resp, err := c.Post(base+"/set", "application/json", bytes.NewReader(body))
	if err != nil {
		return version{}, 0
	}
	defer resp.Body.Close()
	var out struct {
		Version version `json:"version"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.Version, resp.StatusCode
}

type getResp struct {
	Version   version `json:"version"`
	Disagreed bool    `json:"disagreed"`
}

func doGet(c *http.Client, base, key string) (getResp, int) {
	resp, err := c.Get(base + "/get?key=" + url.QueryEscape(key))
	if err != nil {
		return getResp{}, 0
	}
	defer resp.Body.Close()
	var out getResp
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out, resp.StatusCode
}

func writeCSV(path string, recs []record) {
	f, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	cw := csv.NewWriter(gz)
	defer cw.Flush()
	cw.Write([]string{"op", "key", "node", "role", "start_ms", "latency_ms", "status", "ver_c", "ver_n", "stale", "stale_acked", "gap_ms", "disagreed"})
	for _, r := range recs {
		cw.Write([]string{r.op, r.key, strconv.Itoa(r.node), r.role, f3(r.startMs), f3(r.latencyMs), strconv.Itoa(r.status),
			strconv.FormatInt(r.ver.C, 10), strconv.Itoa(r.ver.N), b(r.stale), b(r.staleAck), f3(r.gapMs), b(r.disagreed)})
	}
}

type latency struct {
	Count                          int
	Mean, P50, P95, P99, P999, Max float64
}

func lat(xs []float64) latency {
	if len(xs) == 0 {
		return latency{}
	}
	slices.Sort(xs)
	p := func(q float64) float64 { return xs[min(len(xs)-1, int(q*float64(len(xs))))] }
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return latency{len(xs), s / float64(len(xs)), p(.5), p(.95), p(.99), p(.999), xs[len(xs)-1]}
}

func summarize(label, db string, w, r int, ratio, rate float64, elapsed time.Duration, recs []record) map[string]any {
	var rl, wl, gaps []float64
	errs, stale, staleAck, disagreed := 0, 0, 0, 0
	readsByRole, staleByRole := map[string]int{}, map[string]int{}
	for _, x := range recs {
		ok := (x.op == "write" && x.status == 201) || (x.op == "read" && (x.status == 200 || x.status == 404))
		if !ok {
			errs++
			continue
		}
		if x.op == "write" {
			wl = append(wl, x.latencyMs)
			continue
		}
		rl = append(rl, x.latencyMs)
		readsByRole[x.role]++
		if x.gapMs >= 0 {
			gaps = append(gaps, x.gapMs)
		}
		if x.stale {
			stale++
			staleByRole[x.role]++
		}
		if x.staleAck {
			staleAck++
		}
		if x.disagreed {
			disagreed++
		}
	}
	return map[string]any{
		"label": label, "db": db, "w": w, "r": r, "write_ratio": ratio, "target_rate": rate,
		"elapsed_s": elapsed.Seconds(), "requests": len(recs), "errors": errs,
		"throughput": float64(len(recs)-errs) / elapsed.Seconds(),
		"read":       lat(rl), "write": lat(wl), "read_after_write_gap": lat(gaps),
		"stale_reads": stale, "stale_reads_vs_acked": staleAck, "stale_by_role": staleByRole, "reads_by_role": readsByRole,
		"quorum_disagreements": disagreed,
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
func f3(x float64) string        { return strconv.FormatFloat(x, 'f', 3, 64) }
func b(x bool) string {
	if x {
		return "1"
	}
	return "0"
}
