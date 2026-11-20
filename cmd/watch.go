package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

var (
	watchInterval time.Duration
	watchInitial  int
	watchTestMode bool
	watchVideo    bool
)

type watchCache map[string]int64

type watchLive struct {
	historyLive
	numericID int64
}

var watchCmd = &cobra.Command{
	Use:   "watch [--interval 10s] [--initial 3] [--test] [--video] <ownerid>[,<ownerid>...]",
	Short: "Watch owners for new lives and download them",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateNotionAudioOptions(); err != nil {
			return err
		}
		if (notionAudio || notionUploadOnly) && !watchNotion {
			return fmt.Errorf("--notion-audio requires --notion")
		}
		if watchInterval <= 0 {
			return fmt.Errorf("--interval must be positive")
		}
		if watchInitial < 0 {
			return fmt.Errorf("--initial must be non-negative")
		}

		owners, err := parseWatchOwners(args[0])
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		return runWatch(ctx, cmd.OutOrStdout(), owners, watchOptions{
			Interval: watchInterval,
			Initial:  watchInitial,
			TestMode: watchTestMode,
			Video:    watchVideo,
			Notion:   watchNotion,
		})
	},
}

type watchOptions struct {
	Interval time.Duration
	Initial  int
	TestMode bool
	Video    bool
	Notion   bool
}

func init() {
	rootCmd.AddCommand(watchCmd)
	watchCmd.Flags().DurationVar(&watchInterval, "interval", 10*time.Second, "poll interval")
	watchCmd.Flags().IntVar(&watchInitial, "initial", 3, "number of recent lives to check on first run for each owner")
	watchCmd.Flags().BoolVar(&watchTestMode, "test", false, "test mode: download only the first 10 ts segments and add -test to output names")
	watchCmd.Flags().BoolVar(&watchVideo, "video", false, "keep current video workflow: merge ts segments into mp4 and extract audio from it")
}

func parseWatchOwners(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	owners := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		owner := strings.TrimSpace(part)
		if owner == "" {
			continue
		}
		if seen[owner] {
			continue
		}
		seen[owner] = true
		owners = append(owners, owner)
	}
	if len(owners) == 0 {
		return nil, fmt.Errorf("at least one owner id is required")
	}
	return owners, nil
}

type lockedWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

func runWatch(ctx context.Context, out io.Writer, owners []string, opts watchOptions) error {
	if opts.Notion {
		if opts.TestMode {
			return fmt.Errorf("--notion cannot be combined with --test; use mock tests for Notion")
		}
		client, err := newNotionClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		out = &lockedWriter{out: out}
		results := make(chan error, 2)
		captureOpts := opts
		captureOpts.Notion = false
		go func() { results <- runWatch(ctx, out, owners, captureOpts) }()
		go func() { results <- runNotionWatch(ctx, out, owners, opts, client) }()
		err = <-results
		cancel()
		other := <-results
		if err != nil {
			return err
		}
		return other
	}

	cachePath, err := watchCachePath()
	if err != nil {
		return err
	}
	cache, err := loadWatchCache(cachePath)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "Watching %s every %s\n", strings.Join(owners, ","), opts.Interval)
	fmt.Fprintf(out, "Cache: %s\n", cachePath)

	for {
		if err := pollWatchOwners(ctx, out, owners, opts, cache, cachePath); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			fmt.Fprintf(out, "Poll failed: %v\n", err)
		}

		timer := time.NewTimer(opts.Interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func pollWatchOwners(ctx context.Context, out io.Writer, owners []string, opts watchOptions, cache watchCache, cachePath string) error {
	for _, owner := range owners {
		if err := pollWatchOwner(ctx, out, owner, opts, cache, cachePath); err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			fmt.Fprintf(out, "Owner %s failed: %v\n", owner, err)
		}
	}
	return nil
}

func pollWatchOwner(ctx context.Context, out io.Writer, owner string, opts watchOptions, cache watchCache, cachePath string) error {
	lives, err := fetchHistoryLives(ctx, owner)
	if err != nil {
		return err
	}

	firstRun := !watchCacheHasOwner(cache, owner)
	if firstRun && opts.Initial == 0 {
		latest, ok, err := latestHistoryLiveID(lives)
		if err != nil {
			return err
		}
		if ok {
			fmt.Fprintf(out, "Owner %s initialized at live %d\n", owner, latest)
			return updateWatchCache(cache, cachePath, owner, latest)
		}
		return nil
	}

	candidates, err := watchCandidates(lives, cache[owner], firstRun, opts.Initial)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}

	for _, live := range candidates {
		fmt.Fprintf(out, "Checking owner %s live %d %s\n", owner, live.numericID, live.Title)

		info, err := fetchLiveInfo(ctx, live.ID)
		if errors.Is(err, errLiveNotReady) {
			fmt.Fprintf(out, "Live %d is not ready yet\n", live.numericID)
			return nil
		}
		if err != nil {
			return err
		}

		audioPath, err := liveAudioPath(info, live.ID, opts.TestMode)
		if err != nil {
			return err
		}
		if fileExists(audioPath) {
			fmt.Fprintf(out, "Audio already exists for live %d: %s\n", live.numericID, audioPath)
			if err := updateWatchCache(cache, cachePath, owner, live.numericID); err != nil {
				return err
			}
			continue
		}

		fmt.Fprintf(out, "Downloading live %d\n", live.numericID)
		if err := runGet(ctx, out, live.ID, downloadOptions{
			Concurrency: getConcurrency,
			TestMode:    opts.TestMode,
			Video:       opts.Video,
		}); err != nil {
			if errors.Is(err, errLiveNotReady) {
				fmt.Fprintf(out, "Live %d is not ready yet\n", live.numericID)
				return nil
			}
			return err
		}
		if err := updateWatchCache(cache, cachePath, owner, live.numericID); err != nil {
			return err
		}
	}
	return nil
}

func watchCandidates(lives []historyLive, latest int64, firstRun bool, initial int) ([]watchLive, error) {
	if firstRun && initial < len(lives) {
		lives = lives[:initial]
	}

	candidates := make([]watchLive, 0, len(lives))
	for _, live := range lives {
		numericID, err := strconv.ParseInt(live.ID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse liveid %q: %w", live.ID, err)
		}
		if numericID <= latest {
			continue
		}
		candidates = append(candidates, watchLive{
			historyLive: live,
			numericID:   numericID,
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].numericID < candidates[j].numericID
	})
	return candidates, nil
}

func latestHistoryLiveID(lives []historyLive) (int64, bool, error) {
	var latest int64
	var ok bool
	for _, live := range lives {
		numericID, err := strconv.ParseInt(live.ID, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("parse liveid %q: %w", live.ID, err)
		}
		if !ok || numericID > latest {
			latest = numericID
			ok = true
		}
	}
	return latest, ok, nil
}

func watchCacheHasOwner(cache watchCache, owner string) bool {
	_, ok := cache[owner]
	return ok
}

func updateWatchCache(cache watchCache, cachePath string, owner string, liveID int64) error {
	if liveID <= cache[owner] {
		return nil
	}
	cache[owner] = liveID
	return saveWatchCache(cachePath, cache)
}

func watchCachePath() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".cache", "live48.json"), nil
}

func loadWatchCache(path string) (watchCache, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(watchCache), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read watch cache: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return make(watchCache), nil
	}

	cache := make(watchCache)
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, fmt.Errorf("decode watch cache: %w", err)
	}
	return cache, nil
}

func saveWatchCache(path string, cache watchCache) error {
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return fmt.Errorf("encode watch cache: %w", err)
	}
	data = append(data, '\n')

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create watch cache directory: %w", err)
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return fmt.Errorf("write watch cache: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename watch cache: %w", err)
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
