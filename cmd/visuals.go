package cmd

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"fmt"
	pigo "github.com/esimov/pigo/core"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sync/errgroup"
)

// Pigo v1.4.6, see cascade/LICENSE.
//
//go:embed cascade/facefinder
var faceCascade []byte

func faceScore(detector *pigo.Pigo, img image.Image) float64 {
	b := img.Bounds()
	short := min(b.Dx(), b.Dy())
	if short < 40 {
		return 0
	}
	params := pigo.CascadeParams{
		MinSize: short / 6, MaxSize: short, ShiftFactor: 0.07, ScaleFactor: 1.12,
		ImageParams: pigo.ImageParams{Pixels: pigo.RgbToGrayscale(img), Cols: b.Dx(), Rows: b.Dy(), Dim: b.Dx()},
	}
	faces := detector.ClusterDetections(detector.RunCascade(params, 0), 0.2)
	var score float64
	for _, face := range faces {
		if face.Q < 5 {
			continue
		}
		score = math.Max(score, 1.5+math.Min(0.5, float64(face.Q)/60))
	}
	return score
}

type frame struct {
	landmarks *landmarkScore
	second    float64
	path      string
	quality   float64
	signature [12 * 16]float64
}

// Sample the inner image so a sharp logo or border cannot dominate the ranking.
func (f *frame) measure(img image.Image) {
	b := img.Bounds()
	gray := func(x, y int) float64 { return float64(color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y) }
	var edges, light float64
	for y := 0; y < 160; y++ {
		for x := 0; x < 120; x++ {
			i, j := b.Min.X+(x+10)*b.Dx()/140, b.Min.Y+(y+10)*b.Dy()/180
			v := gray(i, j)
			f.signature[y/10*12+x/10] += v / 100
			light += v
			edges += math.Abs(4*v - gray(i-1, j) - gray(i+1, j) - gray(i, j-1) - gray(i, j+1))
		}
	}
	f.quality = math.Log1p(edges / 19200)
	if light/19200 < 28 || light/19200 > 235 {
		f.quality -= 4
	}
}

func reactions(path string) ([]float64, error) {
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var result []float64
	s := bufio.NewScanner(file)
	for s.Scan() {
		line, body, ok := strings.Cut(s.Text(), "\t")
		if !ok {
			continue
		}
		for _, word := range []string{"截图", "拍照", "好看", "好美", "好可爱", "好漂亮", "衣服", "造型", "发型", "笑死", "哈哈哈"} {
			if strings.Contains(body, word) {
				var h, m int
				var sec float64
				if n, _ := fmt.Sscanf(line, "[%d:%d:%f]", &h, &m, &sec); n == 3 {
					result = append(result, float64(h*3600+m*60)+sec)
				}
				break
			}
		}
	}
	return result, s.Err()
}

func difference(a, b frame) float64 {
	var d float64
	for i, v := range a.signature {
		d += math.Abs(v - b.signature[i])
	}
	return d / float64(len(a.signature))
}

func chooseFrames(frames []frame, cues []float64) []frame {
	var picks []frame
	for len(picks) < 15 {
		best, score := -1, math.Inf(-1)
		for i, f := range frames {
			bonus := 0.0
			for _, t := range cues {
				if t >= f.second-2 && t <= f.second+10 {
					bonus += 0.32
				}
			}
			expression := 1.0
			diversity, gap := 45.0, 180.0
			for _, p := range picks {
				if f.landmarks != nil && p.landmarks != nil {
					expression = math.Min(expression, expressionDistance(f.landmarks, p.landmarks))
				}
				gap = math.Min(gap, math.Abs(p.second-f.second))
				diversity = math.Min(diversity, difference(f, p))
			}
			if gap < 12 || diversity < 6 {
				continue
			}
			rank := f.quality + math.Min(1, bonus) + diversity/28 + gap/240
			if f.landmarks != nil {
				rank += 1.2 * expression
			}
			if rank > score {
				best, score = i, rank
			}
		}
		if best < 0 {
			break
		}
		picks = append(picks, frames[best])
	}
	sort.Slice(picks, func(i, j int) bool { return picks[i].second < picks[j].second })
	return picks
}

func frameName(seconds float64) string {
	t := int(math.Round(seconds * 1000))
	return fmt.Sprintf("%02d-%02d-%02d.%03d.jpg", t/3600000, t/60000%60, t/1000%60, t%1000)
}

func saveVisuals(ctx context.Context, dir, id string, info liveInfo, ts []string, lrc string) error {
	return saveVisualSamples(ctx, dir, id, info, ts, lrc, frameSamples(info.segments[:len(ts)]))
}

func saveVisualSamples(ctx context.Context, dir, id string, info liveInfo, ts []string, lrc string, samples []frameSample) error {
	if len(ts) == 0 || ts[0] == "" || len(samples) == 0 || samples[0].index != 0 {
		return fmt.Errorf("first segment required to identify the video stream")
	}
	dest := filepath.Join(dir, "visuals")
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		// An interrupted audio merge can resume after the visual directory was published.
		if _, err := os.Stat(filepath.Join(dest, "index.json")); err == nil {
			return nil
		}
		return fmt.Errorf("inspect existing %s", dest)
	}
	stage, err := os.MkdirTemp(dir, ".visuals-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := info.saveIndex(stage, id, len(ts)); err != nil {
		return err
	}
	probe, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_type", "-of", "csv=p=0", ts[0]).Output()
	if err != nil {
		return fmt.Errorf("probe video: %w", err)
	}
	if bytes.Contains(probe, []byte("video")) {
		cues, err := reactions(lrc)
		if err != nil {
			return err
		}
		if err := extractFrames(ctx, stage, ts, info.segments[:len(ts)], cues, samples); err != nil {
			return err
		}
	}
	return os.Rename(stage, dest)
}

func extractFrames(ctx context.Context, dir string, ts []string, segments []segmentTime, cues []float64, samples []frameSample) error {
	thumbs, stills := filepath.Join(dir, "thumbnails"), filepath.Join(dir, "stills")
	for _, d := range []string{thumbs, stills} {
		if err := os.Mkdir(d, 0700); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(dir, "samples-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	frames := make([]frame, len(ts))
	g, work := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for _, sample := range samples {
		i, thumb := sample.index, sample.thumb
		s := segments[i]
		g.Go(func() error {
			name := frameName(s.Start)
			path := filepath.Join(tmp, name)
			args := []string{"-v", "error", "-threads", "1", "-i", ts[i], "-frames:v", "1", "-q:v", "2", "-threads", "1", path}
			if thumb {
				args = append(args, "-frames:v", "1", "-vf", "scale=min(320\\,iw):-2", "-q:v", "7", "-threads", "1", filepath.Join(thumbs, name))
			}
			if out, err := exec.CommandContext(work, "ffmpeg", args...).CombinedOutput(); err != nil {
				return fmt.Errorf("frame %s: %w %s", name, err, out)
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			img, err := jpeg.Decode(bytes.NewReader(b))
			if err != nil {
				return err
			}
			frames[i] = frame{second: s.Start, path: path}
			frames[i].measure(img)

			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	var candidates []frame
	for _, f := range frames {
		if f.path != "" {
			candidates = append(candidates, f)
		}
	}
	picks, err := rankCandidates(ctx, candidates, cues)
	if err != nil {
		return err
	}
	for _, f := range picks {
		if err := os.Rename(f.path, filepath.Join(stills, filepath.Base(f.path))); err != nil {
			return err
		}
	}
	return nil
}

type frameSample struct {
	index int
	thumb bool
}

func frameSamples(segments []segmentTime) []frameSample {
	var samples []frameSample
	// Use the independent opening frame of the nearest segment every six seconds.
	next := 0.0
	for i, s := range segments {
		if i+1 < len(segments) && (s.Start+segments[i+1].Start)/2 < next {
			continue
		}
		thumb := int(next)%30 == 0
		for next <= s.Start+s.Duration/2 {
			next += 6
		}
		samples = append(samples, frameSample{i, thumb})
	}
	return samples
}
