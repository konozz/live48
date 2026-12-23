package cmd

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	pigo "github.com/esimov/pigo/core"
)

//go:embed landmarks.py
var landmarkScript string

type landmarkScore struct {
	Bonus      float64
	Expression [5]float64
}

func expressionDistance(a, b *landmarkScore) float64 {
	var d float64
	for i, x := range a.Expression {
		delta := x - b.Expression[i]
		d += delta * delta
	}
	return math.Sqrt(d)
}

func landmarkFrames(ctx context.Context, dir string, frames []frame) ([]frame, error) {
	paths := make([]string, len(frames))
	for i, f := range frames {
		p, err := filepath.Abs(f.path)
		if err != nil {
			return nil, err
		}
		paths[i] = p
	}
	input, err := json.Marshal(paths)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute+time.Duration(len(frames))*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, ".venv", "bin", "python"), "-I", "-c", landmarkScript)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(input)
	data, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var scores []*landmarkScore
	if err = json.Unmarshal(data, &scores); err != nil {
		return nil, err
	}
	if len(scores) != len(frames) {
		return nil, fmt.Errorf("received %d scores for %d frames", len(scores), len(frames))
	}
	var selected []frame
	for i, s := range scores {
		if s != nil {
			f := frames[i]
			f.landmarks = s
			f.quality += s.Bonus
			selected = append(selected, f)
		}
	}
	return selected, nil
}

func rankCandidates(ctx context.Context, frames []frame, cues []float64) ([]frame, error) {
	if len(frames) == 0 {
		return nil, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, ".local", "share", "live48-visuals")
		if _, err := os.Stat(dir); err == nil {
			selected, err := landmarkFrames(ctx, dir, frames)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "MediaPipe unavailable (%v), using Pigo\n", err)
			} else if len(selected) > 0 {
				return chooseFrames(selected, cues), nil
			}
		}
	}
	// No runtime, inference failure or no usable faces: retain the original ranking.
	detector, err := pigo.NewPigo().Unpack(faceCascade)
	if err != nil {
		return nil, err
	}
	for i, f := range frames {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		file, err := os.Open(f.path)
		if err != nil {
			return nil, err
		}
		img, err := jpeg.Decode(file)
		file.Close()
		if err != nil {
			return nil, err
		}
		frames[i].quality += faceScore(detector, img)
	}
	return chooseFrames(frames, cues), nil
}
