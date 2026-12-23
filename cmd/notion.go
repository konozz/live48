package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// Notion progress deliberately does not share the recording high-water mark.
// An uncertain create is reconciled by ID but never blindly repeated.
type notionRecord struct {
	Live                 historyLive `json:"live"`
	Owner                string      `json:"owner"`
	PageID               string      `json:"page_id,omitempty"`
	Uncertain            bool        `json:"uncertain,omitempty"`
	Attempts             int         `json:"attempts,omitempty"`
	NextAttempt          time.Time   `json:"next_attempt,omitempty"`
	AudioBlockID         string      `json:"audio_block_id,omitempty"`
	AudioAttachUncertain bool        `json:"audio_attach_uncertain,omitempty"`
	DurationSeconds      float64     `json:"duration_seconds,omitempty"`
	AudioPath            string      `json:"audio_path,omitempty"`
	UploadID             string      `json:"upload_id,omitempty"`
	MeetingID            string      `json:"meeting_id,omitempty"`
	MeetingUncertain     bool        `json:"meeting_uncertain,omitempty"`
	MeetingStatus        string      `json:"meeting_status,omitempty"`
	AudioNextAttempt     time.Time   `json:"audio_next_attempt,omitempty"`
	MeetingLanguage      string      `json:"meeting_language,omitempty"`
}
type notionState struct {
	ServiceStop *notionServiceStop `json:"service_stop,omitempty"`
	// Read and preserve historical accounting without using it to schedule work.
	AIReservations []notionAIReservation    `json:"ai_reservations,omitempty"`
	DataSource     string                   `json:"data_source"`
	Owners         watchCache               `json:"owners"`
	Records        map[string]*notionRecord `json:"records"`
}
type notionClient struct {
	token, source, base string
	http                *http.Client
}

var watchNotion bool
var notionAudio bool
var notionUploadOnly bool
var legacyAIHours float64
var notionLanguage string
var notionStateFile string
var notionCmd = &cobra.Command{Use: "notion", Short: "Manage the durable Notion synchronization queue"}
var notionSyncCmd = &cobra.Command{Use: "sync", Short: "Retry queued entries and reconcile uncertain creates (without downloading)", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
	if err := validateNotionAudioOptions(); err != nil {
		return err
	}
	c, err := newNotionClient()
	if err != nil {
		return err
	}
	return withNotionSession(c.source, func(s *notionState, save func() error) error {
		return syncNotionQueue(cmd.Context(), cmd.OutOrStdout(), c, s, save)
	})
}}
var notionStatusCmd = &cobra.Command{Use: "status", Short: "Show queued, completed, and uncertain entries without contacting Notion", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
	path, err := notionQueuePath()
	if err != nil {
		return err
	}
	s, err := loadNotionState(path, os.Getenv("NOTION_DATA_SOURCE_ID"))
	if err != nil {
		return err
	}
	return func() error {
		if stop := s.ServiceStop; stop != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "Notion paused at %s: %s\n", stop.At.Format(time.RFC3339), stop.Error)
		}
		keys := notionKeys(s)
		for _, key := range keys {
			r := s.Records[key]
			status := "pending"
			if r.PageID != "" {
				status = "synced"
			} else if r.Uncertain {
				status = "uncertain (query-only reconciliation)"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s owner=%s %s page=%s\n", key, r.Owner, status, r.PageID)
			if r.MeetingID != "" || r.MeetingUncertain || r.AudioBlockID != "" || r.AudioAttachUncertain || r.MeetingStatus != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "  audio_block=%s audio_uncertain=%t meeting=%s status=%s uncertain=%t\n", r.AudioBlockID, r.AudioAttachUncertain, r.MeetingID, r.MeetingStatus, r.MeetingUncertain)
			}
		}
		return nil
	}()
}}

func init() {
	rootCmd.AddCommand(notionCmd)
	language := strings.TrimSpace(os.Getenv("NOTION_LANGUAGE"))
	if language == "" {
		language = "zh-CN"
	}
	rootCmd.PersistentFlags().StringVar(&notionLanguage, "notion-language", language, "AI transcription language (default zh-CN; auto omits the language hint; overrides NOTION_LANGUAGE)")
	rootCmd.PersistentFlags().Float64Var(&legacyAIHours, "notion-ai-hours", 0, "legacy option")
	_ = rootCmd.PersistentFlags().MarkDeprecated("notion-ai-hours", "positive values no longer cap AI duration; use --upload-only to defer AI")
	notionCmd.PersistentFlags().BoolVar(&notionUploadOnly, "upload-only", false, "attach completed audio without starting AI transcription or summaries")
	watchCmd.Flags().BoolVar(&notionUploadOnly, "notion-upload-only", false, "attach completed audio without AI (requires --notion)")
	notionCmd.PersistentFlags().BoolVar(&notionAudio, "audio", false, "upload completed audio and generate AI Meeting Notes (requires Notion AI access)")
	watchCmd.Flags().BoolVar(&notionAudio, "notion-audio", false, "upload completed audio and generate AI Meeting Notes (requires --notion)")
	notionCmd.AddCommand(notionSyncCmd, notionStatusCmd)
	rootCmd.PersistentFlags().StringVar(&notionStateFile, "notion-state", "", "Notion queue path (default: ~/.cache/live48-notion.json)")
	watchCmd.Flags().BoolVar(&watchNotion, "notion", false, "also discover and queue Notion entries independently of downloads")
}
func validateNotionAudioOptions() error {
	if notionAudio && notionUploadOnly {
		return fmt.Errorf("choose audio with AI or upload-only, not both")
	}
	if hours, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("LIVE48_NOTION_AI_HOURS")), 64); notionAudio && err == nil && hours == 0 {
		return fmt.Errorf("explicit LIVE48_NOTION_AI_HOURS=0 disables AI; use upload-only or remove the legacy setting")
	}
	if rootCmd.PersistentFlags().Changed("notion-ai-hours") {
		if math.IsNaN(legacyAIHours) || math.IsInf(legacyAIHours, 0) || legacyAIHours < 0 {
			return fmt.Errorf("invalid legacy --notion-ai-hours value")
		}
		if notionAudio && legacyAIHours == 0 {
			return fmt.Errorf("explicit --notion-ai-hours=0 disables AI; use upload-only to defer AI")
		}
	}
	return nil
}
func newNotionClient() (*notionClient, error) {
	token, source := os.Getenv("NOTION_TOKEN"), os.Getenv("NOTION_DATA_SOURCE_ID")
	if token == "" {
		token = os.Getenv("NOTION_LIVE48_TOKEN")
	}
	if token == "" || source == "" {
		return nil, fmt.Errorf("NOTION_TOKEN (or NOTION_LIVE48_TOKEN) and NOTION_DATA_SOURCE_ID must both be set")
	}
	if strings.ContainsAny(source, "/?#") {
		return nil, fmt.Errorf("NOTION_DATA_SOURCE_ID must be a data source ID, not a URL")
	}
	return &notionClient{token: token, source: source, base: "https://api.notion.com/v1", http: &http.Client{Timeout: 30 * time.Second,
		// Inspect Retry-After on the original response. Never replay a POST on redirect.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}
func withNotionState(source string, fn func(*notionState, func() error) error) error {
	path, err := notionQueuePath()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("Notion queue is already in use: %w", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	s, err := loadNotionState(path, source)
	if err != nil {
		return err
	}

	save := func() error {
		data, err := json.MarshalIndent(s, "", "  ")
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(filepath.Dir(path), ".live48-notion-*")
		if err != nil {
			return err
		}
		name := f.Name()
		defer os.Remove(name)
		if _, err = f.Write(append(data, '\n')); err != nil {
			f.Close()
			return err
		}
		if err = f.Sync(); err != nil {
			f.Close()
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
		if err = os.Rename(name, path); err != nil {
			return err
		}
		dir, err := os.Open(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer dir.Close()
		return dir.Sync()
	}
	return fn(s, save)
}
func notionKeys(s *notionState) []string {
	keys := make([]string, 0, len(s.Records))
	for k := range s.Records {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
func enqueueNotion(s *notionState, owner string, lives []historyLive, initial int) error {
	first := !watchCacheHasOwner(s.Owners, owner)
	if first && initial == 0 {
		latest, _, err := latestHistoryLiveID(lives)
		if err != nil {
			return err
		}
		s.Owners[owner] = latest
		return nil
	}
	candidates, err := watchCandidates(lives, s.Owners[owner], first, initial)
	if err != nil {
		return err
	}
	for _, live := range candidates {
		if _, ok := s.Records[live.ID]; !ok {
			s.Records[live.ID] = &notionRecord{Live: live.historyLive, Owner: owner}
		}
		s.Owners[owner] = live.numericID
	}
	return nil
}
func syncNotionQueue(ctx context.Context, out io.Writer, c *notionClient, s *notionState, save func() error) error {
	if err := syncNotion(ctx, out, c, s, save); err != nil {
		return err
	}
	if notionAudio || notionUploadOnly {
		return syncNotionAudio(ctx, out, c, s, save)
	}
	return nil
}

func runNotionWatch(ctx context.Context, out io.Writer, owners []string, opts watchOptions, c *notionClient) error {
	return withNotionState(c.source, func(s *notionState, save func() error) error {
		if s.ServiceStop != nil {
			fmt.Fprintf(out, "Notion paused: %s\n", s.ServiceStop.Error)
		}
		for {
			for _, owner := range owners {
				lives, err := fetchHistoryLives(ctx, owner)
				if err != nil {
					if ctx.Err() != nil {
						return nil
					}
					fmt.Fprintf(out, "Notion discovery owner %s failed: %v\n", owner, err)
					continue
				}
				if err = enqueueNotion(s, owner, lives, opts.Initial); err != nil {
					return err
				}
				if err = save(); err != nil {
					return err
				}
			}
			if s.ServiceStop == nil {
				err := runNotionSession(s, save, func() error {
					return syncNotionQueue(ctx, out, c, s, save)
				})
				if err != nil {
					if s.ServiceStop == nil || !serviceLimited(err) {
						if ctx.Err() != nil {
							return nil
						}
						return err
					}
					fmt.Fprintf(out, "Notion paused: %v\n", err)
				}
			}

			timer := time.NewTimer(opts.Interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	})
}

func (c *notionClient) request(ctx context.Context, method, path string, body any, result any) error {
	var requestBody io.Reader
	if body != nil {
		if method == http.MethodGet || method == http.MethodHead {
			return fmt.Errorf("Notion GET/HEAD requests must not include a body")
		}
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		requestBody = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, requestBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Notion-Version", "2026-03-11")
	if requestBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Notion request failed")
	}
	defer resp.Body.Close()
	if err = c.responseError(resp); err != nil {
		return err
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(result); err != nil {
		return fmt.Errorf("invalid Notion response")
	}
	return nil
}
func (c *notionClient) find(ctx context.Context, id string) (string, error) {
	var response struct {
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
	}
	err := c.request(ctx, "POST", "/data_sources/"+c.source+"/query", map[string]any{"filter": map[string]any{"property": "Live ID", "rich_text": map[string]string{"equals": id}}, "page_size": 2}, &response)
	if err != nil {
		return "", err
	}
	if len(response.Results) > 1 {
		return "", fmt.Errorf("multiple Notion pages already have Live ID %s; resolve manually", id)
	}
	if len(response.Results) == 1 {
		return response.Results[0].ID, nil
	}
	return "", nil
}
func notionProperties(live historyLive) map[string]any {
	rich := func(s string) []any {
		return []any{map[string]any{"type": "text", "text": map[string]string{"content": s}}}
	}
	title := live.Title
	if title == "" {
		title = "Live " + live.ID
	}
	runes := []rune(title)
	if len(runes) > 2000 {
		title = string(runes[:2000])
	}
	p := map[string]any{"Live ID": map[string]any{"rich_text": rich(live.ID)}, "标题": map[string]any{"title": rich(title)}, "类型": map[string]any{"select": map[string]string{"name": "直播"}}}
	// Match the existing options without implicitly adding new select options.
	for _, name := range []string{"唐果", "王睿琦", "林舒晴", "朱怡欣"} {
		if live.Nickname == name || strings.HasSuffix(live.Nickname, "-"+name) {
			p["人物"] = map[string]any{"select": map[string]string{"name": name}}
			break
		}
	}
	if !live.Time.IsZero() {
		p["日期"] = map[string]any{"date": map[string]string{"start": live.Time.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")}}
	}
	return p
}
func syncNotion(ctx context.Context, out io.Writer, c *notionClient, s *notionState, save func() error) error {
	for _, id := range notionKeys(s) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r := s.Records[id]
		if r.PageID != "" || time.Now().Before(r.NextAttempt) {
			continue
		}
		page, err := c.find(ctx, id)
		if err == nil && page != "" {
			r.PageID = page
			r.Uncertain = false
			r.NextAttempt = time.Time{}
			if err = save(); err != nil {
				return err
			}
			fmt.Fprintf(out, "Notion live %s synced: %s\n", id, page)
			continue
		}
		if err == nil && !r.Uncertain {
			// Persist intent BEFORE the external write. A crash or timeout is query-only on retry.
			r.Uncertain = true
			if err = save(); err != nil {
				return err
			}
			var response struct {
				ID string `json:"id"`
			}
			err = c.request(ctx, "POST", "/pages", map[string]any{"parent": map[string]string{"type": "data_source_id", "data_source_id": c.source}, "properties": notionProperties(r.Live)}, &response)
			if err == nil && response.ID != "" {
				r.PageID = response.ID
				r.Uncertain = false
			} else {
				if notionCreateDefinitelyRejected(err) {
					r.Uncertain = false
				}
				if err == nil {
					err = fmt.Errorf("Notion create response omitted page ID")
				}
			}
		}
		if serviceLimited(err) {
			return fmt.Errorf("live %s: %w", id, err)
		}
		r.Attempts++
		delay := time.Minute * time.Duration(1<<min(r.Attempts-1, 6))
		r.NextAttempt = time.Now().Add(delay)
		if errSave := save(); errSave != nil {
			return errSave
		}
		if r.PageID != "" {
			fmt.Fprintf(out, "Notion live %s created: %s\n", id, r.PageID)
		} else if err != nil {
			fmt.Fprintf(out, "Notion live %s pending: %v\n", id, err)
		} else {
			fmt.Fprintf(out, "Notion live %s has an uncertain create; reconciliation will query only (inspect Notion before manual recovery)\n", id)
		}
	}
	return nil
}

func loadNotionState(path, source string) (*notionState, error) {
	s := &notionState{DataSource: source, Owners: watchCache{}, Records: map[string]*notionRecord{}}
	data, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(data, s); err != nil {
			return nil, fmt.Errorf("decode Notion queue: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.Owners == nil || s.Records == nil {
		return nil, fmt.Errorf("invalid Notion queue")
	}
	for id, r := range s.Records {
		if r == nil || id == "" || r.Live.ID != id {
			return nil, fmt.Errorf("invalid Notion queue record")
		}
	}

	if source != "" && s.DataSource != source {
		return nil, fmt.Errorf("Notion queue belongs to another data source; use a separate --notion-state file")
	}
	return s, nil
}

func notionQueuePath() (string, error) {
	path := notionStateFile
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, ".cache", "live48-notion.json")
	}
	return path, nil
}
