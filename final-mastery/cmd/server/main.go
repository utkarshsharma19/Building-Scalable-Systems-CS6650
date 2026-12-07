// Command server runs the Album Store API.
//
// Env vars:
//
//	PORT            listen port (default 8080)
//	STORE           "dynamo" (default) or "memory"
//	BLOB            "s3" (default) or "local"
//	AWS_REGION      e.g. us-west-2
//	ALBUMS_TABLE, PHOTOS_TABLE, COUNTERS_TABLE   DynamoDB table names
//	BUCKET          S3 bucket for photos
//	STAGING_DIR     local folder for uploads waiting for the worker
//	LOCAL_DIR, LOCAL_BASE_URL   used when BLOB=local
//	WORKERS         background upload goroutines (default 64)
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/utkarshsharma19/album-store/internal/api"
	"github.com/utkarshsharma19/album-store/internal/blob"
	"github.com/utkarshsharma19/album-store/internal/store"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	port := env("PORT", "8080")
	staging := env("STAGING_DIR", "/tmp/albumstore-staging")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		log.Fatal(err)
	}
	workers, _ := strconv.Atoi(env("WORKERS", "64"))

	mux := http.NewServeMux()
	var st store.Store
	var bl blob.Blob

	needAWS := env("STORE", "dynamo") == "dynamo" || env("BLOB", "s3") == "s3"
	var cfg aws.Config
	if needAWS {
		// Big connection pool: the default keeps very few idle
		// connections per host, so bursts would pay for new TLS handshakes.
		httpClient := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
			t.MaxIdleConns = 2000
			t.MaxIdleConnsPerHost = 1000
			t.IdleConnTimeout = 90 * time.Second
			t.DialContext = (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		})
		var err error
		cfg, err = config.LoadDefaultConfig(context.Background(),
			config.WithHTTPClient(httpClient),
			config.WithRetryer(func() aws.Retryer {
				// No client-side retry quota: under a burst we would rather
				// retry a throttled call than fail the request.
				return retry.NewStandard(func(o *retry.StandardOptions) {
					o.MaxAttempts = 5
					o.RateLimiter = ratelimit.None
				})
			}))
		if err != nil {
			log.Fatal(err)
		}
	}

	if env("STORE", "dynamo") == "memory" {
		st = store.NewMemory()
	} else {
		st = store.NewDynamo(dynamodb.NewFromConfig(cfg),
			env("ALBUMS_TABLE", "albumstore-albums"),
			env("PHOTOS_TABLE", "albumstore-photos"),
			env("COUNTERS_TABLE", "albumstore-counters"))
	}

	if env("BLOB", "s3") == "local" {
		l := &blob.Local{Dir: env("LOCAL_DIR", "/tmp/albumstore-files"),
			BaseURL: env("LOCAL_BASE_URL", "http://localhost:"+port+"/files/")}
		mux.Handle("GET /files/", l.Handler())
		bl = l
	} else {
		bucket := os.Getenv("BUCKET")
		if bucket == "" {
			log.Fatal("BUCKET is required when BLOB=s3")
		}
		bl = blob.NewS3(s3.NewFromConfig(cfg), bucket)
	}

	w := api.NewWorker(st, bl, staging, workers)
	app := api.New(st, bl, w, staging)
	app.Routes(mux)
	app.Warm() // fill connection pools before the first request
	go w.Recover(context.Background())

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// No ReadTimeout: large uploads (up to 200 MB) can take a while.
		// IdleTimeout must be longer than the ALB idle timeout (60s),
		// otherwise the ALB can reuse a connection we just closed -> 502.
		IdleTimeout: 180 * time.Second,
	}

	go func() {
		log.Printf("album store listening on :%s (store=%s blob=%s workers=%d)",
			port, env("STORE", "dynamo"), env("BLOB", "s3"), workers)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Printf("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	w.Drain(20 * time.Second)
}
