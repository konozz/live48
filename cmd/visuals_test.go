package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestReactionRanking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.lrc")
	if err := os.WriteFile(path, []byte("[01:02:03.500]viewer\t截图\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cues, err := reactions(path)
	if err != nil || len(cues) != 1 || cues[0] != 3723.5 {
		t.Fatal(cues, err)
	}
	frames := []frame{{second: 3000}, {second: 3720}, {second: 3726}}
	got := chooseFrames(frames, cues)
	if len(got) != 1 || got[0].second != 3720 {
		t.Fatal(got)
	}
}

func TestVisualArchiveAndClip(t *testing.T) {
	for _, app := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(app); err != nil {
			t.Skip(err)
		}
	}
	dir := t.TempDir()
	ts := filepath.Join(dir, "input.ts")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=360x640:rate=10", "-t", "1", "-c:v", "mpeg2video", "-f", "mpegts", ts).CombinedOutput(); err != nil {
		t.Fatal(err, string(b))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/target.ts" {
			t.Errorf("unwanted request %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		http.ServeFile(w, r, ts)
	}))
	defer server.Close()
	data := playlistData{raw: []byte("#EXTM3U"), sliceURLs: []string{server.URL + "/first.ts", server.URL + "/target.ts", server.URL + "/last.ts"}, segments: []segmentTime{{0, 6}, {6, 6}, {12, 6}}}
	ctx := context.Background()
	if err := saveVisuals(ctx, dir, "123", liveInfo{playlistData: data}, []string{ts, ts, ts}, ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"source.m3u8", "index.json", "stills/00-00-00.000.jpg", "thumbnails/00-00-00.000.jpg"} {
		if st, err := os.Stat(filepath.Join(dir, "visuals", name)); err != nil || st.Size() == 0 {
			t.Fatal(name, err)
		}
	}
	if err := fetchClip(ctx, io.Discard, data, 6, 12, filepath.Join(dir, "out.mp4")); err != nil {
		t.Fatal(err)
	}
}
