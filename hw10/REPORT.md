# HW10: Dealing with Replication

**Utkarsh Sharma** · CS6650 Fall 2026 · Code: https://github.com/utkarshsharma19/Building-Scalable-Systems-CS6650/tree/main/hw10

## 1. Summary

I built one in-memory key-value service in Go that runs as a Leader-Follower database or a Leaderless database (N = 5 in both). I tested three Leader-Follower setups (W=5/R=1, W=1/R=5, W=3/R=3) and Leaderless W=5/R=1, each at 1%, 10%, 50% and 90% writes. That is 16 runs of 60 s at 200 requests per second, about 12,000 requests per run.

Main results:

- Every setup kept its promise. In all 16 runs, **0 reads** returned something older than a write that was already acknowledged, and there were 0 errors.
- Reads *during* a write's replication window were often stale: up to 33% of reads for W=5/R=1, up to 28% for Leaderless, up to 6% for W=3/R=3, and **0%** for W=1/R=5.
- Latency is set almost fully by the sleeps. Each follower update costs 300 ms (100 ms follower + 200 ms leader), so a W=5 write takes about 1.2 s, a W=3 write 0.6 s and a W=1 write 1 ms. An R=1 read takes about 1 ms and an R>1 read about 52 ms.
- On average latency per request, W=5/R=1 wins at 1% writes (14 ms) and W=1/R=5 wins at 10%, 50% and 90% writes (48, 27, 8 ms). W=1/R=5 has a durability cost (Section 6).

## 2. What I built

One Go binary (`src/cmd/kvnode`) with an environment variable `MODE` = `leader`, `follower` or `leaderless`. Each node is told the addresses of all the other nodes when it starts (`PEERS`), using Docker Compose service names (or Cloud Map DNS names on AWS). Values live in a Go map and are lost on restart.

API: `POST /set {"key","value"}` returns 201 (400 if the key is empty; `""` is a valid value). `GET /get?key=` returns 200 or 404. `GET /local_read?key=` returns this node's own copy (testing only). `POST /config {"w","r"}` changes W and R; a call to any node is passed on to all nodes.

**Versions.** Every value has a version `{C, N}`: C is a counter, N is the ID of the node that wrote it. Versions are compared by C, then N. The Leader just adds 1 to the counter. In Leaderless, two nodes can write the same key at the same time, so each node also moves its counter past every version it receives, and N breaks ties. That way every node picks the same winner. A node never replaces a newer version with an older one, so replication messages that arrive out of order are harmless.

**What happens on a write.** The node that gets the write (the Leader, or any Leaderless node, which becomes the Write Coordinator) does this:

1. It picks the next version and stores the value locally. That counts as 1 ack.
2. A background goroutine sends the write to the other 4 nodes **one at a time**. After each message the coordinator sleeps 200 ms. Each receiving node sleeps 100 ms, then stores the value if the version is newer.
3. The client gets 201 as soon as W nodes have the value. The goroutine keeps going, so all 5 nodes get every write, even with W=1. If fewer than W nodes answer, the client gets 503.

So a write costs 300 ms per follower: W=5 is about 1.2 s, W=3 about 0.6 s, W=1 about 1 ms. Follower 4 is always updated last, about 1.2 s after the Leader.

**What happens on a read.** With R=1 the node answers from its own copy with no sleep. With R>1 the node reads its own copy plus R-1 random other nodes in parallel and returns the newest version. A follower sleeps 50 ms before it answers another node. Any node can serve a quorum read, which is why every node knows every other node and why `/config` goes to all nodes.

**Why each setup is consistent once a write is acknowledged.**

- W=5/R=1: all 5 nodes have the value before the client gets 201, so any one copy is current.
- W=1/R=5: only the Leader is sure to have it, but the read asks all 5 nodes, so the Leader's copy is always in the set.
- W=3/R=3: 3 + 3 > 5, so any 3 nodes read share at least one node with the 3 nodes written.
- Leaderless W=5/R=1: same as the first case. The coordinator waits for all 5 before it answers.

**Errors.** Internal calls have a 3 s timeout and 1 retry. If a follower is down, W=5 writes fail with 503 (only 4 acks are possible), but W=3 writes still work. A quorum read that hits a dead node asks another node instead. A failed write is not undone on the nodes that already got it; the next write to that key replaces it. I did not build read repair or hinted handoff, so a node that missed a write stays behind until the key is written again. Followers forward writes to the Leader instead of redirecting, because the Leader's Docker name can't be resolved from outside.

## 3. Unit tests

The tests are in `src/internal/kv/*_test.go`. They start 5 real HTTP servers in one process with the real 200/100/50 ms delays. The same tests also run against the Docker clusters (set `KV_LF_NODES` / `KV_LL_NODES`). All tests passed both ways with `-race`. The logs are in `results/tests-*.txt`.

| Test | What it checks | Result |
|---|---|---|
| `TestLeaderFollowerConsistency` | For each of the 3 setups: set on the Leader; after the ack, get from the Leader and from all 4 Followers returns the new value and version | pass, all 3 setups |
| `TestLeaderFollowerInconsistencyWindow` | Set on the Leader; while it is replicating, `local_read` on the Followers | old value seen in 5 of 5 writes, every setup |
| `TestLeaderFollowerInconsistencyUnderLoad` | 12 writers on 3 keys; compare each Follower's `local_read` with the Leader's | 956 of 1,872 Follower reads behind the Leader (Docker run) |
| `TestLeaderlessInconsistencyWindow` | Set on a random node; during the window, get from the other nodes; after the ack, get from the coordinator and the others | 72 to 94 stale gets per write during the window; all consistent after the ack |
| `TestLeaderlessConcurrentWritersConverge` | Two coordinators write the same key at once | all 5 nodes end on the same value |
| `TestFollowerDown` | One Follower stopped | W=5 gives 503; W=3 writes and R=3 reads still work |
| `TestAPIValidation`, `TestFollowerForwardsWrites` | empty key 400, empty value OK, missing key 404, bad W/R 400, writes sent to a Follower | pass |
| store tests | versions never go backwards; 500 concurrent writes get 500 different versions | pass |

## 4. Load-test method

### How the test generator works

The load tester is `src/cmd/loadtest` (Go). For each run it:

1. Sets W and R with `POST /config`.
2. Makes 100 new keys for the run and writes each one once, then waits 2 s, so reads of cold keys find a value.
3. Sends **200 requests per second for 60 s, open-loop**. Every 5 ms a ticker starts a new request in its own goroutine. I did not use a fixed pool of workers that wait for replies, because a 1.2 s write would then slow down everything behind it and hide the real latency.
4. Picks write or read using the write share (1, 10, 50 or 90%). In Leader-Follower, writes go to the Leader and reads go to a random node (so about 1 in 5 reads hit the Leader). In Leaderless, both go to a random node.
5. Logs every request: start time, latency, node, role, status, version returned, whether it was stale, and the time since the last write to the same key. Files: `results/<run>.csv.gz` and `results/summary.jsonl`.

All 16 runs used the same settings and the same random seed, so all four databases got exactly the same sequence of keys and operations. The clusters ran in Docker on my laptop (5 containers per database, real HTTP between them). Container-to-container latency is under 1 ms, so the 200/100/50 ms sleeps decide the results. Terraform for AWS (ECS Fargate, one service per node, Cloud Map DNS) is in `terraform/`.

### How it makes reads and writes hit the same key close together

It uses two things:

1. **Few keys, picked with a Zipf distribution (s = 1.1).** With this skew the hottest key gets 23% of all requests and the top 10 keys get 62% (I checked this from the logs). At 200 requests per second, the hottest key is used about 46 times per second, about once every 22 ms. That is much shorter than the 1.2 s replication window, so reads keep landing on a key while a write to it is still spreading. If keys were picked evenly from 100 keys, each key would be used only about once every 500 ms. With a large key space, a read would almost never land inside a write's window.
2. **Reads favor recently written keys.** The generator keeps the last 16 keys it wrote. Half of the reads pick a key from that list instead of from the Zipf distribution. At 10% writes, those 16 writes were sent in the last 0.8 s, and at 50% in the last 0.16 s. So these reads land inside or just after a write's window because of how they are picked, not by luck. This matters most at 1% writes, where writes are rare (2 per second).

The right column of Figures 1 to 4 shows the gap between a read and the last write to the same key. The median gap is 2.6 s at 1% writes, 380 ms at 10%, 75 ms at 50% and 45 ms at 90%. The gaps step in multiples of 5 ms because requests start on a 5 ms ticker.

### How stale reads are counted

For every key the client remembers the newest version it has seen, from a write ack or from any read. A read is **stale** if it returns an older version than that (or a 404 when a version is known). For example, the Leader acked version 9, or an earlier read already returned version 9, and then a Follower returns version 8.

I also count **stale vs acked**: older than a write that was already acknowledged when the read was sent. This is what each N/R/W setup promises, so it should always be 0. For R>1 reads, the server also reports when the R copies did not match, which shows how often the "return the newest version" code had to choose.

## 5. Results

| Run | Reads | Writes | Read p50 / p99 (ms) | Write p50 / p99 (ms) | Stale reads | Stale vs acked | R copies did not match |
|---|---|---|---|---|---|---|---|
| LF W5 R1, 1% w | 11,825 | 117 | 1.4 / 11.0 | 1212 / 1235 | 824 (7.0%) | 0 | - |
| LF W5 R1, 10% w | 10,790 | 1,177 | 1.2 / 8.2 | 1209 / 1269 | 3,219 (29.8%) | 0 | - |
| LF W5 R1, 50% w | 5,822 | 6,056 | 0.9 / 56.9 | 1208 / 1513 | 1,909 (32.8%) | 0 | - |
| LF W5 R1, 90% w | 1,187 | 10,714 | 0.8 / 37.4 | 1206 / 1434 | 194 (16.3%) | 0 | - |
| LF W1 R5, 1% w | 11,823 | 117 | 52.1 / 63.5 | 1 / 3 | 0 | 0 | 2,270 |
| LF W1 R5, 10% w | 10,733 | 1,171 | 52.0 / 66.4 | 1 / 9 | 0 | 0 | 7,926 |
| LF W1 R5, 50% w | 5,839 | 6,067 | 51.8 / 84.1 | 1 / 19 | 0 | 0 | 5,181 |
| LF W1 R5, 90% w | 1,185 | 10,689 | 52.2 / 115.7 | 1 / 47 | 0 | 0 | 1,082 |
| LF W3 R3, 1% w | 11,794 | 117 | 52.2 / 117.8 | 605 / 618 | 70 (0.6%) | 0 | 1,835 |
| LF W3 R3, 10% w | 10,780 | 1,177 | 52.0 / 59.0 | 604 / 613 | 383 (3.6%) | 0 | 7,120 |
| LF W3 R3, 50% w | 5,856 | 6,085 | 51.7 / 58.2 | 603 / 612 | 355 (6.1%) | 0 | 4,927 |
| LF W3 R3, 90% w | 1,190 | 10,761 | 51.7 / 69.2 | 603 / 682 | 33 (2.8%) | 0 | 1,027 |
| Leaderless, 1% w | 11,790 | 117 | 1.4 / 11.9 | 1212 / 1563 | 801 (6.8%) | 0 | - |
| Leaderless, 10% w | 10,765 | 1,175 | 1.3 / 7.3 | 1209 / 1265 | 2,980 (27.7%) | 0 | - |
| Leaderless, 50% w | 5,862 | 6,091 | 0.7 / 4.3 | 1206 / 1217 | 1,332 (22.7%) | 0 | - |
| Leaderless, 90% w | 1,193 | 10,772 | 0.6 / 4.3 | 1206 / 1220 | 77 (6.5%) | 0 | - |

All stale reads in Leader-Follower came from Followers (0 from the Leader). In Leaderless, 95% came from nodes that were not the coordinator of the last write. Full table with p95 and per-role counts: `results/summary-table.md`.

![](charts/latency-w01.png)
*Figure 1) 1% writes / 99% reads. Top: latency histograms (log x-axis) and read-after-write gap. Bottom: share of requests slower than x (log-log), which shows the long tail, and the gap as a cumulative curve.*

![](charts/latency-w10.png)
*Figure 2) 10% writes / 90% reads.*

![](charts/latency-w50.png)
*Figure 3) 50% writes / 50% reads.*

![](charts/latency-w90.png)
*Figure 4) 90% writes / 10% reads.*

![](charts/stale-reads.png)
*Figure 5) Stale reads as a percent of all reads, per setup and write share.*

## 6. Discussion

### Why the latency looks like this

The histograms are narrow spikes because the sleeps are fixed and much bigger than the network time.

- **Writes** cost 300 ms for every follower the client has to wait for: W=5 waits for 4 (1.2 s), W=3 for 2 (0.6 s), W=1 for none (about 1 ms). Leaderless W=5 is the same 1.2 s.
- **Reads** with R=1 never leave the node (about 1 ms). Reads with R=3 or R=5 ask other nodes in parallel, so they cost one 50 ms follower sleep plus a little, about 52 ms, whether R is 3 or 5.

**Long tail.** The tails are small compared to the sleeps but they are there. W=5/R=1 at 50% writes has a read p99 of 57 ms against a p50 of 0.9 ms, and a write p99 of 1.5 s against 1.2 s. Leaderless at the same load has a read p99 of 4.3 ms and a write p99 of 1.22 s. The slow reads happened in bursts in only 3 seconds of the run (seconds 18, 38, 48), and they hit the Leader and the Followers at the same time. I think two things add up here. First, in Leader-Follower one node coordinates every write: at 50% writes the Leader has about 100 new writes per second, each sending 4 messages one after another, so about 120 replication goroutines are always running on one node. In Leaderless that work is spread over 5 nodes. Second, all 10 containers share my laptop's Docker VM, so a pause there hits every node. I did not fully prove the second part. W=1/R=5 has its own tail at 90% writes (read p99 116 ms, write p99 47 ms) for the same reason: the Leader is handling about 180 writes per second plus its share of quorum reads.

### Why some reads are stale

A read is stale only if it lands on a node that has not got the latest write yet. Two facts from the logs show this clearly (W=5/R=1, 10% writes):

| | Follower 1 | Follower 2 | Follower 3 | Follower 4 |
|---|---|---|---|---|
| Stale reads | 4.5% | 32% | 50% | 61% |

| Time since last write to the key | 0 to 0.3 s | 0.3 to 0.6 s | 0.6 to 0.9 s | 0.9 to 1.2 s | over 1.2 s |
|---|---|---|---|---|---|
| Stale Follower reads | 55% | 51% | 35% | 11% | **0%** |

Follower 1 is updated first (about 0.1 s after the Leader) and Follower 4 last (about 1.0 s after). After 1.2 s every node has the write, and stale reads drop to exactly 0. So the inconsistency window is the 1.2 s replication time, as designed.

- **W=1/R=5 had 0 stale reads** because every read includes the Leader, and the Leader has every write the moment it gets it. Its R copies disagreed thousands of times (7,926 at 10% writes), which shows the "pick the newest" code doing real work.
- **W=3/R=3 had a few stale reads** (up to 6%). They are not a broken quorum: stale vs acked is 0. They happen when one read includes the Leader and sees a write that is still in progress, and the next read picks 3 nodes that don't have it yet. The quorum only covers acknowledged writes.
- **W=5/R=1 and Leaderless had the most** because an R=1 read on a Follower just returns that node's copy.

**Why stale reads peak at 10 to 50% writes.** At 1% writes only about 2 writes per second are in flight, so most reads find a key that is not changing. At 90% writes there are few reads (10%), and the client mostly learns about new versions from write acks. With W=5 an ack means every node already has that version, so a later read can't be older than it. The stale count is highest when there are both plenty of writes in flight and plenty of reads to see them.

**Leaderless vs W=5/R=1.** They behave almost the same: same write latency, same R=1 reads, a similar number of stale reads (Leaderless is a bit lower at 50%: 22.7% vs 32.8%). One difference is that each Leaderless node sends to the others in a different order, so no single node is always last. Another is that its tail latency is lower because no single node does all the write work.

### Which Leader-Follower setup is best for each read/write ratio

Mean latency per request (reads and writes together, ms):

| Write share | W=5 R=1 | W=1 R=5 | W=3 R=3 | Leaderless |
|---|---|---|---|---|
| 1% | **14** | 52 | 60 | 14 |
| 10% | 121 | **48** | 107 | 121 |
| 50% | 626 | **27** | 333 | 615 |
| 90% | 1,099 | **8** | 551 | 1,086 |

- **1% writes: W=5/R=1.** Almost every request is a 1 ms local read, and the 1.2 s write cost is paid rarely. The two setups break even at about 4% writes: 0.04 × 1,210 ms ≈ 0.96 × 51 ms. The cost is that reads during a write's window can be stale (7%).
- **10%, 50% and 90% writes: W=1/R=5.** Once writes are more than a few percent, a 1.2 s write costs more than a 52 ms read, so it is cheaper to make writes fast and pay on reads. It also had 0 stale reads. **But** W=1 means the client is told "done" when only the Leader has the value. If the Leader crashes in the next 1.2 s, an acknowledged write is lost. R=5 also means one dead node fails every read.
- **W=3/R=3 is never the fastest, but it is the safest.** Every acknowledged write is on 3 nodes, and reads and writes both keep working with 2 of 5 nodes down. W=5 fails writes with 1 node down and R=5 fails reads with 1 node down. If I had to run one setup for real data at any ratio, I would pick W=3/R=3 and accept about 0.6 s writes and 52 ms reads.

### Which database for which application

- **Leader-Follower W=5/R=1:** read-heavy data that changes rarely and where a short window of old data is OK, e.g. product catalog, user profiles, config. Reads are fast from any replica, and reads scale by adding followers.
- **Leader-Follower W=1/R=5:** write-heavy data that can lose the last second of writes, e.g. metrics, click logs, telemetry. Avoid it for anything where an acknowledged write must not be lost.
- **Leader-Follower W=3/R=3:** data that must be correct and survive node failures, e.g. orders, account balances, inventory. A single leader also gives one clear order of writes for each key.
- **Leaderless W=N/R=1:** any node can take writes, so there is no single node everyone depends on, and the write load is spread out. This suits shopping carts or session data, and setups across several data centers, where taking a write is more important than one global order. Concurrent writes to the same key are settled by last-writer-wins, so one of them is silently dropped. That is fine for a cart or a session, and not fine for a counter or a bank balance.

## 7. Part I: TurboQuant and what I learned about scalability

TurboQuant (Google Research, ICLR 2026) compresses the vectors inside an LLM's KV cache and in vector search indexes to about 3 bits per number with no accuracy loss reported. Google reports at least a 6x smaller KV cache and up to 8x faster attention-logit computation on H100 GPUs (4-bit vs 32-bit keys). It works in two steps. First, it randomly rotates each vector and quantizes it with PolarQuant, which uses a fixed angle grid so it needs no per-block scale values. Second, it adds a 1-bit QJL correction on the leftover error so inner products (attention scores) are not biased. It needs no training and no tuning to the data.

How it connects to things from this course:

- **Find the real bottleneck.** In HW6 and HW8, adding CPU didn't help when the limit was somewhere else (connections, the database). For long-context LLMs the limit is GPU memory and memory bandwidth for the KV cache, not compute. TurboQuant attacks exactly that, and the 8x speedup comes from moving fewer bytes.
- **State is what makes scaling hard.** This homework was about copying state between nodes, and every byte of state costs time to write and to send. The KV cache is per-user state that grows with context length. Making each piece of state 6x smaller means 6x more users or more context on the same GPU, before you need to scale out.
- **Per-item overhead adds up at scale.** Normal quantization stores 1 to 2 extra bits of scale values per number. That sounds small, but at 3 bits per number it is a 30 to 60% overhead. It is like per-request overhead in our load tests: small for one request, large at millions. TurboQuant's main idea is to remove that overhead.
- **No coordination and no preprocessing.** TurboQuant does not depend on the data, so each vector can be compressed the moment it arrives, with no training pass and no index rebuild ("near-zero preprocessing time" for vector search). That is the same reason stateless services scale out easily: nothing has to be agreed on first. It matters for our final project's photo search too, where new vectors arrive all the time.
- **Trade exactness for scale, but bound the error.** Like choosing W and R, TurboQuant chooses how much error to accept (3.5 bits had no loss; 2.5 bits a little) in exchange for speed and memory. Its residual step is like a quorum read here: a cheap main path, plus a small step that corrects the result so the answer is still right on average.

## 8. AI use

I used Claude (Claude Code) to help write the Go code, the unit tests, the Terraform, the load tester, the chart script and a first draft of this report. I ran every test and load test myself, checked the numbers against the raw logs, and I can explain how every part works (the README has handover notes).
