package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const notionPartSize int64 = 10 * 1024 * 1024

// Only audio finalized by this version of get is eligible. In-progress files and
// legacy files without completion markers are deliberately never uploaded.
func completedNotionAudio(id string) (string, error) {
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return "", fmt.Errorf("invalid live ID")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	paths, err := filepath.Glob(filepath.Join(home, "Downloads", "*-"+id, "*-"+id+".m4a.complete"))
	if err != nil {
		return "", err
	}
	var found string
	for _, marker := range paths {
		data, err := os.ReadFile(marker)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(string(data)) != id {
			continue
		}
		path := strings.TrimSuffix(marker, ".complete")
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("multiple completed audio files for live %s", id)
		}
		found = path
	}
	return found, nil
}
func (c *notionClient) sendPart(ctx context.Context, id string, file *os.File, size int64, part int, multi bool) error {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	if multi {
		if err := form.WriteField("part_number", strconv.Itoa(part)); err != nil {
			return err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": filepath.Base(file.Name())}))
	header.Set("Content-Type", "audio/mp4")
	field, err := form.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err = io.CopyN(field, file, size); err != nil {
		return err
	}
	if err = form.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.base+"/file_uploads/"+id+"/send", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Notion-Version", "2026-03-11")
	req.Header.Set("Content-Type", form.FormDataContentType())
	// Audio transfers have a separate bounded timeout from small JSON requests.
	client := *c.http
	client.Timeout = 5 * time.Minute
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Notion audio transfer failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return notionHTTPError{resp.StatusCode}
	}
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<20))
	return err
}
func (c *notionClient) uploadAudio(ctx context.Context, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()
	if size <= 0 || size > 5*1024*1024*1024 {
		return "", fmt.Errorf("audio must be between 1 byte and 5 GiB; workspace limits may be lower")
	}
	multi := size > 20*1024*1024
	parts := (size + notionPartSize - 1) / notionPartSize
	body := map[string]any{"mode": "single_part", "filename": filepath.Base(path), "content_type": "audio/mp4"}
	if multi {
		body["mode"] = "multi_part"
		body["number_of_parts"] = parts
	}
	var result struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err = c.request(ctx, "POST", "/file_uploads", body, &result); err != nil {
		return "", err
	}
	if result.ID == "" {
		return "", fmt.Errorf("Notion upload response omitted ID")
	}
	id := result.ID
	if multi {
		for part := 1; int64(part) <= parts; part++ {
			chunk := min(notionPartSize, size-int64(part-1)*notionPartSize)
			if err = c.sendPart(ctx, id, file, chunk, part, true); err != nil {
				return "", err
			}
		}
		if err = c.request(ctx, "POST", "/file_uploads/"+id+"/complete", map[string]any{}, &result); err != nil {
			return "", err
		}
	} else {
		if err = c.sendPart(ctx, id, file, size, 1, false); err != nil {
			return "", err
		}
	}
	// On an uncertain transfer failure a later attempt starts a new unattached
	// upload. Orphans expire; no page or meeting can be duplicated by this step.
	for i := 0; i < 12; i++ {
		if err = c.request(ctx, "GET", "/file_uploads/"+id, nil, &result); err != nil {
			return "", err
		}
		if result.Status == "uploaded" {
			return id, nil
		}
		if result.Status != "pending" {
			return "", fmt.Errorf("Notion upload status: %s", result.Status)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return "", fmt.Errorf("Notion upload did not finish in time")
}
func syncNotionAudio(ctx context.Context, out io.Writer, c *notionClient, s *notionState, save func() error) error {
	for _, id := range notionKeys(s) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r := s.Records[id]
		if r.PageID == "" || r.MeetingStatus == "notes_ready" || r.MeetingStatus == "transcription_failed" || time.Now().Before(r.AudioNextAttempt) {
			continue
		}
		if r.MeetingUncertain {
			continue
		} // Never repeat the non-idempotent AI trigger.
		err := processNotionAudio(ctx, c, r, s, save)
		r.AudioNextAttempt = time.Now().Add(time.Minute)
		if errSave := save(); errSave != nil {
			return errSave
		}
		if err != nil {
			fmt.Fprintf(out, "Notion audio live %s pending: %v\n", id, err)
		} else if r.MeetingID != "" {
			fmt.Fprintf(out, "Notion audio live %s: %s (%s)\n", id, r.MeetingStatus, r.MeetingID)
		}
	}
	return nil
}
func processNotionAudio(ctx context.Context, c *notionClient, r *notionRecord, s *notionState, save func() error) error {
	if r.MeetingID != "" {
		var block struct {
			MeetingNotes struct {
				Status string `json:"status"`
			} `json:"meeting_notes"`
		}
		if err := c.request(ctx, "GET", "/blocks/"+r.MeetingID, nil, &block); err != nil {
			return err
		}
		r.MeetingStatus = block.MeetingNotes.Status
		return nil
	}
	if r.AudioPath == "" {
		path, err := completedNotionAudio(r.Live.ID)
		if err != nil {
			return err
		}
		if path == "" {
			return nil
		}
		r.AudioPath = path
		if err = save(); err != nil {
			return err
		}
	}
	if r.AudioAttachUncertain {
		return fmt.Errorf("audio attachment outcome is uncertain; inspect the page before manual recovery")
	}
	if r.AudioBlockID == "" {
		if r.UploadID != "" {
			var upload struct {
				Status string `json:"status"`
			}
			err := c.request(ctx, "GET", "/file_uploads/"+r.UploadID, nil, &upload)
			if err != nil {
				var he notionHTTPError
				if !errors.As(err, &he) || he.status != 404 {
					return err
				}
			}
			if err != nil || upload.Status != "uploaded" {
				r.UploadID = ""
				if err = save(); err != nil {
					return err
				}
			}
		}
		if r.UploadID == "" {
			id, err := c.uploadAudio(ctx, r.AudioPath)
			if err != nil {
				return err
			}
			r.UploadID = id
			if err = save(); err != nil {
				return err
			}
		}
		r.AudioAttachUncertain = true
		if err := save(); err != nil {
			return err
		}
		var response struct {
			Results []struct {
				ID string `json:"id"`
			} `json:"results"`
		}
		err := c.request(ctx, "PATCH", "/blocks/"+r.PageID+"/children", map[string]any{"children": []any{map[string]any{"object": "block", "type": "audio", "audio": map[string]any{"type": "file_upload", "file_upload": map[string]string{"id": r.UploadID}}}}}, &response)
		if err != nil {
			var he notionHTTPError
			if errors.As(err, &he) && he.status >= 400 && he.status < 500 && he.status != 408 {
				r.AudioAttachUncertain = false
				if he.status == 404 {
					r.UploadID = ""
				}
			}
			return err
		}
		if len(response.Results) != 1 || response.Results[0].ID == "" {
			return fmt.Errorf("audio attachment response omitted block ID")
		}
		r.AudioBlockID = response.Results[0].ID
		r.AudioAttachUncertain = false
		r.MeetingStatus = "audio_attached"
		if err = save(); err != nil {
			return err
		}
	}
	if !notionAudio {
		return nil
	}
	if r.DurationSeconds == 0 {
		duration, err := notionAudioDuration(ctx, r.AudioPath)
		if err != nil {
			return err
		}
		r.DurationSeconds = duration
		if err = save(); err != nil {
			return err
		}
	}
	if !reserveNotionAI(s, r.Live.ID, r.DurationSeconds, time.Now()) {
		r.MeetingStatus = "waiting_for_local_budget"
		return nil
	}

	reservationIndex := len(s.AIReservations) - 1
	r.MeetingUncertain = true
	r.MeetingStatus = "create_uncertain"
	r.MeetingLanguage = strings.TrimSpace(notionLanguage)
	if r.MeetingLanguage == "" {
		r.MeetingLanguage = "auto"
	}
	if err := save(); err != nil {
		return err
	}
	var note struct {
		ID string `json:"id"`
	}
	err := c.request(ctx, "POST", "/blocks/meeting_notes", notionMeetingRequest(r), &note)
	if err != nil {
		// Explicit validation/auth/rate-limit rejection did not create a note.
		if notionCreateDefinitelyRejected(err) {
			// Only undo this request's reservation. Keep prior and uncertain usage.
			s.AIReservations = append(s.AIReservations[:reservationIndex], s.AIReservations[reservationIndex+1:]...)
			r.MeetingUncertain = false
			r.MeetingStatus = "pending"
			if saveErr := save(); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	if note.ID == "" {
		return fmt.Errorf("meeting response omitted ID; inspect Notion before manual recovery")
	}
	r.MeetingID = note.ID
	r.MeetingUncertain = false
	r.MeetingStatus = "transcription_not_started"
	return save()
}

var confirmAudioComplete bool
var notionRegisterAudioCmd = &cobra.Command{Use: "register-audio <liveid> <audio.m4a>", Short: "Register an existing complete recording for a queued live (does not upload)", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
	if !confirmAudioComplete {
		return fmt.Errorf("inspect the recording first, then pass --confirm-complete to confirm it is complete")
	}
	if _, err := strconv.ParseInt(args[0], 10, 64); err != nil {
		return fmt.Errorf("invalid live ID")
	}
	path, err := filepath.Abs(args[1])
	if err != nil {
		return err
	}
	if strings.ToLower(filepath.Ext(path)) != ".m4a" {
		return fmt.Errorf("audio must be an .m4a file")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("audio must be a non-empty regular file")
	}
	return withNotionState(os.Getenv("NOTION_DATA_SOURCE_ID"), func(s *notionState, save func() error) error {
		r, ok := s.Records[args[0]]
		if !ok {
			return fmt.Errorf("live ID is not in the Notion queue")
		}
		if r.MeetingID != "" || r.MeetingUncertain || r.AudioBlockID != "" || r.AudioAttachUncertain {
			return fmt.Errorf("a meeting already exists or has an uncertain creation; inspect Notion before recovery")
		}
		r.AudioPath = path
		r.UploadID = ""
		r.AudioNextAttempt = time.Time{}
		if err := save(); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Registered completed audio for live %s; use notion sync --audio or watch --notion --notion-audio to upload\n", args[0])
		return nil
	})
}}

func init() {
	notionCmd.AddCommand(notionRegisterAudioCmd)
	notionRegisterAudioCmd.Flags().BoolVar(&confirmAudioComplete, "confirm-complete", false, "confirm this is the complete recording, not a partial or test file")
}

type notionAIReservation struct {
	LiveID  string    `json:"live_id"`
	At      time.Time `json:"at"`
	Seconds float64   `json:"seconds"`
}

func reserveNotionAI(s *notionState, id string, seconds float64, now time.Time) bool {
	if math.IsNaN(notionAIHours) || math.IsInf(notionAIHours, 0) || notionAIHours <= 0 || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return false
	}
	var recent []notionAIReservation
	var used float64
	for _, r := range s.AIReservations {
		if now.Sub(r.At) < 24*time.Hour {
			recent = append(recent, r)
			used += r.Seconds
		}
	}
	s.AIReservations = recent
	if used+seconds > notionAIHours*3600 {
		return false
	}
	s.AIReservations = append(s.AIReservations, notionAIReservation{LiveID: id, At: now, Seconds: seconds})
	return true
}
func notionAudioDuration(ctx context.Context, path string) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return 0, fmt.Errorf("cannot measure audio duration with ffprobe; AI remains deferred")
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	if err != nil || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, fmt.Errorf("invalid audio duration; AI remains deferred")
	}
	return seconds, nil
}

// These documented Notion responses reject the request before creation. Other
// statuses (including timeouts, conflicts, and server errors) remain uncertain.
func notionCreateDefinitelyRejected(err error) bool {
	var response notionHTTPError
	if !errors.As(err, &response) {
		return false
	}
	switch response.status {
	case 400, 401, 403, 404, 429:
		return true
	}
	return false
}

func notionMeetingRequest(r *notionRecord) map[string]any {
	body := map[string]any{"source": map[string]string{"type": "block", "block_id": r.AudioBlockID}, "title": r.Live.Title, "options": map[string]bool{"kickoff_summary": true}}
	language := strings.TrimSpace(notionLanguage)
	if language != "" && !strings.EqualFold(language, "auto") {
		body["language"] = language
	}
	return body
}
