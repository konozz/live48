package cmd

import (
	"bytes"
	"context"
	"encoding/json"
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
	"syscall"
	"time"

	"github.com/grafov/m3u8"
	pocket "github.com/konozz/pocketgo"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

type liveInfo struct {
	playlistData
	title     string
	ownerID   string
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
	Prefetch          bool
	Concurrency       int
	TestMode          bool
	Burn              bool
	Video             bool
	SkipExistingAudio bool
}

var (
	getPrefetch    bool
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
			Prefetch:    getPrefetch,
			Concurrency: getConcurrency,
			TestMode:    getTestMode,
			Burn:        getBurn,
			Video:       getVideo,
		})
	},
}

func init() {
	rootCmd.AddCommand(getCmd)
	getCmd.Flags().BoolVar(&getPrefetch, "prefetch-only", false, "cache TS segments without merging or extracting images")
	getCmd.Flags().IntVarP(&getConcurrency, "concurrency", "c", 100, "number of ts segments to download concurrently")
	getCmd.Flags().BoolVar(&getTestMode, "test", false, "test mode: download only the first 10 ts segments and add -test to output names")
	getCmd.Flags().BoolVar(&getBurn, "burn", false, "run burn after the download finishes")
	getCmd.Flags().BoolVar(&getVideo, "video", false, "keep current video workflow: merge ts segments into mp4 and extract audio from it")
}

// A legacy recording may predate completion markers. Leave it in place even
// when Notion cannot automatically upload it. Only unfinished TS jobs resume.
func reuseDownload(ctx context.Context, out io.Writer, dir string, opts downloadOptions) (bool, error) {
	audio := archiveFile(dir, ".m4a")
	file, err := os.Lstat(audio)
	if os.IsNotExist(err) {
		for _, ext := range []string{".mp4", ".m4a.complete"} {
			path := archiveFile(dir, ext)
			if _, err := os.Lstat(path); err == nil {
				return false, fmt.Errorf("missing audio, inspect existing %s before downloading", path)
			} else if !os.IsNotExist(err) {
				return false, err
			}
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !file.Mode().IsRegular() || file.Size() == 0 {
		return false, fmt.Errorf("inspect invalid audio before downloading: %s", audio)
	}
	fmt.Fprintf(out, "Audio already exists: %s\n", audio)
	if opts.Video && !opts.SkipExistingAudio {
		video := archiveFile(dir, ".mp4")
		if f, err := os.Lstat(video); err != nil || !f.Mode().IsRegular() || f.Size() == 0 {
			return false, fmt.Errorf("video unavailable, refusing to overwrite existing audio: %s", video)
		}
		fmt.Fprintf(out, "MP4: %s\n", video)
	}
	if opts.Burn {
		return true, runBurn(ctx, dir, filepath.Base(dir), out)
	}
	return true, nil
}

func runGet(ctx context.Context, out io.Writer, liveID string, opts downloadOptions) error {
	if opts.Prefetch && (opts.Video || opts.Burn || opts.TestMode) {
		return fmt.Errorf("--prefetch-only requires a normal replay without --video, --burn or --test")
	}
	if opts.Burn && !opts.Video {
		return fmt.Errorf("--burn requires --video because burning danmaku needs an mp4 input")
	}

	parent, err := downloadParent()
	if err != nil {
		return err
	}
	existing, err := lookupDownload(parent, liveID, opts.TestMode)
	if err != nil {
		return err
	}
	if existing != "" {
		if done, err := reuseDownload(ctx, out, existing, opts); done || err != nil {
			return err
		}
		if !monthName.MatchString(filepath.Base(filepath.Dir(existing))) || filepath.Dir(existing) == parent {
			return fmt.Errorf("incomplete legacy archive, inspect before downloading: %s", existing)
		}
	}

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
	outputDir, err := newDownloadDir(parent, info, liveID, opts.TestMode)
	if err != nil {
		return err
	}
	if existing != "" && existing != outputDir {
		return fmt.Errorf("incomplete archive for live %s, inspect before downloading: %s", liveID, existing)
	}
	if err := createDownloadDir(outputDir); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	// Concurrent get/watch calls must not share segment and partial files.
	dir, err := os.Open(outputDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock download directory: %w", err)
	}
	if done, err := reuseDownload(ctx, out, outputDir, opts); done || err != nil {
		return err
	}
	outputBase := filepath.Base(outputDir)

	fmt.Fprintf(out, "Downloading %d segments to %s\n", len(sliceURLs), outputDir)
	tsFiles, err := downloadSegments(ctx, sliceURLs, outputDir, opts.Concurrency, out)
	if err != nil {
		return err
	}
	if opts.Prefetch {

		fmt.Fprintln(out, "Segments cached")
		return nil
	}

	mp4Path := filepath.Join(outputDir, outputBase+".mp4")
	audioPath := filepath.Join(outputDir, outputBase+".m4a")
	audioWorkPath := audioPath + ".partial.m4a"
	_ = os.Remove(audioPath + ".complete")
	lrcPath := filepath.Join(outputDir, outputBase+".lrc")
	hasDanmaku := info.msgURL != ""
	if hasDanmaku {
		fmt.Fprintf(out, "Downloading danmaku to %s\n", lrcPath)
		if err := downloadFile(ctx, info.msgURL, lrcPath); err != nil {
			return err
		}
	}

	fmt.Fprintln(out, "Processing segments")
	if err := saveVisuals(ctx, outputDir, liveID, info, tsFiles, lrcPath); err != nil {
		return fmt.Errorf("save visuals: %w", err)
	}
	if opts.Video {
		if err := mergeTSToMP4(ctx, tsFiles, mp4Path); err != nil {
			return err
		}
		if err := extractAudio(ctx, mp4Path, audioWorkPath); err != nil {
			return err
		}
	} else if err := mergeTSToM4A(ctx, tsFiles, audioWorkPath); err != nil {
		return err
	}
	if err := cleanupFiles(tsFiles); err != nil {
		return err
	}
	if err := os.Rename(audioWorkPath, audioPath); err != nil {
		return err
	}
	if !opts.TestMode {
		if err := os.WriteFile(audioPath+".complete", []byte(liveID+"\n"), 0600); err != nil {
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

	data, err := fetchPlaylistSegments(ctx, playlistURL)
	if err != nil {
		return liveInfo{}, err
	}

	unixMilli, err := strconv.ParseInt(liveResp.Ctime, 10, 64)
	if err != nil {
		return liveInfo{}, fmt.Errorf("parse ctime %q: %w", liveResp.Ctime, err)
	}
	return liveInfo{
		playlistData: *data, title: liveResp.Title, ownerID: liveResp.User.UserId,
		msgURL:    liveResp.MsgFilePath,
		userName:  liveResp.User.UserName,
		startTime: time.UnixMilli(unixMilli),
	}, nil
}

type segmentTime struct {
	Start    float64 `json:"start_seconds"`
	Duration float64 `json:"duration_seconds"`
}
type playlistData struct {
	raw       []byte
	sliceURLs []string
	segments  []segmentTime
}

func (info liveInfo) saveIndex(dir, id string, count int) error {
	if err := os.WriteFile(filepath.Join(dir, "source.m3u8"), info.raw, 0600); err != nil {
		return err
	}
	b, err := json.MarshalIndent(map[string]any{"live_id": id, "owner_id": info.ownerID, "name": info.userName, "title": info.title, "start": info.startTime.UTC(), "segments": info.segments[:count]}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "index.json"), b, 0600)
}

func fetchPlaylistSegments(ctx context.Context, playlistURL string) (*playlistData, error) {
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

	return parsePlaylist(resp.Body, playlistURL)
}

func parsePlaylist(body io.Reader, playlistURL string) (*playlistData, error) {
	var raw bytes.Buffer
	playlist, listType, err := m3u8.DecodeFrom(io.TeeReader(body, &raw), true)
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
	data := &playlistData{raw: raw.Bytes()}
	var start float64
	for _, segment := range mediaPlaylist.Segments {
		if segment == nil {
			continue
		}
		segmentURL, err := url.Parse(segment.URI)
		if err != nil {
			return nil, fmt.Errorf("parse segment url %q: %w", segment.URI, err)
		}
		if segment.Duration <= 0 {
			return nil, fmt.Errorf("invalid segment duration %v", segment.Duration)
		}
		data.sliceURLs = append(data.sliceURLs, baseURL.ResolveReference(segmentURL).String())
		data.segments = append(data.segments, segmentTime{start, segment.Duration})
		start += segment.Duration
	}
	return data, nil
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
		if ctx.Err() != nil {
			break
		}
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
			if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 429 || resp.StatusCode == 478 || (resp.StatusCode != 200 && resp.Header.Get("Retry-After") != "") {
				resp.Body.Close()
				return fmt.Errorf("download refused: HTTP status %d (Retry-After %q)", resp.StatusCode, resp.Header.Get("Retry-After"))
			}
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
