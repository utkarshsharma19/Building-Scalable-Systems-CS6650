# Album Store (CS6650 Final Mastery, ChaosArena v1-album-store)

Go service for the ChaosArena Album Store contract.
Best ChaosArena score: **190 / 190** (110 correctness + 80 load), run `20261207T005417Z_dc73abcb`.
The report with the 16 answers is in [REPORT.md](REPORT.md) (short version to hand in) and [REPORT-DETAILED.md](REPORT-DETAILED.md) (longer version).

## Architecture

```
ChaosArena ──HTTP──> ALB (port 80, health check GET /health every 5s)
                      │
          ┌───────────┴───────────┐
     EC2 #1 (Go :8080)        EC2 #2 (Go :8080)       Auto Scaling Group, 2 x m7i-flex.large,
     HTTP handlers            HTTP handlers           different AZs, default VPC
     worker pool (128)        worker pool (128)
     local staging dir        local staging dir
          │   │                   │   │
          │   └──────── S3 bucket (private) ── photo files, presigned GET URLs
          └──────────── DynamoDB (on-demand) ── albums, photos, counters
```

Upload flow:

1. `POST /albums/{id}/photos` streams the `photo` form part to a local staging file.
2. `seq` comes from an atomic `ADD` on the album's counter item in DynamoDB.
3. The handler writes a `processing` record to the photos table, queues a job and returns `202`.
4. A worker goroutine uploads the file to S3, then sets the record to `completed`. This is a conditional update, so a photo deleted meanwhile is not brought back.
5. `GET` returns a presigned S3 URL once the photo is `completed`.

## Layout

| Path | What |
|---|---|
| `cmd/server` | the API server (env vars documented at the top of `main.go`) |
| `internal/api` | HTTP handlers (`api.go`), background worker + crash recovery (`worker.go`), tests |
| `internal/store` | `Store` interface, DynamoDB implementation, in-memory implementation, seq batcher |
| `internal/blob` | S3 storage (presigned URLs, multipart for big files) and a local-folder version for tests |
| `cmd/arena` | my local stand-in for ChaosArena: correctness checks + load scenarios, or `-burst N` for an S12-style burst |
| `terraform/` | ALB, ASG, launch template, DynamoDB tables, S3 bucket, IAM role |
| `scripts/redeploy.sh` | build, upload binary, restart instances one at a time through SSM |
| `scripts/phase_stats.py` | summarizes per-phase upload timings from the server log |
| `results/` | ChaosArena run reports (182, 185, 190) |

## Run locally (no AWS)

```bash
go test -race ./...
STORE=memory BLOB=local PORT=8080 go run ./cmd/server
go run ./cmd/arena -base http://localhost:8080
```

## Deploy / redeploy / destroy (AWS profile `hw8`, us-west-2)

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/server-linux-amd64 ./cmd/server
terraform -chdir=terraform init && terraform -chdir=terraform apply
terraform -chdir=terraform output base_url

./scripts/redeploy.sh                     # code change only
terraform -chdir=terraform destroy        # tear everything down
```

The account is on the AWS free plan, so only free-tier instance types can launch (`m7i-flex.large` is the largest).

## Submit

```bash
curl -X POST http://chaosarena-alb-1300766788.us-west-2.elb.amazonaws.com/submit \
  -H "Content-Type: application/json" \
  -d '{"email":"<neu email>","nickname":"utkarshsharma19","base_url":"<base_url>","contract":"v1-album-store"}'
```
