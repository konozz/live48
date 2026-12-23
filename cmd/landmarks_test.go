package cmd

import (
	"context"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLandmarkRanking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell stub")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".local/share/live48-visuals/.venv/bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "test.jpg")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(f, image.NewGray(image.Rect(0, 0, 80, 80)), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, script string
		want         float64
	}{
		{"landmarks", `echo '[null,{"bonus":1.8,"expression":[0.6,0,0,0,0]}]'`, 30},
		{"no faces", "echo '[null,null]'", 0},
		{"wrong count", "echo '[null]'", 0},
		{"broken output", "echo invalid", 0},
		{"failure", "exit 1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "python"), []byte("#!/bin/sh\ncat >/dev/null\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			frames := []frame{{path: path, quality: 1}, {path: path, second: 30}}
			picks, err := rankCandidates(context.Background(), frames, nil)
			if err != nil || len(picks) != 1 || picks[0].second != tc.want {
				t.Fatalf("picks=%v err=%v", picks, err)
			}
		})
	}
}

func TestExpressionDiversity(t *testing.T) {
	neutral := &landmarkScore{}
	frames := []frame{{quality: 2, landmarks: neutral}, {second: 200, quality: .1, landmarks: neutral}, {second: 206, landmarks: &landmarkScore{Expression: [5]float64{.9}}}}
	for i := range frames[0].signature {
		frames[0].signature[i] = 50
	}
	got := chooseFrames(frames, nil)
	if len(got) != 2 || got[1].second != 206 {
		t.Fatal(got)
	}
}
