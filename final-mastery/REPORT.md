# Final Mastery: Album Store Report

Utkarsh Sharma (ChaosArena nickname `utkarshsharma19`). Best score: **190 / 190** (110 correctness + 80 load).

| Submission | Score | Change before it | S12 p95 (upload → completed) |
|---|---|---|---|
| 1 | 182 | first version | 4290 ms (7/15) |
| 2 | 185 | photos table key changed to `photo_id` | 2983 ms (10/15) |
| 3 | 190 | grouped seq requests + warm connections | 1251 ms (15/15) |

Full ChaosArena reports are in `results/`. A longer version of this report is in [REPORT-DETAILED.md](REPORT-DETAILED.md).

**1. Roughly how many submissions did it take before you passed all critical scenarios, and what was the most common failure?**
One: my first submission passed all critical scenarios (S1–S5) and all correctness scenarios (S1–S10), because I tested first with my own checker (`cmd/arena`). After that, my only failure was S12 being too slow, and it took 3 submissions to reach 190. Before submitting, my first AWS deploy failed because my free-plan account does not allow `c7g` servers, so I switched to `m7i-flex.large`.

**2. Where are your photo files stored, and why did you pick that over other options?**
In a private S3 bucket, as `albums/<album_id>/photos/<photo_id>`. The `url` is a presigned link (a temporary download link for one file). I picked S3 for three reasons: both servers can read the same files, it does not lose data, and a deleted file's link stops working right away, which the delete tests check. I avoided local disk, because one server can't see another's disk, and a CDN, because a cached copy could still be served after a delete.

**3. Describe your deployment setup — how many instances, what cloud services, and how they connect to each other.**
Everything runs in AWS us-west-2 and is built with Terraform. ChaosArena calls an Application Load Balancer. It sends each request to one of **2 EC2 servers** (`m7i-flex.large`, in two different availability zones, managed by an Auto Scaling Group). Those servers use **DynamoDB** (on-demand, 3 tables) for data and **S3** for photo files. The servers get access through an IAM role, so no keys are stored on them. At boot each server downloads the Go binary from S3 and runs it with systemd, and I use SSM for logs and redeploys instead of SSH.

**4. Did you use a reverse proxy or load balancer? If so, what role does it play in your architecture?**
Yes, an ALB. It gives one fixed URL, splits traffic across the 2 servers, and checks `/health` every 5 s. If a server fails the check, the ALB stops sending it traffic and the Auto Scaling Group replaces it, which also allows updates with no downtime. I set the Go server's idle timeout (180 s) longer than the ALB's (60 s). Otherwise the ALB could reuse a connection the server had just closed and return 502 errors.

**5. How does your background worker get notified that there's a new photo to process? Did you use a queue, polling, or something else?**
I use an in-memory queue: a buffered Go channel read by 128 worker goroutines on each server, with no polling. The POST handler does four things in order: saves the file to a local staging folder, writes a `processing` record, puts a job on the channel, and returns 202. I chose this over SQS because it skips a network call, so photos complete faster. The trade-off is in Q7.

**6. The spec requires that `seq` is assigned in the POST handler, not the background worker. Why does that matter, and how did you ensure correctness under concurrent uploads to the same album?**
The client gets `seq` in the 202 response, so it must exist before background work starts. It must also follow upload order, while workers finish in random order. Each album has one counter item in DynamoDB that I increase with an atomic `ADD`. DynamoDB applies updates to one item one at a time, so no two uploads get the same number, even on different servers. For speed, each server groups uploads to the same album that arrive at the same moment into one `ADD k` call and hands out the k numbers in arrival order. Numbers stay unique with no gaps (1, 2, 3…); in my test, 500 requests needed only 6 database calls.

**7. What happens in your system if the worker crashes or fails halfway through processing a photo?**
A failed S3 upload is retried 3 times and then the photo is marked `failed`. If the program crashes or restarts, the file is still in the staging folder and the record still says `processing`. On startup, `Recover()` puts those files back in the queue (a unit test covers this). If a photo is deleted while the worker is still uploading it, the worker's final update only succeeds if the photo still exists, so the worker deletes the file it uploaded and the photo stays deleted. The weak spot: if a whole server dies and is replaced, its disk is lost and those photos stay `processing` (see Q15).

**8. What does your database schema look like? What tables or collections did you create and why?**
Three DynamoDB tables:
- `albums` (key `album_id`): title, description, owner.
- `photos` (key `photo_id`): album_id, seq, status, s3_key.
- `counters` (key `album_id`): the last seq given out.

Counters have their own table so an upload doesn't create a half-empty album that shows up in `GET /albums`. Photo GET and DELETE check that `album_id` matches the URL, and all reads are strongly consistent so a read right after a write always sees it.

**9. Did you add any indexes to your database? If so, on which columns and why?**
No secondary indexes. Every request looks up a row by its key, and `GET /albums` needs every album anyway. It reads the whole table in 4 parallel parts and follows every page, and it handled over 66,000 albums. Choosing the key mattered most. The photos table first used `album_id` as the key, so 50 uploads to one album hit one partition and caused 314 throttle events. Changing the key to `photo_id` spread out the writes.

**10. Which load testing scenario was the hardest for you, and what bottleneck did you discover?**
S12 was the hardest: about 500 photos of 64 KB at once, 50 into each of 10 albums. S3 was fine, since all 500 files reached S3 within about 1 s. The bottleneck was DynamoDB, for two reasons:
- Each album's writes hit one partition (throttling), and its 50 seq updates hit one counter.
- Each server opened hundreds of new connections at the start of the burst.

My logs showed the seq step and the save-record step each took about 220–230 ms at p95, instead of a few milliseconds.

**11. What was the single most impactful change you made to improve your load test scores?**
Grouping seq requests per album (Q6) together with keeping database connections open. I released them together, and they cut S12 from 2983 ms to 1251 ms and took the score from 185 to 190. For the connections I used the hint that ChaosArena calls `/health` between tests. On a health check (at most once per 10 s), the server opens 128 connections to DynamoDB and S3 in the background, so the next test doesn't wait for connection setup. On the server, the seq step went from 231 ms to about 60–100 ms (p95) and the save step from 219 ms to about 40–65 ms.

**12. How did you handle concurrent writes — for example, many album creates or photo uploads happening at the same time?**
- **Album creates:** one `PutItem` keyed by `album_id`, so repeating it overwrites the same row and never makes a duplicate. It returns 201 for a new album and 200 for an update.
- **Photo uploads:** each gets a random UUID, so rows never collide, and the shared per-album counter uses atomic `ADD`.
- **Upload vs. delete:** a conditional update decides which one wins.
- **Many deletes of the same photo:** one gets 200, the rest get 404, and none get 5xx.

The servers keep no shared data in memory, so more servers can be added without extra coordination.

**13. Describe a specific bug you ran into and how you diagnosed it using the ChaosArena event logs or your own logs.**
After my first submission, the ChaosArena report showed S12 at 4290 ms (7/15). The S3 file timestamps showed all 500 files arrived within about 1 s, so S3 was not the problem. CloudWatch showed 314 DynamoDB write throttle events in that minute, caused by the `album_id` table key, so I changed the key to `photo_id` and got 2983 ms. Next I added per-step timing logs and ran a 500-photo burst from inside AWS. The seq and save-record steps were each about 220–230 ms, so I fixed those (Q11) and got 1251 ms with full points.

**14. How did you test your service locally before submitting to ChaosArena?**
1. **Go unit tests** (`go test -race`) with an in-memory database. They cover the exact health body, idempotent album PUT, seq under parallel uploads, missing photo field → 400, delete during processing, crash recovery, and seq grouping (500 requests get exactly 1–500).
2. **The full server on my Mac without AWS**, tested by my own ChaosArena copy (`cmd/arena`). It checks every field and status code, delete edge cases (twice, wrong album, during processing, many at once) and seq order, and runs load tests with p50/p95/p99.
3. **The same checker against my AWS URL**, then a 500-photo burst from inside AWS so my home internet didn't affect the numbers.

**15. If you had another week, what is the one thing you would change or add to your system to improve your score?**
I already have 190, so I would improve reliability. I would replace the in-memory queue with SQS and save uploads to S3 instead of the server's disk, so no photo is lost even if a whole server dies. Any server could then finish the job, and SQS re-delivers a job nobody finished. I would re-run S12 to make sure the small extra delay still gets full points.

**16. How did you add value over and above what Claude could do in this assignment?**
So Claude primarily helps me with reading huge logs from CloudWatch or Prometheus and Grafana. It helps write boilerplate code and especially indent the code. Claude helped me understand the logs but I gave it domain knowledge and what to look at.
