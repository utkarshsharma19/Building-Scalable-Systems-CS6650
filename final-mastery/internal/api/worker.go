package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/utkarshsharma19/album-store/internal/blob"
	"github.com/utkarshsharma19/album-store/internal/store"
)

// job is one uploaded photo waiting to be pushed to blob storage.
// The file is already on local disk (staging dir) when the job is queued.
type job struct {
	albumID, photoID string
	path, ctype      string
	size             int64
	queued           time.Time
}

// Worker is an in-process pool of goroutines fed by a buffered channel.
// The POST handler writes the file to local disk, saves a "processing"
// record, pushes a job and returns 202. A worker uploads the file to S3
// and flips the record to "completed".
type Worker struct {
	st      store.Store
	bl      blob.Blob
	staging string
	q       chan job
	wg      sync.WaitGroup
	pending sync.WaitGroup
}

func NewWorker(st store.Store, bl blob.Blob, staging string, workers int) *Worker {
	w := &Worker{st: st, bl: bl, staging: staging, q: make(chan job, 100000)}
	for i := 0; i < workers; i++ {
		w.wg.Add(1)
		go w.loop()
	}
	return w
}

func (w *Worker) Enqueue(j job) {
	w.pending.Add(1)
	select {
	case w.q <- j:
	default: // queue full: hand off without blocking the request
		go func() { w.q <- j }()
	}
}

func (w *Worker) loop() {
	defer w.wg.Done()
	for j := range w.q {
		w.process(j)
		w.pending.Done()
	}
}

// Drain waits (up to timeout) for queued jobs to finish. Used on shutdown.
func (w *Worker) Drain(timeout time.Duration) {
	done := make(chan struct{})
	go func() { w.pending.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Printf("worker: drain timed out; staged files will be recovered on next start")
	}
}

func objectKey(albumID, photoID string) string {
	return "albums/" + albumID + "/photos/" + photoID
}

func (w *Worker) process(j job) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	key := objectKey(j.albumID, j.photoID)
	tStart := time.Now()

	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*attempt) * 300 * time.Millisecond)
		}
		if err = w.bl.Put(ctx, key, j.path, j.ctype, j.size); err == nil {
			break
		}
		log.Printf("worker: upload %s attempt %d: %v", key, attempt+1, err)
	}

	status := store.StatusCompleted
	if err != nil {
		status, key = store.StatusFailed, ""
	}
	tUp := time.Now()
	ferr := w.finish(ctx, j, status, key)
	if timingLog {
		log.Printf("timing worker photo=%s wait=%dms s3=%dms finish=%dms", j.photoID,
			tStart.Sub(j.queued).Milliseconds(), tUp.Sub(tStart).Milliseconds(), time.Since(tUp).Milliseconds())
	}
	if errors.Is(ferr, store.ErrGone) && key != "" {
		// The photo was deleted while we were uploading. Remove the
		// object we just wrote so nothing is left behind.
		_ = w.bl.Delete(ctx, key)
	} else if ferr != nil {
		log.Printf("worker: finish %s: %v", j.photoID, ferr)
	}
	os.Remove(j.path)
}

func (w *Worker) finish(ctx context.Context, j job, status, key string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		err = w.st.FinishPhoto(ctx, j.albumID, j.photoID, status, key)
		if err == nil || errors.Is(err, store.ErrGone) {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
	}
	return err
}

// Recover re-queues files left in the staging dir by a crash or restart.
// Staged files are named <album_id>__<photo_id>.ready; half-received
// uploads (.part) never got a 202, so they are just removed.
func (w *Worker) Recover(ctx context.Context) {
	entries, err := os.ReadDir(w.staging)
	if err != nil {
		return
	}
	n := 0
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(w.staging, name)
		if !strings.HasSuffix(name, ".ready") {
			os.Remove(path)
			continue
		}
		albumID, photoID, ok := strings.Cut(strings.TrimSuffix(name, ".ready"), "__")
		if !ok {
			os.Remove(path)
			continue
		}
		p, err := w.st.GetPhoto(ctx, albumID, photoID)
		if err != nil || p == nil || p.Status != store.StatusProcessing {
			os.Remove(path)
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		w.Enqueue(job{albumID: albumID, photoID: photoID, path: path, ctype: sniff(path), size: info.Size()})
		n++
	}
	if n > 0 {
		log.Printf("worker: recovered %d staged photos", n)
	}
}

func sniff(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer f.Close()
	buf := make([]byte, 512)
	k, _ := f.Read(buf)
	return http.DetectContentType(buf[:k])
}
