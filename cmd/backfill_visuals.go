package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	pocket "github.com/konozz/pocketgo"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

func init() {
	var archive, proxy string
	var opts visualOptions
	cmd := &cobra.Command{
		Use: "visuals <liveid>", Short: "Add replay stills to an existing completed recording",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			parent, err := downloadParent()
			if err != nil {
				return err
			}
			if opts.prefix < 0 || opts.prefix > 4<<20 {
				return fmt.Errorf("prefix must be between 0 and 4194304 bytes")
			}
			if opts.timeout <= 0 || opts.timeout > 120*time.Second || opts.retries < 0 || opts.retries > 3 {
				return fmt.Errorf("segment timeout must be positive and at most 120s, retries must be 0–3")
			}
			if opts.missingPercent < 0 || opts.missingPercent > 2 {
				return fmt.Errorf("allow-missing-percent must be between 0 and 2")
			}
			client, err := visualClient(proxy)
			if err != nil {
				return err
			}
			defer client.CloseIdleConnections()
			return backfillVisuals(cmd.Context(), cmd.OutOrStdout(), client, parent, archive, args[0], opts)
		},
	}
	cmd.Flags().StringVar(&archive, "archive-dir", "", "specific existing recording under the output parent")
	cmd.Flags().StringVar(&proxy, "proxy", "", "use this HTTP(S) proxy for metadata, playlist and all segments")
	cmd.Flags().DurationVar(&opts.timeout, "segment-timeout", 120*time.Second, "time budget per segment attempt")
	cmd.Flags().IntVar(&opts.retries, "segment-retries", 0, "retry transient segment failures up to 3 times on the same route")
	cmd.Flags().BoolVar(&opts.prefetch, "prefetch-only", false, "cache samples without extracting images")
	cmd.Flags().IntVar(&opts.missingPercent, "allow-missing-percent", 0, "allow 0–2% of planned samples to fail transiently, excluding the first")
	cmd.Flags().Int64Var(&opts.prefix, "prefix-bytes", 0, "request opening bytes of each sampled TS (0 for whole segments)")
	rootCmd.AddCommand(cmd)
}

func visualClient(proxy string) (*http.Client, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 100
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("invalid proxy URL")
		}
		t.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: t, Timeout: 120 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if via[0].Method == http.MethodPost || len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}}, nil
}

func visualArchive(parent, dir, id string) (string, error) {
	if dir == "" {
		var err error
		dir, err = lookupDownload(parent, id, false)
		if err != nil {
			return "", err
		}
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	match := archiveName.FindStringSubmatch(filepath.Base(dir))
	if match == nil || match[1] != id || match[2] != "" {
		return "", fmt.Errorf("expected existing recording for %s", id)
	}
	container := filepath.Dir(dir)
	if container != parent && (filepath.Dir(container) != parent || (filepath.Base(container) != "old" && !monthName.MatchString(filepath.Base(container)))) {
		return "", fmt.Errorf("recording outside output parent")
	}
	for _, d := range []string{container, dir} {
		if st, e := os.Lstat(d); e != nil || !st.IsDir() {
			return "", fmt.Errorf("invalid recording directory %s", d)
		}
	}
	for _, ext := range []string{".m4a", ".m4a.complete"} {
		if f, e := os.Lstat(archiveFile(dir, ext)); e != nil || !f.Mode().IsRegular() || f.Size() == 0 {
			return "", fmt.Errorf("missing or invalid %s for %s", ext, id)
		}
	}
	marker, err := os.ReadFile(archiveFile(dir, ".m4a.complete"))
	if err != nil || strings.TrimSpace(string(marker)) != id {
		return "", fmt.Errorf("invalid completion marker for %s", id)
	}
	return dir, nil
}

type visualOptions struct {
	prefetch       bool
	prefix         int64
	timeout        time.Duration
	retries        int
	missingPercent int
}

type sampleBudget struct {
	limit    int64
	failures atomic.Int64
}

func (b *sampleBudget) accept(index int, err error) bool {
	// The first segment determines whether the replay has video.
	return index != 0 && b.limit > 0 && transientSegmentError(err) && b.failures.Add(1) <= b.limit
}

func backfillVisuals(ctx context.Context, out io.Writer, client *http.Client, parent, dir, id string, opts visualOptions) error {
	dir, err := visualArchive(parent, dir, id)
	if err != nil {
		return err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	dest := filepath.Join(dir, "visuals")
	if st, e := os.Lstat(dest); !os.IsNotExist(e) {
		if e != nil || !st.IsDir() {
			return fmt.Errorf("inspect existing %s", dest)
		}
		var index struct {
			LiveID   string        `json:"live_id"`
			Segments []segmentTime `json:"segments"`
		}
		b, err := os.ReadFile(filepath.Join(dest, "index.json"))
		if err != nil || json.Unmarshal(b, &index) != nil || index.LiveID != id || len(index.Segments) == 0 {
			return fmt.Errorf("inspect existing %s", dest)
		}
		fmt.Fprintln(out, "Already exists:", dest)
		return nil
	}
	info, err := visualInfo(ctx, client, id)
	if err != nil {
		return err
	}
	base := filepath.Join(parent, ".visuals-cache")
	cache := filepath.Join(base, id)
	for _, d := range []string{base, cache} {
		if err = os.Mkdir(d, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		if st, e := os.Lstat(d); e != nil || !st.IsDir() {
			return fmt.Errorf("invalid cache %s", d)
		}
	}
	cacheLock, err := os.Open(cache)
	if err != nil {
		return err
	}
	defer cacheLock.Close()
	if err = syscall.Flock(int(cacheLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	samples := frameSamples(info.segments)
	fmt.Fprintf(out, "Sampling %d of %d segments for %s\n", len(samples), len(info.segments), id)
	budget := sampleBudget{limit: int64(len(samples) * opts.missingPercent / 100)}
	files := make([]string, len(info.segments))
	g, work := errgroup.WithContext(ctx)
	g.SetLimit(100)
	for _, sample := range samples {
		if work.Err() != nil {
			break
		}
		i := sample.index
		g.Go(func() error {
			if err := work.Err(); err != nil {
				return err
			}
			err := fetchVisualSample(work, opts, i, func(attempt context.Context) error {
				path, err := visualSegment(attempt, client, cache, i, info.sliceURLs[i], info.segments[i], opts.prefix)
				if err == nil {
					files[i] = path
				}
				return err
			})
			if err != nil && work.Err() == nil && budget.accept(i, err) {
				fmt.Fprintf(os.Stderr, "Omitting sample after transient failure: %v\n", err)
				return nil
			}
			return err
		})
	}
	if err = g.Wait(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if opts.prefetch {
		fmt.Fprintln(out, "Samples cached")
		return nil
	}
	// Retain the original segment numbers and thumbnail schedule. A missing
	// segment must never shift later timestamps or change the playlist index.
	available := make([]frameSample, 0, len(samples))
	var missing []int
	for _, sample := range samples {
		if files[sample.index] == "" {
			missing = append(missing, sample.index)
		} else {
			available = append(available, sample)
		}
	}
	publish, err := os.MkdirTemp(cache, "publish-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(publish)
	fmt.Fprintln(out, "Extracting frames")
	if err = saveVisualSamples(ctx, publish, id, info, files, archiveFile(dir, ".lrc"), available); err != nil {
		return err
	}
	stage := filepath.Join(publish, "visuals")
	if len(missing) > 0 {
		report, err := json.MarshalIndent(map[string]any{"live_id": id, "sample_count": len(samples), "missing_segments": missing}, "", "  ")
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(stage, "missing-samples.json"), report, 0600); err != nil {
			return err
		}
		fmt.Fprintf(out, "Missing samples: %d/%d %v\n", len(missing), len(samples), missing)
	}
	if err = os.Rename(stage, dest); err != nil {
		return err
	}
	fmt.Fprintln(out, "Visuals:", dest)
	return os.RemoveAll(cache)
}

// Pocketgo v0.0.18 builds its own transport. Use one client for the full
// operation so an explicit proxy also covers metadata, with no direct fallback.
func visualInfo(ctx context.Context, client *http.Client, id string) (liveInfo, error) {
	token, pa, err := pocketCredentials()
	if err != nil {
		return liveInfo{}, err
	}
	body, _ := json.Marshal(map[string]string{"liveId": id})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://pocketapi.48.cn/live/api/v1/live/getLiveOne", bytes.NewReader(body))
	if err != nil {
		return liveInfo{}, err
	}
	setPocketHeaders(req, token, pa)
	resp, err := client.Do(req)
	if err != nil {
		return liveInfo{}, fmt.Errorf("metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return liveInfo{}, fmt.Errorf("metadata HTTP status %d", resp.StatusCode)
	}
	var result pocket.Resp[pocket.LiveInfoContent]
	if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return liveInfo{}, err
	}
	if !result.Success {
		return liveInfo{}, fmt.Errorf("API code %d: %s", result.Status, result.Message)
	}
	v := result.Content
	if v.LiveId != id {
		return liveInfo{}, fmt.Errorf("unexpected live ID %q", v.LiveId)
	}
	ms, err := strconv.ParseInt(v.Ctime, 10, 64)
	if err != nil {
		return liveInfo{}, err
	}
	u, err := url.Parse(v.PlayStreamPath)
	if err != nil || !strings.HasSuffix(u.Path, ".m3u8") {
		return liveInfo{}, errLiveNotReady
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, v.PlayStreamPath, nil)
	if err != nil {
		return liveInfo{}, err
	}
	resp, err = client.Do(req)
	if err != nil {
		return liveInfo{}, fmt.Errorf("playlist: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return liveInfo{}, fmt.Errorf("playlist HTTP status %d", resp.StatusCode)
	}
	p, err := parsePlaylist(resp.Body, v.PlayStreamPath)
	if err != nil {
		return liveInfo{}, err
	}
	if len(p.segments) == 0 {
		return liveInfo{}, fmt.Errorf("empty playlist")
	}
	return liveInfo{playlistData: *p, ownerID: v.User.UserId, title: v.Title, userName: v.User.UserName, startTime: time.UnixMilli(ms)}, nil
}

// A byte range can end inside an I-frame. Trim at a later video PES start,
// or request the whole segment when we cannot prove a complete first PES.
func videoPrefix(b []byte) []byte {
	first, last := -1, -1
	for i := 0; i+188 <= len(b); i += 188 {
		packet := b[i : i+188]
		if packet[0] != 0x47 {
			return nil
		}
		if packet[1]&0x40 == 0 || packet[3]&0x10 == 0 {
			continue
		}
		off := 4
		if packet[3]&0x20 != 0 {
			off += int(packet[4]) + 1
		}
		if off+4 > 188 || packet[off] != 0 || packet[off+1] != 0 || packet[off+2] != 1 || packet[off+3]&0xf0 != 0xe0 {
			continue
		}
		pid := int(packet[1]&31)*256 + int(packet[2])
		if first < 0 {
			first = pid
		} else if pid == first {
			last = i
		}
	}
	if last < 0 {
		return nil
	}
	return b[:last]
}

func visualSegment(ctx context.Context, c *http.Client, cache string, i int, raw string, s segmentTime, prefix int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(fmt.Sprint(req.URL.Path, s)))
	cachePath := func(limit int64) string {
		return filepath.Join(cache, fmt.Sprintf("%06d-%d-%x.ts", i, limit, hash[:10]))
	}
	// A full segment also satisfies subsequent ranged requests after a restart.
	for _, limit := range []int64{0, prefix} {
		path := cachePath(limit)
		if st, e := os.Lstat(path); e == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return path, nil
		}
	}
	path := cachePath(prefix)
	if prefix > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", prefix-1))
	}
	resp, err := c.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return "", fmt.Errorf("request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && !(resp.StatusCode == 206 && prefix > 0 && strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 0-")) {
		return "", segmentHTTPError{resp.StatusCode, resp.Header.Get("Retry-After")}
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		return "", fmt.Errorf("unexpected HTML from segment server")
	}
	var reader io.Reader = resp.Body
	if prefix > 0 {
		b, err := io.ReadAll(io.LimitReader(resp.Body, prefix))
		if err != nil {
			return "", fmt.Errorf("read prefix: %w", err)
		}
		if int64(len(b)) == prefix || resp.StatusCode == 206 {
			if trimmed := videoPrefix(b); len(trimmed) > 0 {
				b = trimmed
			} else if resp.StatusCode == 200 {
				// The server ignored Range. Keep reading its current response.
				reader = io.MultiReader(bytes.NewReader(b), resp.Body)
				path = cachePath(0)
			} else {
				resp.Body.Close()
				return visualSegment(ctx, c, cache, i, raw, s, 0)
			}
		}
		if path != cachePath(0) {
			reader = bytes.NewReader(b)
		}
	}
	f, err := os.CreateTemp(cache, filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, reader)
	closeErr := f.Close()
	if err != nil {
		return "", fmt.Errorf("copy segment: %w", err)
	}
	if closeErr != nil {
		return "", closeErr
	}
	if n == 0 {
		return "", fmt.Errorf("empty segment")
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

type segmentHTTPError struct {
	status     int
	retryAfter string
}

func (e segmentHTTPError) Error() string {
	return fmt.Sprintf("HTTP status %d (Retry-After %q)", e.status, e.retryAfter)
}

func transientSegmentError(err error) bool {
	var status segmentHTTPError
	if errors.As(err, &status) {
		return status.retryAfter == "" && (status.status == 502 || status.status == 504)
	}
	var network net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		(errors.As(err, &network) && network.Timeout())
}

// Keep the concurrency slot across attempts. Cancellation or a refusal from
// any sibling cancels the group, including all pending retry timers.
func fetchVisualSample(ctx context.Context, opts visualOptions, index int, fetch func(context.Context) error) error {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		local, cancel := context.WithTimeout(ctx, opts.timeout)
		err := fetch(local)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !transientSegmentError(err) || attempt > opts.retries {
			return fmt.Errorf("segment %d attempt %d: %w", index, attempt, err)
		}
		fmt.Fprintf(os.Stderr, "segment %d attempt %d: %v, retrying on the same route\n", index, attempt, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}
