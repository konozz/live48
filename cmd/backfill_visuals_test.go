package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type visualRoundTrip func(*http.Request) (*http.Response, error)

func (fn visualRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestVisualClientProxy(t *testing.T) {
	const proxy = "http://127.0.0.1:8080"
	c, err := visualClient(proxy)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://pocketapi.48.cn/test", "http://media.example/123.ts", "https://media.example/123.m3u8"} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		got, err := c.Transport.(*http.Transport).Proxy(req)
		if err != nil || got.String() != proxy {
			t.Fatal(got, err)
		}
	}
	if _, err = visualClient("http://"); err == nil {
		t.Fatal("invalid proxy accepted")
	}
}

func TestVisualSegmentStopAndResume(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
		case 2:
			if r.Header.Get("Range") != "bytes=0-187" {
				t.Error("missing range")
			}
			w.Header().Set("Content-Range", "bytes 0-187/1000")
			w.WriteHeader(206)
			w.Write(make([]byte, 188))
		case 3:
			if r.Header.Get("Range") != "" {
				t.Error("expected whole segment after incomplete prefix")
			}
			fmt.Fprint(w, "full")
		default:
			t.Error("unexpected additional request")
		}
	}))
	defer server.Close()
	cache := t.TempDir()
	get := func(prefix int64) (string, error) {
		return visualSegment(t.Context(), server.Client(), cache, 0, server.URL+"/test.ts", segmentTime{0, 6}, prefix)
	}
	if _, err := get(188); err == nil || !strings.Contains(err.Error(), "HTTP status 429") || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
	path, err := get(188)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "full" {
		t.Fatal(string(b), err)
	}
	if again, err := get(188); err != nil || path != again || calls.Load() != 3 {
		t.Fatal(again, err)
	}
}

func TestBackfillSampledVisuals(t *testing.T) {
	for _, app := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(app); err != nil {
			t.Skip(err)
		}
	}
	parent := t.TempDir()
	t.Setenv("HOME", parent)
	t.Setenv("POCKET_TOKEN", "test")
	t.Setenv("POCKET_PA", "test")
	dir := filepath.Join(parent, "2026-12", "A-261222-0004-123")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{".m4a": "audio", ".m4a.complete": "123\n", ".lrc": "[00:00:00.000]viewer\t截图\n"}
	for ext, data := range files {
		if err := os.WriteFile(archiveFile(dir, ext), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := visualArchive(parent, dir, "456"); err == nil {
		t.Fatal("mismatched recording accepted")
	}
	ts := filepath.Join(parent, "input.ts")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=360x640:rate=10", "-t", "3", "-c:v", "mpeg2video", "-f", "mpegts", ts).CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	full, err := os.ReadFile(ts)
	if err != nil {
		t.Fatal(err)
	}
	prefix := len(full) / 2
	if len(videoPrefix(full[:prefix])) == 0 {
		t.Fatal("invalid test video")
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("token") != "" {
			t.Error("token sent to CDN")
		}
		switch r.URL.Path {
		case "/replay.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2,\n0.ts\n#EXTINF:2,\n1.ts\n#EXTINF:2,\n2.ts\n#EXTINF:2,\n3.ts\n#EXT-X-ENDLIST\n")
		case "/0.ts", "/3.ts":
			if r.Header.Get("Range") == "" {
				t.Error("whole segment requested")
			}
			http.ServeFile(w, r, ts)
		default:
			t.Errorf("unwanted path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: visualRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "pocketapi.48.cn" {
			if r.Header.Get("token") != "test" {
				t.Error("missing token")
			}
			data := fmt.Sprintf(`{"success":true,"content":{"liveId":"123","ctime":"1700000000000","playStreamPath":"%s/replay.m3u8"}}`, server.URL)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		}
		if !strings.HasPrefix(r.URL.String(), server.URL+"/") {
			return nil, fmt.Errorf("unexpected URL %s", r.URL)
		}
		return server.Client().Transport.RoundTrip(r)
	})}
	if err := backfillVisuals(t.Context(), io.Discard, client, parent, dir, "123", visualOptions{prefix: int64(prefix), timeout: time.Minute, prefetch: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "visuals")); !os.IsNotExist(err) || calls.Load() != 3 {
		t.Fatal("prefetch must cache only the two sampled segments")
	}
	for range 2 {
		if err := backfillVisuals(context.Background(), io.Discard, client, parent, dir, "123", visualOptions{prefix: int64(prefix), timeout: time.Minute}); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 4 { // 2 playlists, 2 segments, no repeated TS request
		t.Fatal(calls.Load())
	}
	for ext, s := range files {
		if b, e := os.ReadFile(archiveFile(dir, ext)); e != nil || string(b) != s {
			t.Fatal(ext, e)
		}
	}
	if _, err := os.Stat(filepath.Join(parent, ".visuals-cache", "123")); !os.IsNotExist(err) {
		t.Fatal("cache not removed")
	}
	b, err := os.ReadFile(filepath.Join(dir, "visuals", "index.json"))
	var index struct {
		Segments []segmentTime `json:"segments"`
	}
	if err != nil || json.Unmarshal(b, &index) != nil || len(index.Segments) != 4 {
		t.Fatal("expected full index", err)
	}
	selected, err := os.ReadFile(filepath.Join(dir, "visuals", "stills", frameName(0)))
	if err != nil {
		t.Fatal(err)
	}
	ref := filepath.Join(parent, "ref.jpg")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-threads", "1", "-i", ts, "-frames:v", "1", "-q:v", "2", "-threads", "1", ref).CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	if b, err := os.ReadFile(ref); err != nil || !bytes.Equal(selected, b) {
		t.Fatal("prefix produced a different first frame", err)
	}
}

func TestVisualRetries(t *testing.T) {
	opts := visualOptions{timeout: time.Second, retries: 2}
	for _, status := range []segmentHTTPError{{403, ""}, {429, ""}, {478, ""}, {503, ""}, {504, "60"}} {
		calls := 0
		err := fetchVisualSample(t.Context(), opts, 42, func(ctx context.Context) error { calls++; return status })
		if calls != 1 || err == nil || !strings.Contains(err.Error(), "segment 42 attempt 1: HTTP status") {
			t.Fatal(status, calls, err)
		}
	}
	for _, failure := range []error{segmentHTTPError{502, ""}, segmentHTTPError{504, ""}, io.ErrUnexpectedEOF, context.DeadlineExceeded} {
		if !transientSegmentError(failure) {
			t.Fatal("not recognized as transient", failure)
		}
	}
	calls := 0
	if err := fetchVisualSample(t.Context(), opts, 0, func(ctx context.Context) error {
		calls++
		if calls == 1 {
			return io.ErrUnexpectedEOF
		}
		return nil
	}); err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
	opts.retries = 0
	opts.timeout = time.Millisecond
	err := fetchVisualSample(t.Context(), opts, 1, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	if err == nil || !strings.Contains(err.Error(), "segment 1 attempt 1: context deadline exceeded") {
		t.Fatal(err)
	}
}

func TestMissingSampleBudget(t *testing.T) {
	budget := sampleBudget{limit: 1}
	for _, err := range []error{segmentHTTPError{429, ""}, segmentHTTPError{478, ""}, segmentHTTPError{403, ""}, segmentHTTPError{504, "30"}, context.Canceled, os.ErrPermission} {
		if budget.accept(1, err) {
			t.Fatalf("accepted %v", err)
		}
	}
	e := fmt.Errorf("segment 5 attempt 3: %w", segmentHTTPError{504, ""})
	if budget.accept(0, e) || !budget.accept(5, e) || budget.accept(6, e) {
		t.Fatal("skipped first segment or ignored cap")
	}
}

func TestVisualMissingSamples(t *testing.T) {
	for _, app := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(app); err != nil {
			t.Skip(err)
		}
	}
	parent := t.TempDir()
	t.Setenv("HOME", parent)
	t.Setenv("POCKET_TOKEN", "test")
	t.Setenv("POCKET_PA", "test")
	dir := filepath.Join(parent, "2026-12", "A-261222-0004-123")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for ext, s := range map[string]string{".m4a": "audio", ".m4a.complete": "123"} {
		if err := os.WriteFile(archiveFile(dir, ext), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ts := filepath.Join(parent, "input.ts")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=120x160:rate=10", "-t", "1", "-c:v", "mpeg2video", "-f", "mpegts", ts).CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	full, err := os.ReadFile(ts)
	if err != nil {
		t.Fatal(err)
	}
	var count, code, bad, extra atomic.Int32
	extra.Store(-1)
	client := &http.Client{Transport: visualRoundTrip(func(r *http.Request) (*http.Response, error) {
		result := &http.Response{StatusCode: 200, Header: make(http.Header)}
		var data []byte
		switch r.URL.Path {
		case "/live/api/v1/live/getLiveOne":
			data = []byte(`{"success":true,"content":{"liveId":"123","ctime":"1700000000000","playStreamPath":"https://example.org/replay.m3u8"}}`)
		case "/replay.m3u8":
			s := strings.Builder{}
			fmt.Fprint(&s, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := 0; i < int(count.Load()); i++ {
				fmt.Fprintf(&s, "#EXTINF:6,\n%d.ts\n", i)
			}
			fmt.Fprint(&s, "#EXT-X-ENDLIST\n")
			data = []byte(s.String())
		default:
			var n int32
			if _, e := fmt.Sscanf(r.URL.Path, "/%d.ts", &n); e != nil {
				return nil, e
			}
			if n == bad.Load() || n == extra.Load() {
				result.StatusCode = int(code.Load())
			} else {
				data = full
			}
		}
		result.Body = io.NopCloser(bytes.NewReader(data))
		return result, nil
	})}
	run := func(n, status, missing, second, percent int, ok bool) {
		t.Helper()
		count.Store(int32(n))
		code.Store(int32(status))
		bad.Store(int32(missing))
		extra.Store(int32(second))
		err := backfillVisuals(t.Context(), io.Discard, client, parent, dir, "123", visualOptions{timeout: time.Second, missingPercent: percent})
		if (err == nil) != ok {
			t.Fatalf("%d %d %d %d %d: %v", n, status, missing, second, percent, err)
		}
		if !ok {
			if _, err := os.Stat(filepath.Join(dir, "visuals")); !os.IsNotExist(err) {
				t.Fatal("published on failure")
			}
		}
	}
	run(50, 504, 0, -1, 2, false)
	// Each case must start with the same cache state, regardless of request order.
	clear := func() {
		if err := os.RemoveAll(filepath.Join(parent, ".visuals-cache")); err != nil {
			t.Fatal(err)
		}
	}
	clear()
	run(50, 429, 5, -1, 2, false)
	clear()
	run(50, 504, 5, -1, 0, false)
	clear()
	run(49, 504, 5, -1, 2, false)
	clear()
	run(50, 504, 5, 6, 2, false)
	clear()
	run(50, 504, 5, -1, 2, true)
	dest := filepath.Join(dir, "visuals")
	b, err := os.ReadFile(filepath.Join(dest, "missing-samples.json"))
	var report struct {
		Live    string `json:"live_id"`
		Count   int    `json:"sample_count"`
		Missing []int  `json:"missing_segments"`
	}
	if err != nil || json.Unmarshal(b, &report) != nil || report.Live != "123" || report.Count != 50 || len(report.Missing) != 1 || report.Missing[0] != 5 {
		t.Fatal(string(b), err)
	}
	var index struct {
		Segments []segmentTime `json:"segments"`
	}
	b, err = os.ReadFile(filepath.Join(dest, "index.json"))
	if err != nil || json.Unmarshal(b, &index) != nil || len(index.Segments) != 50 || index.Segments[49].Start != 294 {
		t.Fatal("incorrect timeline", err)
	}
	thumbs, _ := os.ReadDir(filepath.Join(dest, "thumbnails"))
	if len(thumbs) != 9 || thumbs[1].Name() != frameName(60) {
		t.Fatal("unexpected thumbnails", thumbs)
	}
	stills, _ := os.ReadDir(filepath.Join(dest, "stills"))
	if len(stills) == 0 {
		t.Fatal("missing stills")
	}
}

func TestGetPrefetchReuseAndDenial(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/blocked.ts" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, "segment")
	}))
	defer server.Close()
	dir := t.TempDir()
	for range 2 {
		if _, err := downloadSegments(t.Context(), []string{server.URL + "/1.ts"}, dir, 100, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if hits.Load() != 1 {
		t.Fatal("downloaded cached segment again")
	}
	if err := downloadFile(t.Context(), server.URL+"/blocked.ts", filepath.Join(dir, "blocked.ts")); err == nil || hits.Load() != 2 {
		t.Fatal("expected a single refusal", err)
	}
}
