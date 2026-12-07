// Package blob stores photo files. S3 in production, a local folder for tests.
package blob

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type Blob interface {
	// Put uploads the file at path under key.
	Put(ctx context.Context, key, path, contentType string, size int64) error
	Delete(ctx context.Context, key string) error
	// URL returns a link that serves the object with HTTP 200 while it exists.
	URL(ctx context.Context, key string) (string, error)
}

// ---------- S3 ----------

type S3 struct {
	client   *s3.Client
	presign  *s3.PresignClient
	uploader *manager.Uploader
	bucket   string
	ttl      time.Duration
}

func NewS3(client *s3.Client, bucket string) *S3 {
	return &S3{
		client:  client,
		presign: s3.NewPresignClient(client),
		uploader: manager.NewUploader(client, func(u *manager.Uploader) {
			u.PartSize = 16 << 20 // 16 MB parts
			u.Concurrency = 8     // parts in flight per large file
		}),
		bucket: bucket,
		ttl:    12 * time.Hour,
	}
}

// multipartMin: files at or above this size go through the multipart
// uploader (parallel parts); smaller ones use a single PutObject.
const multipartMin = 32 << 20

func (b *S3) Put(ctx context.Context, key, path, contentType string, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if size >= multipartMin {
		_, err = b.uploader.Upload(ctx, &s3.PutObjectInput{
			Bucket: &b.bucket, Key: &key, Body: f, ContentType: &contentType,
		})
		return err
	}
	_, err = b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &b.bucket, Key: &key, Body: f, ContentType: &contentType,
		ContentLength: aws.Int64(size),
	})
	return err
}

// Warm opens about n connections to S3 with cheap HEAD requests.
func (b *S3) Warm(ctx context.Context, n int) {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = b.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &b.bucket, Key: aws.String("_warmup")})
		}()
	}
	wg.Wait()
}

func (b *S3) Delete(ctx context.Context, key string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b.bucket, Key: &key})
	return err
}

// URL returns a presigned GET link. The bucket stays private; once the
// object is deleted the same link returns 403/404.
func (b *S3) URL(ctx context.Context, key string) (string, error) {
	req, err := b.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &b.bucket, Key: &key},
		s3.WithPresignExpires(b.ttl))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// ---------- Local folder (tests / local runs) ----------

type Local struct {
	Dir     string
	BaseURL string // e.g. http://localhost:8080/files/
}

func (l *Local) path(key string) string {
	return filepath.Join(l.Dir, filepath.FromSlash(key))
}

func (l *Local) Put(_ context.Context, key, path, _ string, _ int64) error {
	dst := l.path(key)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func (l *Local) Delete(_ context.Context, key string) error {
	err := os.Remove(l.path(key))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (l *Local) URL(_ context.Context, key string) (string, error) {
	return strings.TrimSuffix(l.BaseURL, "/") + "/" + key, nil
}

// Handler serves stored files (GET /files/<key>).
func (l *Local) Handler() http.Handler {
	return http.StripPrefix("/files/", http.FileServer(http.Dir(l.Dir)))
}
