// kvnode runs one node of the replicated KV store. Everything is configured with environment variables:
//
//	MODE        leader | follower | leaderless
//	NODE_ID     unique integer per node (Leader is usually 0)
//	PEERS       comma-separated addresses of every OTHER node, e.g. "follower1:8080,follower2:8080".
//	            The Leader / Write Coordinator replicates to them in this order.
//	LEADER      followers only: the Leader's address (writes sent to a follower are redirected there)
//	W, R        replication settings (default W=N, R=1); can be changed later with POST /config
//	PORT        listen port (default 8080)
//	LEADER_SEND_DELAY_MS, FOLLOWER_WRITE_DELAY_MS, FOLLOWER_READ_DELAY_MS   (defaults 200, 100, 50)
//	RPC_TIMEOUT_MS (default 3000), RPC_RETRIES (default 1)
package main

import (
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"hw10/kv/internal/kv"
)

func main() {
	cfg := kv.Config{
		Mode:    env("MODE", kv.ModeLeader),
		ID:      envInt("NODE_ID", 0),
		Peers:   addrs(os.Getenv("PEERS")),
		W:       envInt("W", 0),
		R:       envInt("R", 0),
		Retries: envInt("RPC_RETRIES", 1),
	}
	if l := os.Getenv("LEADER"); l != "" {
		cfg.Leader = addrs(l)[0]
	}
	cfg.LeaderSendDelay = ms("LEADER_SEND_DELAY_MS", 200)
	cfg.FollowerWriteDelay = ms("FOLLOWER_WRITE_DELAY_MS", 100)
	cfg.FollowerReadDelay = ms("FOLLOWER_READ_DELAY_MS", 50)
	cfg.RPCTimeout = ms("RPC_TIMEOUT_MS", 3000)

	node, err := kv.NewNode(cfg)
	if err != nil {
		log.Fatal(err)
	}
	w, r := node.WR()
	port := env("PORT", "8080")
	log.Printf("kvnode mode=%s id=%d N=%d W=%d R=%d peers=%v leader=%q port=%s",
		cfg.Mode, cfg.ID, node.N(), w, r, cfg.Peers, cfg.Leader, port)
	srv := &http.Server{Addr: ":" + port, Handler: node.Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// addrs turns "a:8080, http://b:8080" into ["http://a:8080", "http://b:8080"].
func addrs(s string) []string {
	var out []string
	for a := range strings.SplitSeq(s, ",") {
		a = strings.TrimSpace(strings.TrimRight(a, "/"))
		if a == "" {
			continue
		}
		if !strings.HasPrefix(a, "http://") && !strings.HasPrefix(a, "https://") {
			a = "http://" + a
		}
		out = append(out, a)
	}
	return out
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("%s=%q is not an integer", k, v)
	}
	return i
}

func ms(k string, def int) time.Duration { return time.Duration(envInt(k, def)) * time.Millisecond }
