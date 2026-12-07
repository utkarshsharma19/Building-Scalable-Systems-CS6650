// Command arena is my local stand-in for ChaosArena. It runs the contract
// checks (S1-S10 style) and small load scenarios (S11-S15 style) against
// a base URL and prints PASS/FAIL plus p50/p95/p99 latencies.
//
//	go run ./cmd/arena -base http://localhost:8080
//	go run ./cmd/arena -base http://<alb-dns> -load-scale 4
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	base     = flag.String("base", "http://localhost:8080", "service base URL")
	scale    = flag.Int("load-scale", 1, "multiplier for load scenario sizes")
	largeMB  = flag.Int("large-mb", 20, "size of each large upload in S15")
	skipLoad = flag.Bool("skip-load", false, "only run correctness checks")
	burst    = flag.Int("burst", 0, "if >0, only run an S12-style burst: this many concurrent uploads to one album")
	burstKB  = flag.Int("burst-kb", 64, "photo size for -burst")
	client   = &http.Client{Timeout: 120 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 512, MaxIdleConns: 1024}}
	failures int32
	tinyPNG  = mustPNG()
)

func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// 1x1 PNG
func mustPNG() []byte {
	return []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d, 0x49, 0x48, 0x44, 0x52, 0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0, 0x1f, 0x15, 0xc4, 0x89, 0, 0, 0, 0x0d, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0, 1, 0, 0, 5, 0, 1, 0x0d, 0x0a, 0x2d, 0xb4, 0, 0, 0, 0, 0x49, 0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82}
}

type resp struct {
	code int
	body []byte
	ct   string
	dur  time.Duration
}

func do(method, path string, body io.Reader, ctype string) (resp, error) {
	req, _ := http.NewRequest(method, *base+path, body)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	t := time.Now()
	r, err := client.Do(req)
	if err != nil {
		return resp{dur: time.Since(t)}, err
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return resp{code: r.StatusCode, body: b, ct: r.Header.Get("Content-Type"), dur: time.Since(t)}, nil
}

func putAlbum(id string) (resp, error) {
	b, _ := json.Marshal(map[string]string{"album_id": id, "title": "My Summer Trip " + id[:4],
		"description": "Photos from Cancun", "owner": "student@northeastern.edu"})
	return do("PUT", "/albums/"+id, bytes.NewReader(b), "application/json")
}

func upload(albumID string, data []byte, field string) (resp, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile(field, "photo.png")
	fw.Write(data)
	mw.Close()
	return do("POST", "/albums/"+albumID+"/photos", &buf, mw.FormDataContentType())
}

type photo struct {
	PhotoID string `json:"photo_id"`
	AlbumID string `json:"album_id"`
	Seq     int64  `json:"seq"`
	Status  string `json:"status"`
	URL     string `json:"url"`
}

func getPhoto(albumID, photoID string) (photo, int, error) {
	r, err := do("GET", "/albums/"+albumID+"/photos/"+photoID, nil, "")
	if err != nil {
		return photo{}, 0, err
	}
	var p photo
	_ = json.Unmarshal(r.body, &p)
	return p, r.code, nil
}

func waitCompleted(albumID, photoID string, timeout time.Duration) (photo, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p, code, err := getPhoto(albumID, photoID)
		if err == nil && code == 200 {
			if p.Status == "completed" {
				return p, nil
			}
			if p.Status == "failed" {
				return p, fmt.Errorf("status failed")
			}
			if p.Seq < 1 {
				return p, fmt.Errorf("seq missing while %s", p.Status)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return photo{}, fmt.Errorf("not completed after %s", timeout)
}

func fetch(url string) int {
	r, err := client.Get(url)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, r.Body)
	r.Body.Close()
	return r.StatusCode
}

func check(name string, ok bool, detail string, args ...any) bool {
	if !ok {
		atomic.AddInt32(&failures, 1)
		fmt.Printf("    FAIL %s: %s\n", name, fmt.Sprintf(detail, args...))
	}
	return ok
}

func scenario(name string, f func() bool) {
	t := time.Now()
	ok := f()
	st := "PASS"
	if !ok {
		st = "FAIL"
	}
	fmt.Printf("%-34s %s  (%s)\n", name, st, time.Since(t).Round(time.Millisecond))
}

// ---------------- correctness ----------------

func s1() bool {
	r, err := do("GET", "/health", nil, "")
	if !check("health", err == nil && r.code == 200, "err=%v code=%d", err, r.code) {
		return false
	}
	var m map[string]any
	json.Unmarshal(r.body, &m)
	return check("health body", m["status"] == "ok", "body=%s", r.body) &&
		check("health ctype", strings.HasPrefix(r.ct, "application/json"), "ct=%s", r.ct)
}

func s2() bool {
	id := uuid()
	r, err := putAlbum(id)
	ok := check("put", err == nil && (r.code == 200 || r.code == 201), "code=%d err=%v", r.code, err)
	r2, _ := putAlbum(id)
	ok = check("put again", r2.code == 200 || r2.code == 201, "code=%d", r2.code) && ok
	g, _ := do("GET", "/albums/"+id, nil, "")
	var a map[string]string
	json.Unmarshal(g.body, &a)
	ok = check("get", g.code == 200 && a["album_id"] == id && a["title"] == "My Summer Trip "+id[:4] &&
		a["description"] == "Photos from Cancun" && a["owner"] == "student@northeastern.edu", "code=%d body=%s", g.code, g.body) && ok
	n, _ := do("GET", "/albums/"+uuid(), nil, "")
	ok = check("get missing", n.code == 404 && strings.Contains(string(n.body), `"not found"`), "code=%d body=%s", n.code, n.body) && ok
	bad, _ := do("PUT", "/albums/"+uuid(), strings.NewReader("{nope"), "application/json")
	ok = check("bad json -> 400", bad.code == 400, "code=%d", bad.code) && ok
	return ok
}

var s3Album, s3Photo, s3URL string

func s3() bool {
	s3Album = uuid()
	putAlbum(s3Album)
	r, err := upload(s3Album, tinyPNG, "photo")
	var p photo
	json.Unmarshal(r.body, &p)
	if !check("upload 202", err == nil && r.code == 202 && p.PhotoID != "" && p.Seq == 1 && p.Status == "processing",
		"code=%d body=%s", r.code, r.body) {
		return false
	}
	fmt.Printf("    POST->202 took %s\n", r.dur.Round(time.Millisecond))
	t := time.Now()
	c, err := waitCompleted(s3Album, p.PhotoID, 30*time.Second)
	if !check("completed", err == nil && c.URL != "" && c.Seq == 1 && c.AlbumID == s3Album, "err=%v p=%+v", err, c) {
		return false
	}
	fmt.Printf("    202->completed took %s\n", time.Since(t).Round(time.Millisecond))
	s3Photo, s3URL = p.PhotoID, c.URL
	return check("url 200", fetch(c.URL) == 200, "url=%s", c.URL)
}

func s4() bool {
	if s3Photo == "" {
		return check("s4", false, "no photo from s3")
	}
	t := time.Now()
	r, _ := do("DELETE", "/albums/"+s3Album+"/photos/"+s3Photo, nil, "")
	ok := check("delete", r.code == 200 || r.code == 204, "code=%d", r.code)
	ok = check("delete < 5s", time.Since(t) < 5*time.Second, "took %s", time.Since(t)) && ok
	_, code, _ := getPhoto(s3Album, s3Photo)
	ok = check("get after delete", code == 404, "code=%d", code) && ok
	ok = check("url gone", fetch(s3URL) != 200, "url still 200") && ok
	return ok
}

var createdAlbums []string

func s5() bool {
	for i := 0; i < 5; i++ {
		id := uuid()
		putAlbum(id)
		createdAlbums = append(createdAlbums, id)
	}
	createdAlbums = append(createdAlbums, s3Album)
	r, _ := do("GET", "/albums", nil, "")
	var arr []map[string]any
	if json.Unmarshal(r.body, &arr) != nil {
		var w struct{ Albums []map[string]any }
		json.Unmarshal(r.body, &w)
		arr = w.Albums
	}
	have := map[string]bool{}
	for _, a := range arr {
		if s, ok := a["album_id"].(string); ok {
			have[s] = true
		}
	}
	ok := check("list 200", r.code == 200, "code=%d", r.code)
	for _, id := range createdAlbums {
		ok = check("list has "+id[:8], have[id], "missing") && ok
	}
	fmt.Printf("    list returned %d albums in %s\n", len(arr), r.dur.Round(time.Millisecond))
	return ok
}

func s7to9() bool {
	album := uuid()
	putAlbum(album)
	ok := true
	// delete something that never existed
	r, err := do("DELETE", "/albums/"+album+"/photos/"+uuid(), nil, "")
	ok = check("delete missing not 5xx", err == nil && r.code < 500, "code=%d", r.code) && ok
	// delete twice
	up, _ := upload(album, tinyPNG, "photo")
	var p photo
	json.Unmarshal(up.body, &p)
	c, err := waitCompleted(album, p.PhotoID, 30*time.Second)
	ok = check("completed", err == nil, "%v", err) && ok
	// wrong album must not find / delete it
	wr, _ := do("DELETE", "/albums/"+uuid()+"/photos/"+p.PhotoID, nil, "")
	ok = check("delete wrong album -> 404", wr.code == 404, "code=%d", wr.code) && ok
	_, code, _ := getPhoto(album, p.PhotoID)
	ok = check("still there after wrong-album delete", code == 200, "code=%d", code) && ok
	gw, _ := do("GET", "/albums/"+uuid()+"/photos/"+p.PhotoID, nil, "")
	ok = check("get wrong album -> 404", gw.code == 404, "code=%d", gw.code) && ok
	d1, _ := do("DELETE", "/albums/"+album+"/photos/"+p.PhotoID, nil, "")
	d2, _ := do("DELETE", "/albums/"+album+"/photos/"+p.PhotoID, nil, "")
	ok = check("delete twice", (d1.code == 200 || d1.code == 204) && d2.code < 500, "codes %d %d", d1.code, d2.code) && ok
	ok = check("url gone", fetch(c.URL) != 200, "still 200") && ok

	// delete while still processing (right after 202), then make sure the
	// worker does not bring it back
	big := make([]byte, 8<<20)
	rand.Read(big)
	up2, _ := upload(album, big, "photo")
	var p2 photo
	json.Unmarshal(up2.body, &p2)
	d3, _ := do("DELETE", "/albums/"+album+"/photos/"+p2.PhotoID, nil, "")
	ok = check("delete during processing", d3.code == 200 || d3.code == 204, "code=%d", d3.code) && ok
	time.Sleep(3 * time.Second)
	_, code, _ = getPhoto(album, p2.PhotoID)
	ok = check("stays deleted after worker", code == 404, "code=%d", code) && ok

	// many concurrent deletes
	var ids []string
	for i := 0; i < 10; i++ {
		u, _ := upload(album, tinyPNG, "photo")
		var px photo
		json.Unmarshal(u.body, &px)
		ids = append(ids, px.PhotoID)
	}
	var urls []string
	for _, id := range ids {
		c, err := waitCompleted(album, id, 30*time.Second)
		if err == nil {
			urls = append(urls, c.URL)
		}
	}
	var wg sync.WaitGroup
	var bad int32
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			r, _ := do("DELETE", "/albums/"+album+"/photos/"+id, nil, "")
			if r.code != 200 && r.code != 204 {
				atomic.AddInt32(&bad, 1)
			}
			if _, c, _ := getPhoto(album, id); c != 404 {
				atomic.AddInt32(&bad, 1)
			}
		}(id)
	}
	wg.Wait()
	ok = check("concurrent deletes", bad == 0, "%d bad", bad) && ok
	for _, u := range urls {
		ok = check("concurrent url gone", fetch(u) != 200, "still 200") && ok
	}
	// missing photo field
	mf, _ := upload(album, tinyPNG, "notphoto")
	ok = check("missing field -> 400", mf.code == 400, "code=%d", mf.code) && ok
	return ok
}

func s10() bool {
	a, b := uuid(), uuid()
	putAlbum(a)
	putAlbum(b)
	const n = 25
	var mu sync.Mutex
	seqs := map[string][]int64{}
	ids := map[string][]string{}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		for _, al := range []string{a, b} {
			wg.Add(1)
			go func(al string) {
				defer wg.Done()
				r, _ := upload(al, tinyPNG, "photo")
				var p photo
				json.Unmarshal(r.body, &p)
				mu.Lock()
				seqs[al] = append(seqs[al], p.Seq)
				ids[al] = append(ids[al], p.PhotoID)
				mu.Unlock()
			}(al)
		}
	}
	wg.Wait()
	ok := true
	for _, al := range []string{a, b} {
		s := seqs[al]
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		for i := range s {
			if s[i] != int64(i+1) {
				ok = check("seq 1..n", false, "album %s got %v", al[:8], s)
				break
			}
		}
		// seq shown by GET must match
		p, _, _ := getPhoto(al, ids[al][0])
		ok = check("seq on GET", p.Seq >= 1, "p=%+v", p) && ok
	}
	return ok
}

// ---------------- load ----------------

type lat struct {
	mu   sync.Mutex
	d    []time.Duration
	errs int
	n    int
}

func (l *lat) add(d time.Duration, err bool) {
	l.mu.Lock()
	l.n++
	if err {
		l.errs++
	} else {
		l.d = append(l.d, d)
	}
	l.mu.Unlock()
}

func (l *lat) report(name string) {
	sort.Slice(l.d, func(i, j int) bool { return l.d[i] < l.d[j] })
	pct := func(p float64) time.Duration {
		if len(l.d) == 0 {
			return 0
		}
		return l.d[int(float64(len(l.d)-1)*p)]
	}
	fmt.Printf("%-34s n=%d err=%d  p50=%s p95=%s p99=%s\n", name, l.n, l.errs,
		pct(.5).Round(time.Millisecond), pct(.95).Round(time.Millisecond), pct(.99).Round(time.Millisecond))
}

func run(workers, total int, f func(i int)) {
	var next int64 = -1
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(atomic.AddInt64(&next, 1))
				if i >= total {
					return
				}
				f(i)
			}
		}()
	}
	wg.Wait()
}

func uploadAndWait(album string, data []byte, accept, complete *lat) {
	t := time.Now()
	r, err := upload(album, data, "photo")
	if err != nil || r.code != 202 {
		accept.add(0, true)
		complete.add(0, true)
		return
	}
	accept.add(time.Since(t), false)
	var p photo
	json.Unmarshal(r.body, &p)
	_, err = waitCompleted(album, p.PhotoID, 60*time.Second)
	complete.add(time.Since(t), err != nil)
}

func load() {
	sc := *scale
	// S11 concurrent creates
	var l11 lat
	run(50*sc, 1000*sc, func(i int) {
		r, err := putAlbum(uuid())
		l11.add(r.dur, err != nil || r.code >= 500)
	})
	l11.report("S11 concurrent album PUT")

	// S12 concurrent uploads, POST -> completed
	album := uuid()
	putAlbum(album)
	var a12, c12 lat
	small := make([]byte, 200<<10)
	rand.Read(small)
	run(25*sc, 200*sc, func(i int) { uploadAndWait(album, small, &a12, &c12) })
	c12.report("S12 upload POST->completed")

	// S13 mixed metadata
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = uuid()
		putAlbum(ids[i])
	}
	var l13 lat
	run(50*sc, 2000*sc, func(i int) {
		var r resp
		var err error
		if i%3 == 0 {
			r, err = putAlbum(ids[i%len(ids)])
		} else {
			r, err = do("GET", "/albums/"+ids[i%len(ids)], nil, "")
		}
		l13.add(r.dur, err != nil || r.code >= 500)
	})
	l13.report("S13 mixed GET/PUT metadata")

	// S14 metadata + uploads at once
	var m14, a14, c14 lat
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		run(30*sc, 1000*sc, func(i int) {
			r, err := do("GET", "/albums/"+ids[i%len(ids)], nil, "")
			m14.add(r.dur, err != nil || r.code >= 500)
		})
	}()
	go func() {
		defer wg.Done()
		run(15*sc, 100*sc, func(i int) { uploadAndWait(album, small, &a14, &c14) })
	}()
	wg.Wait()
	m14.report("S14 metadata during uploads")
	c14.report("S14 upload POST->completed")

	// S15 large uploads
	large := make([]byte, *largeMB<<20)
	rand.Read(large)
	var a15, c15 lat
	run(5*sc, 10*sc, func(i int) { uploadAndWait(album, large, &a15, &c15) })
	a15.report(fmt.Sprintf("S15 %dMB POST->202", *largeMB))
	c15.report(fmt.Sprintf("S15 %dMB POST->completed", *largeMB))

	r, _ := do("GET", "/albums", nil, "")
	var arr []json.RawMessage
	json.Unmarshal(r.body, &arr)
	fmt.Printf("final GET /albums: %d albums, %s\n", len(arr), r.dur.Round(time.Millisecond))
}

// burstOnly fires all uploads at once (like ChaosArena S12) and reports
// POST->202 and POST->completed percentiles.
func burstOnly() {
	album := uuid()
	putAlbum(album)
	data := make([]byte, *burstKB<<10)
	rand.Read(data)
	var a, c lat
	t := time.Now()
	run(*burst, *burst, func(i int) { uploadAndWait(album, data, &a, &c) })
	a.report("burst POST->202")
	c.report("burst POST->completed")
	fmt.Printf("burst wall time %s\n", time.Since(t).Round(time.Millisecond))
}

func main() {
	flag.Parse()
	fmt.Printf("target %s\n", *base)
	if *burst > 0 {
		burstOnly()
		return
	}
	scenario("S1 health", s1)
	scenario("S2 album create+read", s2)
	scenario("S3 async upload", s3)
	scenario("S4 delete", s4)
	scenario("S5 list albums", s5)
	scenario("S6 strict health", s1)
	scenario("S7-S9 delete edge cases", s7to9)
	scenario("S10 per-album seq", s10)
	if !*skipLoad {
		load()
	}
	if failures > 0 {
		fmt.Printf("\n%d check(s) FAILED\n", failures)
		os.Exit(1)
	}
	fmt.Println("\nall checks passed")
}
