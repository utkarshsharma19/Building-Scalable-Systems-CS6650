# HW10: Replicated key-value store (Leader-Follower and Leaderless)

**Report:** [REPORT.md](REPORT.md) · PDF: [HW10-Utkarsh-Sharma.pdf](HW10-Utkarsh-Sharma.pdf) · raw numbers: [results/summary-table.md](results/summary-table.md)

One Go binary (`kvnode`) runs as a **Leader**, a **Follower**, or a **Leaderless** node. N = 5 in both databases.

```
Leader-Follower                                   Leaderless (W=5, R=1)
client --set--> Leader --1--> follower1           client --set--> any node (Write Coordinator)
                       --2--> follower2                              --> the other 4 nodes, one at a time
                       --3--> follower3           client --get--> any node (answers from its own copy)
                       --4--> follower4
client --get--> any node (R copies, newest wins)
```

| Path | What it is |
|---|---|
| `src/internal/kv/store.go` | in-memory map + logical versions (`Version{C counter, N writer node}`) |
| `src/internal/kv/node.go` | HTTP API, write coordination (W), quorum reads (R), replication, config, error handling |
| `src/internal/kv/*_test.go` | unit tests: consistency, inconsistency windows, failures, API edge cases |
| `src/cmd/kvnode` | the node binary (configured by env vars) |
| `src/cmd/loadtest` | load-test client (open-loop, Zipf + recent-writes keys, staleness tracking) |
| `src/Dockerfile` | image for every node |
| `docker-compose.leader-follower.yml` | Leader + 4 Followers on ports 8081-8085 |
| `docker-compose.leaderless.yml` | 5 Leaderless nodes on ports 8091-8095 |
| `terraform/` | AWS deploy: ECS Fargate, one service per node, Cloud Map DNS for discovery, in-VPC load-test task |
| `results-aws/`, `screenshots/` | the AWS run: per-request CSVs, test logs, CloudWatch graphs, ECS / Cloud Map / log images |
| `scripts/run-all.sh` | the full load-test matrix (4 databases x 4 read/write ratios) |
| `scripts/make_charts.py` | charts + summary table from the results |
| `results/` | per-request CSVs (`*.csv.gz`), `summary.jsonl`, test logs, node stats |
| `charts/` | graphs used in the report |

## API

| Endpoint | What it does |
|---|---|
| `POST /set` `{"key":"k","value":"v"}` | write. 201 + `{"version":{"c":7,"n":0},"acks":5}`. 400 on empty key or missing value (`""` is a valid value). 503 if fewer than W nodes acked. On a Follower the request is forwarded to the Leader. |
| `GET /get?key=k` | read. 200 + `{"value","version","replicas","disagreed"}`, or 404. Reads R copies, returns the newest. |
| `GET /local_read?key=k` | testing only: this node's own copy, no delay, no quorum. |
| `GET /config`, `POST /config` `{"w":3,"r":3}` | show / change W and R. A POST to any node is pushed to all nodes (502 lists peers that didn't get it). |
| `GET /health`, `GET /stats` | liveness; counters (writes, quorum reads, disagreements, replication failures). |
| `POST /internal/replicate`, `GET /internal/read`, `POST /internal/config` | node-to-node only. |

Node env vars: `MODE`, `NODE_ID`, `PEERS` (other nodes, in replication order), `LEADER` (followers), `W`, `R`, `PORT`,
`LEADER_SEND_DELAY_MS=200`, `FOLLOWER_WRITE_DELAY_MS=100`, `FOLLOWER_READ_DELAY_MS=50`, `RPC_TIMEOUT_MS=3000`, `RPC_RETRIES=1`.

## How it works (handover notes)

**Write (`CoordinateWrite`).** The node that gets the write (Leader, or any Leaderless node) is the coordinator.
1. Under the store lock it picks a new version and saves the value locally. That is ack 1.
2. A background goroutine sends the write to each peer **one at a time** in `PEERS` order. After each message it sleeps 200 ms, then reports success or failure on a buffered channel. Each receiver sleeps 100 ms, then applies the write only if its version is newer than what it has.
3. The handler reads the channel until it has W acks, then returns 201. The goroutine keeps going, so every node gets every write even with W=1. If the channel closes before W acks, the handler returns 503.

So a write costs about 300 ms per follower: W=5 → ~1.2 s, W=3 → ~0.6 s, W=1 → ~1 ms. Follower 4 is always last, so it is behind for the longest time (~1.2 s after the Leader).

**Read (`handleGet` / `QuorumRead`).** R=1: the node answers from its own copy (no sleep). R>1: own copy + R-1 random other nodes asked in parallel (followers sleep 50 ms before answering; the Leader doesn't sleep), newest version wins. If a peer fails, the next random peer is asked. Any node can coordinate a quorum read, which is why every node knows every other node and why `/config` goes to all nodes.

**Why the three configs are consistent after an ack.** W=5/R=1: all 5 nodes have the value before the client hears 201, so any single copy is current. W=1/R=5: only the Leader is guaranteed to have it, but the read asks all 5, so the Leader's copy is always in the set. W=3/R=3: 3+3 > 5, so any 3 nodes read overlap the 3 nodes written in at least one node.

**Versions.** `Version{C, N}`, compared by C then N. On the Leader, C is one more than the largest counter the node has handed out, so it only grows. In Leaderless two coordinators can write the same key at the same time; each node's counter also moves past every replicated version it receives (a Lamport clock), and N (node ID) breaks ties so all nodes pick the same winner (last-writer-wins). Followers never accept an older version, so replication messages arriving out of order are harmless.

**Tricky bits.**
- The replication goroutine uses `context.Background()`, not the request context. Otherwise W<5 writes would stop replicating when the client's request finished.
- The results channel is buffered to len(peers) so the goroutine never blocks after the handler has returned.
- The version is picked and the value stored in one critical section, so two concurrent writes on the same node can't get the same version (`TestNextVersionIsUniqueUnderConcurrency`).
- Followers forward writes instead of redirecting: the Leader's address is a Docker / private DNS name the client can't resolve.

**Errors.** Internal calls have a 3 s timeout and 1 retry (4xx is not retried). A dead follower makes W=5 writes return 503 (only 4 acks possible) but W=3 writes and R=3 reads still work (`TestFollowerDown`). A failed write is not rolled back on nodes that already have it (same as Dynamo); the next write wins. There is no read repair, hinted handoff or anti-entropy, so a follower that missed a write stays behind until the key is written again. That's the first thing I'd add.

## Run it locally

```bash
docker compose -f docker-compose.leader-follower.yml up -d --build
docker compose -f docker-compose.leaderless.yml up -d
curl -s -X POST localhost:8081/config -d '{"w":3,"r":3}'
curl -s -X POST localhost:8081/set -d '{"key":"a","value":"1"}'
curl -s 'localhost:8085/get?key=a'
```

Tests (start their own in-process 5-node clusters, with the real delays; about 70 s):

```bash
cd src && go test -race -v ./...
# or against the Docker clusters:
KV_LF_NODES=http://localhost:8081,http://localhost:8082,http://localhost:8083,http://localhost:8084,http://localhost:8085 go test -v ./...
KV_LL_NODES=http://localhost:8091,http://localhost:8092,http://localhost:8093,http://localhost:8094,http://localhost:8095 go test -v -run Leaderless ./...
```

Load tests and charts:

```bash
scripts/run-all.sh 60s 200                      # ~20 min, writes results/
python3 -m venv .venv && .venv/bin/pip install matplotlib numpy markdown
.venv/bin/python scripts/make_charts.py         # charts/ + results/summary-table.md
```

## Deploy on AWS (done on 2026-11-30, results in `results-aws/`, screenshots in `screenshots/`)

```bash
cp terraform/terraform.tfvars.example terraform/terraform.tfvars   # set client_cidr (and LabRole if Learner Lab)
scripts/tf.sh init && scripts/tf.sh apply      # 10 node services + the load-test task definition + S3 bucket
scripts/aws-node-urls.sh hw10-cluster us-west-2 hw8   # public URL of every node (for curl from your IP)
scripts/aws-run-loadtest.sh hw8 us-west-2      # runs unit tests + all 16 load tests INSIDE the VPC, downloads to results-aws/
.venv/bin/python scripts/make_charts.py results-aws aws- "AWS"
.venv/bin/python scripts/aws_evidence.py <start> <end> hw8 us-west-2   # CloudWatch graphs + ECS/Cloud Map/log images (run before destroy)
scripts/tf.sh destroy
```

- Each node is its own ECS service (1 Fargate task, 0.25 vCPU / 512 MB, ARM64) registered in Cloud Map as `leader.hw10.local`, `follower1.hw10.local`, ... `node4.hw10.local`. `PEERS` uses those names.
- The load tester runs as a one-off Fargate task in the same VPC (`terraform/loadtest.tf`, `Dockerfile.loadtest`), so results don't include the ~75 ms internet round trip from a laptop. It uploads results to S3.
- `scripts/tf.sh` keeps `.terraform` and the state in `~/code/hw10-terraform/`, outside this iCloud-synced folder (iCloud evicted the provider binary in the middle of a run once).
- Cost: about $0.15/hour for the 10 nodes + load tester. Always destroy afterwards.

## AI use

AI helped me write efficient code with proper design principles.
