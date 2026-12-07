package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/utkarshsharma19/album-store/internal/blob"
	"github.com/utkarshsharma19/album-store/internal/store"
)

func setup(t *testing.T) (*httptest.Server, *store.Memory, string) {
	t.Helper()
	dir := t.TempDir()
	staging := filepath.Join(dir, "staging")
	os.MkdirAll(staging, 0o755)
	st := store.NewMemory()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	bl := &blob.Local{Dir: filepath.Join(dir, "files"), BaseURL: srv.URL + "/files/"}
	mux.Handle("GET /files/", bl.Handler())
	w := NewWorker(st, bl, staging, 4)
	New(st, bl, w, staging).Routes(mux)
	return srv, st, staging
}

func post(t *testing.T, url, field string, data []byte) map[string]any {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile(field, "p.png")
	fw.Write(data)
	mw.Close()
	r, err := http.Post(url, mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var m map[string]any
	json.NewDecoder(r.Body).Decode(&m)
	m["_code"] = float64(r.StatusCode)
	return m
}

func getJSON(t *testing.T, url string) (int, map[string]any) {
	r, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var m map[string]any
	json.NewDecoder(r.Body).Decode(&m)
	return r.StatusCode, m
}

func TestHealthExactBody(t *testing.T) {
	srv, _, _ := setup(t)
	r, _ := http.Get(srv.URL + "/health")
	var buf bytes.Buffer
	buf.ReadFrom(r.Body)
	if r.StatusCode != 200 || buf.String() != "{\"status\":\"ok\"}\n" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("got %d %q %q", r.StatusCode, buf.String(), r.Header.Get("Content-Type"))
	}
}

func TestPutAlbumIdempotent(t *testing.T) {
	srv, st, _ := setup(t)
	body := `{"album_id":"a1","title":"T","description":"D","owner":"o@x.edu"}`
	codes := []int{}
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest("PUT", srv.URL+"/albums/a1", bytes.NewBufferString(body))
		r, _ := http.DefaultClient.Do(req)
		codes = append(codes, r.StatusCode)
	}
	if codes[0] != 201 || codes[1] != 200 {
		t.Fatalf("codes %v", codes)
	}
	all, _ := st.ListAlbums(context.Background())
	if len(all) != 1 {
		t.Fatalf("want 1 album, got %d", len(all))
	}
}

func TestSeqConcurrentPerAlbum(t *testing.T) {
	srv, _, _ := setup(t)
	var mu sync.Mutex
	seqs := map[string][]int{}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		for _, a := range []string{"A", "B"} {
			wg.Add(1)
			go func(a string) {
				defer wg.Done()
				m := post(t, srv.URL+"/albums/"+a+"/photos", "photo", []byte("img"))
				mu.Lock()
				seqs[a] = append(seqs[a], int(m["seq"].(float64)))
				mu.Unlock()
			}(a)
		}
	}
	wg.Wait()
	for a, s := range seqs {
		sort.Ints(s)
		for i, v := range s {
			if v != i+1 {
				t.Fatalf("album %s seqs %v", a, s)
			}
		}
	}
}

func TestMissingPhotoField(t *testing.T) {
	srv, _, _ := setup(t)
	if m := post(t, srv.URL+"/albums/A/photos", "file", []byte("img")); m["_code"] != 400.0 {
		t.Fatalf("got %v", m)
	}
}

// A DELETE that lands while the worker is still uploading must win:
// the record stays gone and the file is removed.
func TestDeleteBeatsWorker(t *testing.T) {
	st := store.NewMemory()
	dir := t.TempDir()
	bl := &blob.Local{Dir: dir, BaseURL: "http://x/files/"}
	st.PutPhoto(context.Background(), store.Photo{AlbumID: "A", PhotoID: "p", Seq: 1, Status: store.StatusProcessing})
	src := filepath.Join(dir, "src")
	os.WriteFile(src, []byte("img"), 0o644)
	st.DeletePhoto(context.Background(), "A", "p") // delete happens first
	w := &Worker{st: st, bl: bl}
	w.process(job{albumID: "A", photoID: "p", path: src, ctype: "image/png", size: 3})
	if _, err := os.Stat(filepath.Join(dir, "albums/A/photos/p")); !os.IsNotExist(err) {
		t.Fatalf("file should have been removed, stat err=%v", err)
	}
	if p, _ := st.GetPhoto(context.Background(), "A", "p"); p != nil {
		t.Fatal("record came back")
	}
}

// Simulates a crash after the 202: a staged .ready file plus a
// "processing" record. On restart Recover must finish the job.
func TestRecoverAfterCrash(t *testing.T) {
	srv, st, staging := setup(t)
	st.PutPhoto(context.Background(), store.Photo{AlbumID: "A", PhotoID: "p1", Seq: 1, Status: store.StatusProcessing})
	os.WriteFile(filepath.Join(staging, "A__p1.ready"), []byte("img"), 0o644)
	os.WriteFile(filepath.Join(staging, "A__p2.part"), []byte("half"), 0o644)

	// new worker = restarted process, same staging dir and store
	dir := t.TempDir()
	w := NewWorker(st, &blob.Local{Dir: dir, BaseURL: srv.URL}, staging, 2)
	w.Recover(context.Background())
	w.Drain(5 * time.Second)

	p, _ := st.GetPhoto(context.Background(), "A", "p1")
	if p == nil || p.Status != store.StatusCompleted {
		t.Fatalf("photo not completed after recovery: %+v", p)
	}
	if _, err := os.Stat(filepath.Join(staging, "A__p2.part")); !os.IsNotExist(err) {
		t.Fatal(".part file should be cleaned up")
	}
}

func TestUploadCompleteDelete(t *testing.T) {
	srv, _, _ := setup(t)
	m := post(t, srv.URL+"/albums/A/photos", "photo", []byte("img"))
	if m["_code"] != 202.0 || m["status"] != "processing" || m["seq"] != 1.0 {
		t.Fatalf("bad accept %v", m)
	}
	id := m["photo_id"].(string)
	var url string
	for i := 0; i < 100; i++ {
		code, p := getJSON(t, srv.URL+"/albums/A/photos/"+id)
		if code == 200 && p["status"] == "completed" {
			url = p["url"].(string)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r, _ := http.Get(url); url == "" || r.StatusCode != 200 {
		t.Fatalf("url %q not served", url)
	}
	req, _ := http.NewRequest("DELETE", srv.URL+"/albums/A/photos/"+id, nil)
	r, _ := http.DefaultClient.Do(req)
	if r.StatusCode != 200 {
		t.Fatalf("delete %d", r.StatusCode)
	}
	if code, _ := getJSON(t, srv.URL+"/albums/A/photos/"+id); code != 404 {
		t.Fatalf("get after delete %d", code)
	}
	if r, _ := http.Get(url); r.StatusCode == 200 {
		t.Fatal("file still served")
	}
}
