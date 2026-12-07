# Final Mastery: Album Store Report (detailed version)

Utkarsh Sharma (ChaosArena nickname `utkarshsharma19`).
Best score: **190 / 190** (110 correctness + 80 load).

| Submission | Score | What I changed before it | S12 p95 (upload → completed) |
|---|---|---|---|
| 1 | 182 | first version | 4290 ms (7 of 15 points) |
| 2 | 185 | changed the key of the photos table | 2983 ms (10 of 15) |
| 3 | 190 | grouped seq requests + kept connections open | 1251 ms (15 of 15) |

The full ChaosArena reports are in the `results/` folder.

---

**1. Roughly how many submissions did it take before you passed all critical scenarios, and what was the most common failure?**

One. My first submission passed all critical scenarios (S1–S5) and all other correctness scenarios (S6–S10). Before submitting, I tested with my own checker program (`cmd/arena`), so I had already fixed contract mistakes. After that, I only lost points on one load test (S12, it was too slow). It took 3 submissions to reach 190.

One problem came before any submission: my first AWS deploy failed. My AWS account is on the free plan and does not allow the `c7g` server type, so I switched to `m7i-flex.large`.

**2. Where are your photo files stored, and why did you pick that over other options?**

In Amazon S3, in a private bucket. Each file is saved as `albums/<album_id>/photos/<photo_id>`. The `url` I return is a presigned link, which is a temporary link that lets anyone with it download that one file.

Why S3:
- Both of my servers can read the same files. Local disk would not work, because one server cannot see the other server's disk.
- S3 does not lose files.
- After I delete a file, the old link stops working right away. ChaosArena checks this.

I did not use a CDN (a cache in front of the files). A cached copy could still be served after a delete, which would fail the delete tests.

**3. Describe your deployment setup — how many instances, what cloud services, and how they connect to each other.**

Everything is in AWS region us-west-2. I created it all with Terraform.
- **Load balancer (ALB):** the public address that ChaosArena calls.
- **2 servers (EC2, `m7i-flex.large`):** they run my Go program and sit in two different data centers. An Auto Scaling Group replaces a server if it breaks.
- **DynamoDB:** a database with 3 tables, used for album and photo information.
- **S3:** stores the photo files.

The flow is: ChaosArena → load balancer → one of the 2 servers → DynamoDB and S3. The servers get permission to use DynamoDB and S3 through an IAM role, so no passwords are stored on them. At startup, each server downloads my program from S3 and runs it.

**4. Did you use a reverse proxy or load balancer? If so, what role does it play in your architecture?**

Yes, an Application Load Balancer (ALB). It does three things:
1. It gives one fixed URL for the whole system.
2. It splits requests between the 2 servers.
3. It calls `/health` on each server every 5 seconds. If a server stops answering, the ALB stops sending it traffic. This also means I can update one server at a time with no downtime.

One setting was important. My Go server keeps idle connections open for 180 seconds, which is longer than the ALB's 60 seconds. If it were shorter, the ALB could send a request on a connection my server had just closed, and the user would get a 502 error.

**5. How does your background worker get notified that there's a new photo to process? Did you use a queue, polling, or something else?**

A queue inside the program itself: a Go channel. Each server has 128 worker goroutines (small background threads) reading from it.

The upload handler does four things:
1. Saves the file to a folder on the server's disk.
2. Writes a "processing" record in DynamoDB.
3. Puts a job on the channel.
4. Returns 202.

A free worker picks the job up immediately, so there is no polling. I chose this over SQS (Amazon's queue service) because it skips an extra network call, so photos finish faster. The downside is explained in question 7.

**6. The spec requires that `seq` is assigned in the POST handler, not the background worker. Why does that matter, and how did you ensure correctness under concurrent uploads to the same album?**

Why it matters: the client receives `seq` in the 202 response, so it must exist before the background work starts. It should also follow upload order. Workers run in parallel and finish in random order, so numbering in the worker would mix up the order.

How I made it correct:
- Each album has one counter in DynamoDB. I increase it with an atomic `ADD`. DynamoDB applies changes to one item one at a time, so two uploads can never get the same number, even on different servers.
- **Speed fix:** if many uploads to the same album arrive at once, my server groups them. Instead of 50 separate "+1" calls, it sends one "+50" call and gives out the 50 numbers in arrival order. Numbers stay unique and have no gaps (1, 2, 3, …). In my test, 500 requests needed only 6 database calls.

**7. What happens in your system if the worker crashes or fails halfway through processing a photo?**

- **The upload to S3 fails:** the worker tries 3 times. If all 3 fail, the photo is marked "failed".
- **The program crashes or restarts:** the file is still in the folder on disk, and the database still says "processing". When the program starts again, it finds these files and puts them back in the queue. I have a test for this.
- **The photo is deleted while the worker is still working:** the worker's last step only works if the photo still exists. If it was deleted, the worker deletes the file it just uploaded, so the photo does not come back.
- **Weak spot:** if the whole server dies and AWS replaces it, the files on its disk are lost. Those photos stay "processing" forever. My fix for this is in question 15.

**8. What does your database schema look like? What tables or collections did you create and why?**

Three DynamoDB tables:

| Table | Key | Other fields | Why |
|---|---|---|---|
| `albums` | `album_id` | title, description, owner | one row per album |
| `photos` | `photo_id` | album_id, seq, status, s3_key | one row per photo |
| `counters` | `album_id` | seq (last number given out) | the per-album seq counter |

I kept counters in their own table. If the counter lived in `albums`, uploading to an album would create a half-empty album row, and it would wrongly show up in `GET /albums`.

When someone gets or deletes a photo, I check that its `album_id` matches the URL. So you cannot reach a photo through the wrong album.

All reads use "consistent read", so a read right after a write always sees that write.

**9. Did you add any indexes to your database? If so, on which columns and why?**

No extra indexes. Every request looks up a row by its key (album by `album_id`, photo by `photo_id`), and that is already fast. `GET /albums` must return every album, so it reads the whole table in 4 parts at the same time and follows every page of results. It handled more than 66,000 albums.

What did matter was choosing the key. First, the photos table used `album_id` as its main key. When 50 photos were uploaded to one album at the same moment, all 50 writes went to the same storage partition, and DynamoDB slowed them down (314 "throttle" events). Changing the key to `photo_id` spread the writes out and fixed it.

**10. Which load testing scenario was the hardest for you, and what bottleneck did you discover?**

S12, which uploads many photos at the same time. ChaosArena sends about 500 small photos (64 KB each) at once: 50 photos into each of 10 albums.

S3 was not the problem: all 500 files reached S3 within about 1 second. The slow part was DynamoDB, for two reasons:
1. Because of the table key, each album's 50 writes hit the same partition at the same moment, and DynamoDB throttled them.
2. Each album's 50 seq updates hit one counter at once. Each server also had to open hundreds of new connections to DynamoDB at the start of the burst.

My logs showed these two steps took about 220–230 ms each (p95), when they normally take a few milliseconds.

**11. What was the single most impactful change you made to improve your load test scores?**

Grouping the seq requests (question 6) together with keeping connections to DynamoDB and S3 open and ready. Together they cut S12 from 2983 ms to 1251 ms and raised my score from 185 to 190. I released them at the same time, so I can't say how much each one helped alone.

For the connections, I used the hint: ChaosArena calls `/health` between tests. When my server gets a health check (at most once every 10 seconds), it opens 128 connections to DynamoDB and S3 in the background. The next test then does not wait for new connections to be set up.

**12. How did you handle concurrent writes — for example, many album creates or photo uploads happening at the same time?**

- **Creating albums:** one write per request, keyed by `album_id`. Sending the same album twice overwrites the same row, so there are never two copies. I return 201 for a new album and 200 for an update.
- **Uploading photos:** each photo gets a random unique ID, so two uploads never write the same row. The only shared thing is the album's seq counter, which uses the atomic `ADD` (question 6).
- **Upload and delete at the same time:** a conditional update decides which one wins (question 7).
- **Deleting the same photo many times at once:** one request gets 200 and the others get 404. None get a server error (5xx). This is ChaosArena's S8.

My servers keep no shared data in memory. Everything shared is in DynamoDB or S3, so adding more servers would need no extra work.

**13. Describe a specific bug you ran into and how you diagnosed it using the ChaosArena event logs or your own logs.**

After my first submission, the ChaosArena report showed S12 at 4290 ms (only 7 of 15 points). From my laptop it looked fine.

1. I looked at when the S3 files were created. All 500 arrived within about 1 second, so S3 was not slow.
2. I checked CloudWatch (AWS monitoring) for DynamoDB. It showed 314 throttle events on the photos table during that minute. The table key was `album_id`, so each album's 50 writes hit the same place at once. I changed the key to `photo_id`. The next run was 2983 ms.
3. To find the rest, I added timing logs for each step of an upload (receive file, get seq, save record, wait in queue, upload to S3, finish). Then I ran a 500-photo test from inside AWS. The seq step and the save step were each about 220–230 ms. I fixed those (question 11), and the next run was 1251 ms with full points.

**14. How did you test your service locally before submitting to ChaosArena?**

In four steps:
1. **Unit tests** (`go test -race ./...`). These use a fake in-memory database. They check:
   - the exact health response
   - that creating an album twice gives one album
   - seq numbers under 60 parallel uploads
   - that a missing photo field gives 400
   - delete during processing
   - recovery after a crash
   - the seq grouping (500 requests get exactly 1 to 500)
2. **The full server on my Mac** with no AWS (in-memory database, files in a local folder), tested with my own checker `cmd/arena`. It copies the ChaosArena scenarios: all fields and status codes, delete during processing, delete twice, delete through the wrong album, many deletes at once, seq order, and load tests with p50/p95/p99 times.
3. **The same checker against my AWS URL.**
4. **A 500-photo burst run from inside AWS**, so my home internet speed did not affect the numbers.

**15. If you had another week, what is the one thing you would change or add to your system to improve your score?**

I already have 190, so I would make the system more reliable rather than chase score. I would use SQS (Amazon's queue service) instead of the in-program queue, and save uploaded files to S3 instead of the server's disk. Then no photo is lost even if a whole server dies. Any server can finish the job, and SQS gives a job back if nobody finishes it. This adds a little delay, so I would re-run S12 to check it still gets full points.

**16. How did you add value over and above what Claude could do in this assignment?**

So Claude primarily helps me with reading huge logs from CloudWatch or Prometheus and Grafana. It helps write boilerplate code and especially indent the code. Claude helped me understand the logs but I gave it domain knowledge and what to look at. 
