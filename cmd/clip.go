package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:     "clip <liveid> <start> <end> <output.mp4>",
		Example: "live48 clip 1341186051671920640 1h28m30s 1h29m30s scene.mp4",
		Short:   "Fetch only whole TS segments overlapping a replay interval",
		Args:    cobra.ExactArgs(4),
		RunE: func(cmd *cobra.Command, args []string) error {
			start, err := time.ParseDuration(args[1])
			if err != nil {
				return err
			}
			end, err := time.ParseDuration(args[2])
			if err != nil {
				return err
			}
			if start < 0 || end <= start {
				return fmt.Errorf("require 0 <= start < end")
			}
			out, err := filepath.Abs(args[3])
			if err != nil {
				return err
			}
			if filepath.Ext(out) != ".mp4" {
				return fmt.Errorf("output must end in .mp4")
			}
			if _, err := os.Lstat(out); !os.IsNotExist(err) {
				return fmt.Errorf("output already exists or inaccessible: %s", out)
			}
			info, err := fetchLiveInfo(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return fetchClip(cmd.Context(), cmd.OutOrStdout(), info.playlistData, start.Seconds(), end.Seconds(), out)
		},
	})
}

func fetchClip(ctx context.Context, out io.Writer, p playlistData, start, end float64, path string) error {
	// Refresh the playlist through the live API rather than relying on expired URLs.
	var urls []string
	var from, to float64
	for i, s := range p.segments {
		if s.Start >= end || s.Start+s.Duration <= start {
			continue
		}
		if len(urls) == 0 {
			from = s.Start
		}
		to = s.Start + s.Duration
		urls = append(urls, p.sliceURLs[i])
	}
	if len(urls) == 0 {
		return fmt.Errorf("interval outside replay")
	}
	dir, err := os.MkdirTemp(filepath.Dir(path), ".clip-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	files, err := downloadSegments(ctx, urls, dir, 100, out)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "clip.mp4")
	if err := mergeTSToMP4(ctx, files, tmp); err != nil {
		return err
	}
	if err := os.Link(tmp, path); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saved %.3f–%.3f seconds (%d segments) to %s\n", from, to, len(urls), path)
	return nil
}
