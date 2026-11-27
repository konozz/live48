package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grafov/m3u8"
	"github.com/spf13/cobra"
	pocket "github.com/konozz/pocketgo"
	"golang.org/x/sync/errgroup"
)

type liveInfo struct {
	sliceURLs []string
	msgURL    string
	userName  string
	startTime time.Time
}

var errLiveNotReady = errors.New("live playlist is not ready")

type liveNotReadyError struct {
	playlistURL string
}

func (e liveNotReadyError) Error() string {
	return fmt.Sprintf("%v: %s", errLiveNotReady, e.playlistURL)
}

func (e liveNotReadyError) Unwrap() error {
	return errLiveNotReady
}

type downloadOptions struct {
	Concurrency int
	TestMode    bool
	Burn        bool
	Video       bool
}

var (
	getConcurrency int
	getTestMode    bool
	getBurn        bool
	getVideo       bool
)

var getCmd = &cobra.Command{
	Use:   "get <liveid>",
	Short: "Download live audio and danmaku",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGet(cmd.Context(), cmd.OutOrStdout(), args[0], downloadOptions{
			Concurrency: getConcurrency,
			TestMode:    getTestMode,
			Burn:        getBurn,
			Video:       getVideo,
		})
	},
}

func init() {
	rootCmd.AddCommand(getCmd)
	getCmd.Flags().IntVarP(&getConcurrency, "concurrency", "c", 100, "number of ts segments to download concurrently")
	getCmd.Flags().BoolVar(&getTestMode, "test", false, "test mode: download only the first 10 ts segments and add -test to output names")
	getCmd.Flags().BoolVar(&getBurn, "burn", false, "run burn after the download finishes")
	getCmd.Flags().BoolVar(&getVideo, "video", false, "keep current video workflow: merge ts segments into mp4 and extract audio from it")
}

func runGet(ctx context.Context, out io.Writer, liveID string, opts downloadOptions) error {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return fmt.Errorf("ffmpeg command not found")
	}

	info, err := fetchLiveInfo(ctx, liveID)
	if err != nil {
		return err
	}

	sliceURLs := info.sliceURLs
	if opts.TestMode && len(sliceURLs) > 10 {
		sliceURLs = sliceURLs[:10]
	}
	if len(sliceURLs) == 0 {
		return fmt.Errorf("no ts segments found for liveid %s", liveID)
	}
	if opts.Burn && !opts.Video {
		return fmt.Errorf("--burn requires --video because burning danmaku needs an mp4 input")
	}

	outputBase := outputBaseName(info.userName, info.startTime, liveID, opts.TestMode)
	outputDir, err := outputDir(outputBase)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	fmt.Fprintf(out, "Downloading %d segments to %s\n", len(sliceURLs), outputDir)
	tsFiles, err := downloadSegments(ctx, sliceURLs, outputDir, opts.Concurrency, out)
	if err != nil {
		return err
	}

	mp4Path := filepath.Join(outputDir, outputBase+".mp4")
	audioPath := filepath.Join(outputDir, outputBase+".m4a")
	audioWorkPath := audioPath + ".partial.m4a"
	_ = os.Remove(audioPath + ".complete")
	if opts.Video {
		fmt.Fprintf(out, "Merging TS segments into %s\n", mp4Path)
		if err := mergeTSToMP4(ctx, tsFiles, mp4Path); err != nil {
			return err
		}
		fmt.Fprintf(out, "Cleaning up TS segments\n")
		if err := cleanupFiles(tsFiles); err != nil {
			return err
		}
		fmt.Fprintf(out, "Extracting audio to %s\n", audioPath)
		if err := extractAudio(ctx, mp4Path, audioWorkPath); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "Merging TS audio into %s\n", audioPath)
		if err := mergeTSToM4A(ctx, tsFiles, audioWorkPath); err != nil {
			return err
		}
		fmt.Fprintf(out, "Cleaning up TS segments\n")
		if err := cleanupFiles(tsFiles); err != nil {
			return err
		}
	}

	if err := os.Rename(audioWorkPath, audioPath); err != nil {
		return err
	}
	if !opts.TestMode {
		if err := os.WriteFile(audioPath+".complete", []byte(liveID+"\n"), 0600); err != nil {
			return err
		}
	}
	lrcPath := filepath.Join(outputDir, outputBase+".lrc")
	hasDanmaku := info.msgURL != ""
	if hasDanmaku {
		fmt.Fprintf(out, "Downloading danmaku to %s\n", lrcPath)
		if err := downloadFile(ctx, info.msgURL, lrcPath); err != nil {
			return err
		}
	}

	if opts.Video {
		fmt.Fprintf(out, "MP4: %s\n", mp4Path)
	}
	fmt.Fprintf(out, "Audio: %s\n", audioPath)
	if hasDanmaku {
		fmt.Fprintf(out, "LRC: %s\n", lrcPath)
	}

	if opts.Burn {
		if !hasDanmaku {
			fmt.Fprintf(out, "This live has no danmaku file, skipping burn\n")
			return nil
		}
		return runBurn(ctx, outputDir, outputBase, out)
	}
	return nil
}

func liveAudioPath(info liveInfo, liveID string, testMode bool) (string, error) {
	outputBase := outputBaseName(info.userName, info.startTime, liveID, testMode)
	outputDir, err := outputDir(outputBase)
	if err != nil {
		return "", err
	}
	return filepath.Join(outputDir, outputBase+".m4a"), nil
}

func fetchLiveInfo(ctx context.Context, liveID string) (liveInfo, error) {
	token := os.Getenv("POCKET_TOKEN")
	pa := os.Getenv("POCKET_PA")
	if token == "" || pa == "" {
		return liveInfo{}, fmt.Errorf("POCKET_TOKEN and POCKET_PA must both be set")
	}

	client := pocket.NewClient(token, 0, nil, pa)
	liveResp, err := client.GetLiveInfo(liveID)
	if err != nil {
		return liveInfo{}, fmt.Errorf("get live info: %w", err)
	}

	playlistURL := liveResp.PlayStreamPath
	if !strings.HasSuffix(playlistURL, "m3u8") {
		return liveInfo{}, liveNotReadyError{playlistURL: playlistURL}
	}

	sliceURLs, err := fetchPlaylistSegments(ctx, playlistURL)
	if err != nil {
		return liveInfo{}, err
	}

	unixMilli, err := strconv.ParseInt(liveResp.Ctime, 10, 64)
	if err != nil {
		return liveInfo{}, fmt.Errorf("parse ctime %q: %w", liveResp.Ctime, err)
	}
	beijing, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return liveInfo{}, err
	}

	return liveInfo{
		sliceURLs: sliceURLs,
		msgURL:    liveResp.MsgFilePath,
		userName:  liveResp.User.UserName,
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

	if !mediaPlaylist.Closed {
		return nil, liveNotReadyError{playlistURL: playlistURL}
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

type pendingSegment struct {
	url      string
	path     string
	filename string
}

func downloadSegments(ctx context.Context, urls []string, outputDir string, concurrency int, out io.Writer) ([]string, error) {
	concurrency = max(1, concurrency)

	paths := make([]string, len(urls))
	var pending []pendingSegment
	for i, rawURL := range urls {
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
		pending = append(pending, pendingSegment{url: rawURL, path: filePath, filename: filename})
	}

	total := len(urls)
	skipped := total - len(pending)
	if skipped > 0 {
		fmt.Fprintf(out, "Skipping %d segments already downloaded\n", skipped)
	}

	// Count the skipped segments as done so the progress counter reaches total.
	progress := skipped
	var progressMu sync.Mutex
	printDownloaded := func(filename string) {
		progressMu.Lock()
		defer progressMu.Unlock()
		progress++
		fmt.Fprintf(out, "[%d/%d] Downloaded %s\n", progress, total, filename)
	}

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(concurrency)
	for _, segment := range pending {
		g.Go(func() error {
			if err := downloadFile(ctx, segment.url, segment.path); err != nil {
				return err
			}
			printDownloaded(segment.filename)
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
	listPath, cleanup, err := writeFFmpegConcatList(tsFiles, filepath.Dir(mp4Path))
	if err != nil {
		return err
	}
	defer cleanup()

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-f", "concat",
		"-safe", "0",
		"-i", listPath,
		"-c", "copy",
		mp4Path,
		"-y",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("merge ts to mp4: %w, output: %s", err, string(output))
	}
	return nil
}

func mergeTSToM4A(ctx context.Context, tsFiles []string, audioPath string) error {
	listPath, cleanup, err := writeFFmpegConcatList(tsFiles, filepath.Dir(audioPath))
	if err != nil {
		return err
	}
	defer cleanup()

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-f", "concat",
		"-safe", "0",
		"-i", listPath,
		"-vn",
		"-map", "a",
		"-c:a", "copy",
		audioPath,
		"-y",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("merge ts audio to m4a: %w, output: %s", err, string(output))
	}
	return nil
}

func extractAudio(ctx context.Context, mp4Path string, audioPath string) error {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-i", mp4Path,
		"-vn",
		"-map", "a",
		"-c:a", "copy",
		audioPath,
		"-y",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("extract audio: %w, output: %s", err, string(output))
	}
	return nil
}

func writeFFmpegConcatList(tsFiles []string, dir string) (string, func(), error) {
	listFile, err := os.CreateTemp(dir, "ffmpeg-list-*.txt")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		_ = listFile.Close()
		_ = os.Remove(listFile.Name())
	}

	for _, file := range tsFiles {
		if _, err := fmt.Fprintf(listFile, "file '%s'\n", escapeFFmpegConcatPath(file)); err != nil {
			cleanup()
			return "", nil, err
		}
	}
	if err := listFile.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return listFile.Name(), cleanup, nil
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
