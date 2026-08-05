package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

var burnTestMode bool

var burnCmd = &cobra.Command{
	Use:   "burn <liveid>",
	Short: "Generate danmaku subtitles and burn them into a downloaded video",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			return fmt.Errorf("ffmpeg command not found")
		}

		liveID := args[0]
		dir, err := findDownloadDir(liveID, burnTestMode)
		if err != nil {
			return err
		}
		return runBurn(cmd.Context(), dir, filepath.Base(dir), cmd.OutOrStdout())
	},
}

func init() {
	rootCmd.AddCommand(burnCmd)
	burnCmd.Flags().BoolVar(&burnTestMode, "test", false, "test mode: use the -test output directory")
}

// findDownloadDir locates the directory `get` created for a liveid. The
// directory name ends with the liveid, so no live info request is needed.
func findDownloadDir(liveID string, testMode bool) (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	suffix := liveID
	if testMode {
		suffix += "-test"
	}

	matches, err := filepath.Glob(filepath.Join(homeDir, "Downloads", "*-"+suffix))
	if err != nil {
		return "", err
	}
	var dirs []string
	for _, match := range matches {
		info, err := os.Stat(match)
		if err != nil || !info.IsDir() {
			continue
		}
		dirs = append(dirs, match)
	}

	switch len(dirs) {
	case 0:
		return "", fmt.Errorf("no download found for liveid %s: run `live48 get %s` first", liveID, liveID)
	case 1:
		return dirs[0], nil
	default:
		return "", fmt.Errorf("multiple downloads found for liveid %s: %s", liveID, strings.Join(dirs, ", "))
	}
}

// runBurn turns the downloaded lrc into an ass subtitle file and burns it into
// the downloaded mp4. Both inputs must already exist.
func runBurn(ctx context.Context, outputDir string, outputBase string, out io.Writer) error {
	mp4Path := filepath.Join(outputDir, outputBase+".mp4")
	if _, err := os.Stat(mp4Path); err != nil {
		return fmt.Errorf("video not downloaded yet: %s", mp4Path)
	}
	lrcPath := filepath.Join(outputDir, outputBase+".lrc")
	if _, err := os.Stat(lrcPath); err != nil {
		return fmt.Errorf("danmaku not downloaded yet: %s", lrcPath)
	}

	assPath := filepath.Join(outputDir, outputBase+".danmaku.ass")
	danmakuMP4Path := filepath.Join(outputDir, outputBase+".danmaku.mp4")

	fmt.Fprintf(out, "Generating danmaku subtitles at %s\n", assPath)
	comments, err := parseLRC(lrcPath)
	if err != nil {
		return err
	}
	if err := writeDanmakuASS(comments, assPath); err != nil {
		return err
	}

	fmt.Fprintf(out, "Burning danmaku subtitles into %s\n", danmakuMP4Path)
	if err := burnDanmaku(ctx, mp4Path, assPath, danmakuMP4Path); err != nil {
		return err
	}

	fmt.Fprintf(out, "ASS: %s\nDanmaku MP4: %s\n", assPath, danmakuMP4Path)
	return nil
}

type lrcComment struct {
	time   float64
	user   string
	body   string
	lineNo int
}

var lrcLineRE = regexp.MustCompile(`^\[(\d+):(\d+):(\d+(?:\.\d+)?)\](.*?)\t(.*)$`)

func parseLRC(path string) ([]lrcComment, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var comments []lrcComment
	var bad []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimPrefix(scanner.Text(), "\ufeff")
		if strings.TrimSpace(line) == "" {
			continue
		}
		matches := lrcLineRE.FindStringSubmatch(line)
		if matches == nil {
			if len(bad) < 10 {
				bad = append(bad, fmt.Sprintf("%d: %s", lineNo, line))
			}
			continue
		}
		hours, _ := strconv.Atoi(matches[1])
		minutes, _ := strconv.Atoi(matches[2])
		seconds, err := strconv.ParseFloat(matches[3], 64)
		if err != nil {
			return nil, fmt.Errorf("parse lrc time at line %d: %w", lineNo, err)
		}
		comments = append(comments, lrcComment{
			time:   float64(hours*3600+minutes*60) + seconds,
			user:   strings.TrimSpace(matches[4]),
			body:   strings.TrimSpace(matches[5]),
			lineNo: lineNo,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("unparsable lrc lines: %s", strings.Join(bad, "; "))
	}
	sort.SliceStable(comments, func(i, j int) bool {
		if comments[i].time == comments[j].time {
			return comments[i].lineNo < comments[j].lineNo
		}
		return comments[i].time < comments[j].time
	})
	return comments, nil
}

func writeDanmakuASS(comments []lrcComment, outputPath string) error {
	const (
		width          = 540
		height         = 960
		font           = "Arial Unicode MS"
		fontSize       = 20
		bottomFraction = 0.5
	)

	windowTop := int(float64(height) * (1.0 - bottomFraction))
	marginX := 18
	marginY := 14
	lineHeight := max(fontSize+7, int(float64(fontSize)*1.45))
	yBottom := height - marginY - fontSize
	yTop := windowTop + marginY
	maxRows := max(1, ((yBottom-yTop)/lineHeight)+1)
	maxWidth := width - marginX*2

	prepared := make([]lrcComment, 0, len(comments))
	for _, comment := range comments {
		text := comment.body
		if comment.user != "" {
			text = comment.user + ": " + comment.body
		}
		text = trimToASSWidth(stripProblemGlyphs(text), fontSize, maxWidth)
		if text == "" {
			continue
		}
		comment.body = text
		prepared = append(prepared, comment)
	}

	var out strings.Builder
	out.WriteString(fmt.Sprintf(`[Script Info]
ScriptType: v4.00+
WrapStyle: 2
ScaledBorderAndShadow: yes
YCbCr Matrix: TV.709
PlayResX: %d
PlayResY: %d

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Danmaku,%s,%d,&H00FFFFFF,&H00FFFFFF,&HBB000000,&H80000000,0,0,0,0,100,100,0,0,1,2,0,7,0,0,0,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
`, width, height, font, fontSize))

	queue := make([]lrcComment, 0, maxRows)
	for i, comment := range prepared {
		queue = append(queue, comment)
		if len(queue) > maxRows {
			queue = queue[len(queue)-maxRows:]
		}

		start := comment.time
		end := start + 0.01
		if i+1 < len(prepared) {
			end = prepared[i+1].time
			if end <= start {
				end = start + 0.01
			}
		}

		for row := 0; row < len(queue); row++ {
			item := queue[len(queue)-1-row]
			y := yBottom - row*lineHeight
			if y < yTop {
				continue
			}
			out.WriteString(fmt.Sprintf(
				"Dialogue: 0,%s,%s,Danmaku,,0,0,0,,{\\pos(%d,%d)}%s\n",
				assTime(start),
				assTime(end),
				marginX,
				y,
				assEscape(item.body),
			))
		}
	}
	return os.WriteFile(outputPath, []byte(out.String()), 0644)
}

func burnDanmaku(ctx context.Context, mp4Path string, assPath string, outputPath string) error {
	filterASSPath := filepath.Join(filepath.Dir(assPath), "live48-danmaku-filter.ass")
	assBytes, err := os.ReadFile(assPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filterASSPath, assBytes, 0644); err != nil {
		return err
	}
	defer os.Remove(filterASSPath)

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-i", filepath.Base(mp4Path),
		"-vf", "ass=filename="+filepath.Base(filterASSPath),
		"-c:v", "libx264",
		"-crf", "20",
		"-preset", "medium",
		"-c:a", "aac",
		"-b:a", "128k",
		"-movflags", "+faststart",
		filepath.Base(outputPath),
	)
	cmd.Dir = filepath.Dir(mp4Path)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("burn danmaku: %w, output: %s", err, string(output))
	}
	return nil
}

func assTime(seconds float64) string {
	if seconds < 0 {
		seconds = 0
	}
	centiseconds := int(math.Round(seconds * 100))
	cs := centiseconds % 100
	totalSeconds := centiseconds / 100
	s := totalSeconds % 60
	totalMinutes := totalSeconds / 60
	m := totalMinutes % 60
	h := totalMinutes / 60
	return fmt.Sprintf("%d:%02d:%02d.%02d", h, m, s, cs)
}

func assEscape(text string) string {
	text = strings.ReplaceAll(text, `\`, `\\`)
	text = strings.ReplaceAll(text, "{", `\{`)
	text = strings.ReplaceAll(text, "}", `\}`)
	text = strings.ReplaceAll(text, "\n", `\N`)
	return text
}

func stripProblemGlyphs(text string) string {
	var b strings.Builder
	for _, r := range text {
		if r <= 0xffff {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func trimToASSWidth(text string, fontSize int, maxWidth int) string {
	if estimateASSWidth(text, fontSize) <= maxWidth {
		return text
	}
	const ellipsis = "..."
	available := maxWidth - estimateASSWidth(ellipsis, fontSize)
	var b strings.Builder
	for _, r := range text {
		candidate := b.String() + string(r)
		if estimateASSWidth(candidate, fontSize) > available {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String()) + ellipsis
}

func estimateASSWidth(text string, fontSize int) int {
	total := 0.0
	for _, r := range text {
		switch {
		case r == ' ' || r == '\t':
			total += 0.55
		case r >= 0x2e80:
			total += 1.0
		default:
			total += 0.58
		}
	}
	return int(math.Ceil(total * float64(fontSize)))
}
