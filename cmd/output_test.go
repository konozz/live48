package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDownloadStorage(t *testing.T) {
	const id = "1341186051671920640"
	const base = "GNZ48-唐果-261219-2314-" + id
	t.Setenv("POCKET_TOKEN", "")
	t.Setenv("POCKET_PA", "")

	t.Run("China replay start", func(t *testing.T) {
		for _, tc := range []struct {
			start, want string
			test        bool
		}{
			{"2026-12-19T15:14:59Z", "2026-12/" + base, false},
			{"2026-11-30T16:00:00Z", "2026-12/GNZ48-唐果-261201-0000-" + id, false},
			{"2026-12-01T00:59:59+09:00", "2026-11/GNZ48-唐果-261130-2359-" + id + "-test", true},
			{"2026-12-31T16:14:22Z", "2027-01/GNZ48-唐果-270101-0014-" + id, false},
		} {
			start, err := time.Parse(time.RFC3339, tc.start)
			if err != nil {
				t.Fatal(err)
			}
			const parent = "/Volumes/Nora/live48-data"
			got, err := newDownloadDir(parent, liveInfo{startTime: start, userName: "GNZ48-唐果"}, id, tc.test)
			if err != nil || got != parent+"/"+tc.want {
				t.Fatalf("%s: path %q, error %v", tc.start, got, err)
			}
		}
		if _, err := newDownloadDir("parent", liveInfo{}, id, false); err == nil {
			t.Fatal("missing replay start accepted")
		}
	})

	t.Run("parent precedence", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("LIVE48_OUTPUT_DIR", "")
		check := func(want string) {
			t.Helper()
			if got, err := downloadParent(); err != nil || got != want {
				t.Fatalf("parent = %q, want %q, error %v", got, want, err)
			}
		}
		check(filepath.Join(home, "Downloads"))
		t.Setenv("LIVE48_OUTPUT_DIR", filepath.Join(home, "env"))
		check(filepath.Join(home, "env"))
		saved := outputDirFlag
		defer func() { outputDirFlag = saved }()
		outputDirFlag = filepath.Join(home, "flag")
		check(outputDirFlag)
	})

	t.Run("missing or ordinary directory is not a mount", func(t *testing.T) {
		fake := t.TempDir()
		if checkMount(fake) == nil || checkMount(filepath.Join(fake, "absent")) == nil {
			t.Fatal("accepted fake mount")
		}
	})

	for _, layout := range []string{"2026-12", "old", "."} {
		t.Run("lookup "+layout, func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "a [literal] parent")
			t.Setenv("LIVE48_OUTPUT_DIR", parent)
			mkdir := func(parts ...string) string {
				t.Helper()
				dir := filepath.Join(parent, filepath.Join(parts...))
				if err := createDownloadDir(dir); err != nil {
					t.Fatal(err)
				}
				return dir
			}
			write := func(path, text string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			dir := mkdir(layout, base)
			testDir := mkdir(layout, base+"-test")
			mkdir(layout, base+"0")
			mkdir("unrelated", base)
			mkdir("2026-13", base)
			for mode, want := range map[bool]string{false: dir, true: testDir} {
				if got, err := findDownloadDir(id, mode); err != nil || got != want {
					t.Fatalf("burn lookup: %q, %v", got, err)
				}
			}
			if _, err := findDownloadDir("*", false); err == nil {
				t.Fatal("accepted wildcard ID")
			}

			checkAudio := func(want string) {
				t.Helper()
				if got, err := completedNotionAudio(id); err != nil || got != want {
					t.Fatalf("Notion audio = %q, want %q, error %v", got, want, err)
				}
			}
			other := filepath.Join(dir, "other-"+id+".m4a")
			write(other, "other")
			write(other+".complete", id)
			checkAudio("")
			if layout != "2026-12" {
				err := runGet(t.Context(), io.Discard, id, downloadOptions{})
				if err == nil || !strings.Contains(err.Error(), "incomplete legacy archive") {
					t.Fatalf("mismatched legacy filename: %v", err)
				}
			}
			path := filepath.Join(dir, base+".m4a")
			write(path, "")
			checkAudio("")
			if err := runGet(t.Context(), io.Discard, id, downloadOptions{}); err == nil || !strings.Contains(err.Error(), "invalid audio") {
				t.Fatalf("empty recording: %v", err)
			}
			write(path, "original")
			if err := runGet(t.Context(), io.Discard, id, downloadOptions{Video: true}); err == nil || !strings.Contains(err.Error(), "video unavailable") {
				t.Fatalf("audio-only archive with --video: %v", err)
			}
			for _, opts := range []downloadOptions{{}, {Video: true, SkipExistingAudio: true}} {
				if err := runGet(t.Context(), io.Discard, id, opts); err != nil {
					t.Fatal(err)
				}
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
				t.Fatal("existing recording changed")
			}
			checkAudio("")
			write(path+".complete", id+"0")
			checkAudio("")
			write(path+".complete", id+"\n")
			checkAudio(path)

			mkdir("2026-11", "second-"+base)
			if err := runGet(t.Context(), io.Discard, id, downloadOptions{}); err == nil || !strings.Contains(err.Error(), "multiple downloads") {
				t.Fatalf("ambiguous get: %v", err)
			}
			if _, err := completedNotionAudio(id); err == nil {
				t.Fatal("ambiguous audio accepted")
			}
			if _, err := findDownloadDir(id, false); err == nil {
				t.Fatal("ambiguous burn accepted")
			}
		})
	}
}

func TestMonthlyVideoBackfillLeavesLegacyArchive(t *testing.T) {
	parent := t.TempDir()
	const id = "1341186051671920640"
	const base = "GNZ48-唐果-261219-2314-" + id
	old := filepath.Join(parent, "old", base)
	modern := filepath.Join(parent, "2026-12", base)
	for _, d := range []string{old, modern} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := lookupDownload(parent, id, false); err == nil {
		t.Fatal("an incomplete duplicate should not be selected")
	}
	for ext, contents := range map[string]string{".m4a": "audio", ".mp4": "video", ".m4a.complete": id + "\n"} {
		if err := os.WriteFile(archiveFile(modern, ext), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := lookupDownload(parent, id, false); got != modern || err != nil {
		t.Fatalf("lookup: got %q, want %q, err %v", got, modern, err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal(err)
	}
}
