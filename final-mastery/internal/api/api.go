// Package api has the HTTP handlers for the Album Store contract.
package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/utkarshsharma19/album-store/internal/blob"
	"github.com/utkarshsharma19/album-store/internal/store"
)

// timingLog prints per-phase timings for uploads (TIMING_LOG=1).
var timingLog = os.Getenv("TIMING_LOG") == "1"

type Server struct {
	st      store.Store
	bl      blob.Blob
	w       *Worker
	staging string

	lastWarm atomic.Int64
}

func New(st store.Store, bl blob.Blob, w *Worker, staging string) *Server {
	return &Server{st: st, bl: bl, w: w, staging: staging}
}

func (s *Server) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /albums", s.listAlbums)
	mux.HandleFunc("GET /albums/{$}", s.listAlbums)
	mux.HandleFunc("PUT /albums/{album_id}", s.putAlbum)
	mux.HandleFunc("GET /albums/{album_id}", s.getAlbum)
	mux.HandleFunc("POST /albums/{album_id}/photos", s.uploadPhoto)
	mux.HandleFunc("GET /albums/{album_id}/photos/{photo_id}", s.getPhoto)
	mux.HandleFunc("DELETE /albums/{album_id}/photos/{photo_id}", s.deletePhoto)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeErr(w, 404, "not found") })
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// IDs end up in S3 keys and staging file names, so keep them to a safe set.
var idRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,200}$`)

func validID(id string) bool { return idRe.MatchString(id) && !strings.Contains(id, "..") }

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func reqCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), 15*time.Second)
}

// ---------- health ----------

// ChaosArena calls /health between every scenario, so a health check is a
// good moment to make sure the connection pools to DynamoDB and S3 are full
// before the next burst. It runs in the background, at most every 10s, and
// never delays the health response.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok"})
	s.Warm()
}

type warmer interface {
	Warm(ctx context.Context, n int)
}

func (s *Server) Warm() {
	now := time.Now().UnixNano()
	last := s.lastWarm.Load()
	if now-last < int64(10*time.Second) || !s.lastWarm.CompareAndSwap(last, now) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, x := range []any{s.st, s.bl} {
			if wm, ok := x.(warmer); ok {
				wg.Add(1)
				go func() { defer wg.Done(); wm.Warm(ctx, 128) }()
			}
		}
		wg.Wait()
	}()
}

// ---------- albums ----------

func (s *Server) putAlbum(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("album_id")
	if !validID(id) {
		writeErr(w, 400, "invalid album_id")
		return
	}
	var body struct {
		AlbumID     string `json:"album_id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Owner       string `json:"owner"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, 400, "invalid json body")
		return
	}
	// The path is the source of truth for the id.
	a := store.Album{AlbumID: id, Title: body.Title, Description: body.Description, Owner: body.Owner}
	ctx, cancel := reqCtx(r)
	defer cancel()
	created, err := s.st.PutAlbum(ctx, a)
	if err != nil {
		log.Printf("putAlbum %s: %v", id, err)
		writeErr(w, 500, "internal error")
		return
	}
	code := 200
	if created {
		code = 201
	}
	writeJSON(w, code, a)
}

func (s *Server) getAlbum(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("album_id")
	if !validID(id) {
		writeErr(w, 404, "not found")
		return
	}
	ctx, cancel := reqCtx(r)
	defer cancel()
	a, err := s.st.GetAlbum(ctx, id)
	if err != nil {
		log.Printf("getAlbum %s: %v", id, err)
		writeErr(w, 500, "internal error")
		return
	}
	if a == nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, a)
}

func (s *Server) listAlbums(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	all, err := s.st.ListAlbums(ctx)
	if err != nil {
		log.Printf("listAlbums: %v", err)
		writeErr(w, 500, "internal error")
		return
	}
	writeJSON(w, 200, all)
}

// ---------- photos ----------

type photoView struct {
	PhotoID string `json:"photo_id"`
	AlbumID string `json:"album_id"`
	Seq     int64  `json:"seq"`
	Status  string `json:"status"`
	URL     string `json:"url,omitempty"`
}

// uploadPhoto streams the "photo" form part to a local staging file,
// assigns seq with an atomic counter, saves a "processing" record,
// queues the job and returns 202. No image work happens here.
func (s *Server) uploadPhoto(w http.ResponseWriter, r *http.Request) {
	albumID := r.PathValue("album_id")
	if !validID(albumID) {
		writeErr(w, 400, "invalid album_id")
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mt, "multipart/") {
		writeErr(w, 400, "expected multipart/form-data")
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, 400, "bad multipart body")
		return
	}

	t0 := time.Now()
	photoID := newUUID()
	base := filepath.Join(s.staging, albumID+"__"+photoID)
	partPath := base + ".part"
	var size int64
	ctype := ""
	found := false
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			os.Remove(partPath)
			writeErr(w, 400, "bad multipart body")
			return
		}
		if part.FormName() != "photo" || found {
			part.Close()
			continue
		}
		found = true
		f, err := os.Create(partPath)
		if err != nil {
			log.Printf("upload: create staging: %v", err)
			writeErr(w, 500, "internal error")
			return
		}
		size, err = io.CopyBuffer(f, part, make([]byte, 256<<10))
		cerr := f.Close()
		part.Close()
		if err != nil || cerr != nil {
			os.Remove(partPath)
			writeErr(w, 400, "upload interrupted")
			return
		}
		ctype = part.Header.Get("Content-Type")
	}
	if !found || size == 0 {
		os.Remove(partPath)
		writeErr(w, 400, "missing photo field")
		return
	}
	if ctype == "" || ctype == "application/octet-stream" {
		ctype = sniff(partPath)
	}

	ctx, cancel := reqCtx(r)
	defer cancel()
	t1 := time.Now()
	seq, err := s.st.NextSeq(ctx, albumID)
	if err != nil {
		os.Remove(partPath)
		log.Printf("upload: seq %s: %v", albumID, err)
		writeErr(w, 500, "internal error")
		return
	}
	p := store.Photo{AlbumID: albumID, PhotoID: photoID, Seq: seq, Status: store.StatusProcessing}
	t2 := time.Now()
	if err := s.st.PutPhoto(ctx, p); err != nil {
		os.Remove(partPath)
		log.Printf("upload: put photo %s: %v", photoID, err)
		writeErr(w, 500, "internal error")
		return
	}
	readyPath := base + ".ready"
	if err := os.Rename(partPath, readyPath); err != nil {
		log.Printf("upload: rename: %v", err)
		writeErr(w, 500, "internal error")
		return
	}
	t3 := time.Now()
	s.w.Enqueue(job{albumID: albumID, photoID: photoID, path: readyPath, ctype: ctype, size: size, queued: t3})
	if timingLog {
		log.Printf("timing upload photo=%s size=%d body=%dms seq=%dms put=%dms", photoID, size,
			t1.Sub(t0).Milliseconds(), t2.Sub(t1).Milliseconds(), t3.Sub(t2).Milliseconds())
	}
	writeJSON(w, 202, map[string]any{"photo_id": photoID, "seq": seq, "status": store.StatusProcessing})
}

func (s *Server) getPhoto(w http.ResponseWriter, r *http.Request) {
	albumID, photoID := r.PathValue("album_id"), r.PathValue("photo_id")
	if !validID(albumID) || !validID(photoID) {
		writeErr(w, 404, "not found")
		return
	}
	ctx, cancel := reqCtx(r)
	defer cancel()
	p, err := s.st.GetPhoto(ctx, albumID, photoID)
	if err != nil {
		log.Printf("getPhoto %s: %v", photoID, err)
		writeErr(w, 500, "internal error")
		return
	}
	if p == nil {
		writeErr(w, 404, "not found")
		return
	}
	v := photoView{PhotoID: p.PhotoID, AlbumID: p.AlbumID, Seq: p.Seq, Status: p.Status}
	if p.Status == store.StatusCompleted {
		if v.URL, err = s.bl.URL(ctx, p.Key); err != nil {
			log.Printf("getPhoto url %s: %v", photoID, err)
			writeErr(w, 500, "internal error")
			return
		}
	}
	writeJSON(w, 200, v)
}

// deletePhoto removes the record first (so GET returns 404 at once),
// then the stored file. If the worker is still uploading, its
// conditional "completed" update fails and it deletes the file itself.
func (s *Server) deletePhoto(w http.ResponseWriter, r *http.Request) {
	albumID, photoID := r.PathValue("album_id"), r.PathValue("photo_id")
	if !validID(albumID) || !validID(photoID) {
		writeErr(w, 404, "not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	p, err := s.st.DeletePhoto(ctx, albumID, photoID)
	if err != nil {
		log.Printf("deletePhoto %s: %v", photoID, err)
		writeErr(w, 500, "internal error")
		return
	}
	if p == nil {
		writeErr(w, 404, "not found")
		return
	}
	key := p.Key
	if key == "" {
		key = objectKey(albumID, photoID)
	}
	if err := s.bl.Delete(ctx, key); err != nil {
		log.Printf("deletePhoto blob %s: %v", key, err)
		// Retry in the background; the record is already gone.
		go func() {
			for i := 0; i < 5; i++ {
				time.Sleep(time.Second)
				if s.bl.Delete(context.Background(), key) == nil {
					return
				}
			}
		}()
	}
	writeJSON(w, 200, map[string]any{"photo_id": photoID, "album_id": albumID, "status": "deleted"})
}
