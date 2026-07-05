package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grafov/m3u8"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

type liveInfo struct {
	sliceURLs []string
	msgURL    string
	userName  string
	startTime time.Time
}

type getLiveOneResp struct {
	Status  int    `json:"status"`
	Success bool   `json:"success"`
	Message string `json:"message"`
	Content struct {
		PlayStreamPath string `json:"playStreamPath"`
		MsgFilePath    string `json:"msgFilePath"`
		Ctime          string `json:"ctime"`
		User           struct {
			UserName string `json:"userName"`
		} `json:"user"`
	} `json:"content"`
}

var (
	getConcurrency int
	getTestMode    bool
	getNoDanmaku   bool
)

var getCmd = &cobra.Command{
	Use:   "get <liveid>",
	Short: "Download a live video and extract audio",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			return fmt.Errorf("ffmpeg command not found")
		}

		ctx := cmd.Context()
		liveID := args[0]
		info, err := fetchLiveInfo(ctx, liveID)
		if err != nil {
			return err
		}

		sliceURLs := info.sliceURLs
		if getTestMode && len(sliceURLs) > 10 {
			sliceURLs = sliceURLs[:10]
		}
		if len(sliceURLs) == 0 {
			return fmt.Errorf("no ts segments found for liveid %s", liveID)
		}

		outputBase := outputBaseName(info.userName, info.startTime, liveID, getTestMode)
		outputDir, err := outputDir(outputBase)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(outputDir, 0755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}

		fmt.Fprintf(cmd.OutOrStdout(), "Downloading %d segments to %s\n", len(sliceURLs), outputDir)
		tsFiles, err := downloadSegments(ctx, sliceURLs, outputDir, getConcurrency, cmd.OutOrStdout())
		if err != nil {
			return err
		}

		mp4Path := filepath.Join(outputDir, outputBase+".mp4")
		mp3Path := filepath.Join(outputDir, outputBase+".mp3")
		fmt.Fprintf(cmd.OutOrStdout(), "Merging TS segments into %s\n", mp4Path)
		if err := mergeTSToMP4(ctx, tsFiles, mp4Path); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Cleaning up TS segments\n")
		if err := cleanupFiles(tsFiles); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Extracting audio to %s\n", mp3Path)
		if err := extractMP3(ctx, mp4Path, mp3Path); err != nil {
			return err
		}

		lrcPath := filepath.Join(outputDir, outputBase+".lrc")
		assPath := filepath.Join(outputDir, outputBase+".danmaku.ass")
		danmakuMP4Path := filepath.Join(outputDir, outputBase+".danmaku.mp4")
		if info.msgURL != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "Downloading danmaku to %s\n", lrcPath)
			if err := downloadFile(ctx, info.msgURL, lrcPath); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Generating danmaku subtitles at %s\n", assPath)
			comments, err := parseLRC(lrcPath)
			if err != nil {
				return err
			}
			if err := writeDanmakuASS(comments, assPath); err != nil {
				return err
			}
			if !getNoDanmaku {
				fmt.Fprintf(cmd.OutOrStdout(), "Burning danmaku subtitles into %s\n", danmakuMP4Path)
				if err := burnDanmaku(ctx, mp4Path, assPath, danmakuMP4Path); err != nil {
					return err
				}
			}
		}

		fmt.Fprintf(cmd.OutOrStdout(), "MP4: %s\nMP3: %s\n", mp4Path, mp3Path)
		if info.msgURL != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "LRC: %s\nASS: %s\n", lrcPath, assPath)
			if !getNoDanmaku {
				fmt.Fprintf(cmd.OutOrStdout(), "Danmaku MP4: %s\n", danmakuMP4Path)
			}
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(getCmd)
	getCmd.Flags().IntVarP(&getConcurrency, "concurrency", "c", 10, "number of ts segments to download concurrently")
	getCmd.Flags().BoolVar(&getTestMode, "test", false, "test mode: download only the first 10 ts segments and add -test to output names")
	getCmd.Flags().BoolVar(&getNoDanmaku, "no-danmaku", false, "save danmaku files without burning them into the mp4")
}

func fetchLiveInfo(ctx context.Context, liveID string) (liveInfo, error) {
	reqBody := strings.NewReader(fmt.Sprintf(`{"liveId":%q}`, liveID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://msg48.org/api/live/getLiveOne", reqBody)
	if err != nil {
		return liveInfo{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return liveInfo{}, fmt.Errorf("get live info: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return liveInfo{}, fmt.Errorf("read live info response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return liveInfo{}, fmt.Errorf("get live info failed: status %d, body: %s", resp.StatusCode, string(body))
	}

	var liveResp getLiveOneResp
	if err := json.Unmarshal(body, &liveResp); err != nil {
		return liveInfo{}, fmt.Errorf("decode live info response: %w", err)
	}
	playlistURL := liveResp.Content.PlayStreamPath
	if !strings.HasSuffix(playlistURL, "m3u8") {
		return liveInfo{}, fmt.Errorf("live info response does not contain an m3u8 playlist: %s", string(body))
	}

	sliceURLs, err := fetchPlaylistSegments(ctx, playlistURL)
	if err != nil {
		return liveInfo{}, err
	}

	unixMilli, err := strconv.ParseInt(liveResp.Content.Ctime, 10, 64)
	if err != nil {
		return liveInfo{}, fmt.Errorf("parse ctime %q: %w", liveResp.Content.Ctime, err)
	}
	beijing, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return liveInfo{}, err
	}

	return liveInfo{
		sliceURLs: sliceURLs,
		msgURL:    liveResp.Content.MsgFilePath,
		userName:  liveResp.Content.User.UserName,
		startTime: time.UnixMilli(unixMilli).In(beijing),
	}, nil
}

func fetchPlaylistSegments(ctx context.Context, playlistURL string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, playlistURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get playlist: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get playlist failed: status %d", resp.StatusCode)
	}

	playlist, listType, err := m3u8.DecodeFrom(resp.Body, true)
	if err != nil {
		return nil, fmt.Errorf("decode playlist: %w", err)
	}
	if listType != m3u8.MEDIA {
		return nil, fmt.Errorf("expected media playlist, got %v", listType)
	}
	mediaPlaylist, ok := playlist.(*m3u8.MediaPlaylist)
	if !ok {
		return nil, fmt.Errorf("unexpected playlist type %T", playlist)
	}

	baseURL, err := url.Parse(playlistURL)
	if err != nil {
		return nil, fmt.Errorf("parse playlist url: %w", err)
	}
	var urls []string
	for _, segment := range mediaPlaylist.Segments {
		if segment == nil {
			continue
		}
		segmentURL, err := url.Parse(segment.URI)
		if err != nil {
			return nil, fmt.Errorf("parse segment url %q: %w", segment.URI, err)
		}
		urls = append(urls, baseURL.ResolveReference(segmentURL).String())
	}
	return urls, nil
}

func outputBaseName(userName string, startTime time.Time, liveID string, testMode bool) string {
	userName = sanitizePathName(userName)
	if userName == "" {
		userName = "unknown"
	}
	base := fmt.Sprintf("%s-%s-%s", userName, startTime.Format("060102-1504"), liveID)
	if testMode {
		base += "-test"
	}
	return base
}

func outputDir(baseName string) (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	return filepath.Join(homeDir, "Downloads", baseName), nil
}

func sanitizePathName(name string) string {
	replacer := strings.NewReplacer(
		"/", "_",
		"\\", "_",
		":", "_",
		"\x00", "",
	)
	return strings.TrimSpace(replacer.Replace(name))
}

func downloadSegments(ctx context.Context, urls []string, outputDir string, concurrency int, out io.Writer) ([]string, error) {
	concurrency = max(1, concurrency)
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(concurrency)

	paths := make([]string, len(urls))
	total := len(urls)
	progress := 0
	var progressMu sync.Mutex
	printDownloaded := func(filename string) {
		progressMu.Lock()
		defer progressMu.Unlock()
		progress++
		fmt.Fprintf(out, "[%d/%d] Downloaded %s\n", progress, total, filename)
	}

	for i, rawURL := range urls {
		i := i
		rawURL := rawURL
		parsedURL, err := url.Parse(rawURL)
		if err != nil {
			return nil, fmt.Errorf("parse segment url %q: %w", rawURL, err)
		}
		filename := filepath.Base(parsedURL.Path)
		if filename == "." || filename == "/" || filename == "" {
			filename = fmt.Sprintf("%05d.ts", i)
		}
		filePath := filepath.Join(outputDir, filename)
		paths[i] = filePath

		if _, err := os.Stat(filePath); err == nil {
			continue
		}

		g.Go(func() error {
			if err := downloadFile(ctx, rawURL, filePath); err != nil {
				return err
			}
			printDownloaded(filename)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return paths, nil
}

func downloadFile(ctx context.Context, rawURL string, filePath string) error {
	var lastErr error
	for attempt := 1; attempt <= 5; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
		} else {
			err = writeResponseBody(resp, rawURL, filePath)
			if err == nil {
				return nil
			}
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt*3) * time.Second):
		}
	}
	return fmt.Errorf("download %s: %w", rawURL, lastErr)
}

func writeResponseBody(resp *http.Response, rawURL string, filePath string) error {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s failed: status %d", rawURL, resp.StatusCode)
	}

	tmpPath := filePath + ".tmp"
	out, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmpPath, err)
	}
	_, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", tmpPath, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close %s: %w", tmpPath, closeErr)
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename %s to %s: %w", tmpPath, filePath, err)
	}
	return nil
}

func mergeTSToMP4(ctx context.Context, tsFiles []string, mp4Path string) error {
	listFile, err := os.CreateTemp(filepath.Dir(mp4Path), "ffmpeg-list-*.txt")
	if err != nil {
		return err
	}
	defer func() {
		_ = listFile.Close()
		_ = os.Remove(listFile.Name())
	}()

	for _, file := range tsFiles {
		if _, err := fmt.Fprintf(listFile, "file '%s'\n", escapeFFmpegConcatPath(file)); err != nil {
			return err
		}
	}
	if err := listFile.Close(); err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-f", "concat",
		"-safe", "0",
		"-i", listFile.Name(),
		"-c", "copy",
		mp4Path,
		"-y",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("merge ts to mp4: %w, output: %s", err, string(output))
	}
	return nil
}

func extractMP3(ctx context.Context, mp4Path string, mp3Path string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-i", mp4Path,
		"-vn",
		"-q:a", "0",
		"-map", "a",
		mp3Path,
		"-y",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("extract mp3: %w, output: %s", err, string(output))
	}
	return nil
}

func escapeFFmpegConcatPath(path string) string {
	return strings.ReplaceAll(path, "'", "'\\''")
}

func cleanupFiles(paths []string) error {
	var failed []string
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			failed = append(failed, fmt.Sprintf("%s: %v", path, err))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("cleanup ts files: %s", strings.Join(failed, "; "))
	}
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
		"-vf", "ass="+filepath.Base(filterASSPath),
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
