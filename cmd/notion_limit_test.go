package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNotionServiceStop(t *testing.T) {
	enableNotionAI(t)
	old := notionStateFile
	defer func() { notionStateFile = old }()
	for _, tc := range []struct {
		name, path          string
		status              int
		retry, body, detail string
	}{
		{"query", "/data_sources/source/query", 403, "", `{"code":"ai_quota_exhausted","message":"No credits left","request_id":"abc"}`, "Notion HTTP 403 ai_quota_exhausted: No credits left request_id=abc"},
		{"upload", "/file_uploads", 429, "", "", "Notion HTTP 429"},
		{"part", "/file_uploads/upload/send", 503, "123", `{"code":"busy","message":"Try again later"}`, "Notion HTTP 503 busy: Try again later Retry-After=123"},
		{"attachment", "/blocks/page/children", 400, "", `{"code":"validation_error","message":"AI usage limit reached"}`, "AI usage limit reached"},
		{"meeting", "/blocks/meeting_notes", 429, "90", `{"message":"slow down"}`, "Notion HTTP 429: slow down Retry-After=90"},
		{"uncertain", "/blocks/meeting_notes", 503, "Sat, 12 Dec 2099 11:00:00 GMT", "", "Retry-After=Sat, 12 Dec 2099 11:00:00 GMT"},
		{"reuse", "/file_uploads/upload", 404, "10", "", "Retry-After=10"},
		{"poll", "/blocks/note", 200, "30", `{"id":"note"}`, "Retry-After=30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notionStateFile = filepath.Join(t.TempDir(), "queue.json")
			limited := false
			c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
				if limited {
					t.Error("request after limit", r.URL.Path)
					w.WriteHeader(500)
					return
				}
				if r.URL.Path == tc.path {
					limited = true
					if tc.retry != "" {
						w.Header().Set("Retry-After", tc.retry)
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
					return
				}
				switch r.URL.Path {
				case "/file_uploads":
					fmt.Fprint(w, `{"id":"upload"}`)
				case "/file_uploads/upload":
					fmt.Fprint(w, `{"status":"uploaded"}`)
				default:
					t.Error("unexpected route", r.URL.Path)
					w.WriteHeader(500)
				}
			})
			err := withNotionSession("source", func(s *notionState, save func() error) error {
				s.Records = testNotionState().Records
				r := s.Records["123"]
				r.PageID = "page"
				r.AudioPath = "verified"
				r.DurationSeconds = 45000
				s.Records["456"] = &notionRecord{Live: historyLive{ID: "456"}, PageID: "second", MeetingID: "other"}
				switch tc.name {
				case "query":
					r.PageID = ""
					s.Records["456"].PageID = ""
					return syncNotionQueue(context.Background(), io.Discard, c, s, save)
				case "upload", "part":
					r.AudioPath = audioFixture(t, 128)
				case "attachment", "reuse":
					r.UploadID = "upload"
				case "meeting", "uncertain":
					r.AudioBlockID = "audio"
				case "poll":
					r.MeetingID = "note"
				}
				return syncNotionQueue(context.Background(), io.Discard, c, s, save)
			})
			if !serviceLimited(err) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("missing diagnostic %v", err)
			}
			s, loadErr := loadNotionState(notionStateFile, "source")
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			stop := s.ServiceStop
			if stop == nil || stop.Error != err.Error() || len(s.Records) != 2 {
				t.Fatal("pause not persisted")
			}
			if tc.retry != "" && (stop.RetryAt == nil || !stop.RetryAt.After(stop.At)) {
				t.Fatal("lost deadline")
			}
			r := s.Records["123"]
			if tc.name == "meeting" && (r.MeetingStatus != "pending" || r.MeetingUncertain || r.AudioBlockID != "audio") {
				t.Fatal("meeting intent not preserved")
			}
			if tc.name == "uncertain" && !r.MeetingUncertain {
				t.Fatal("ambiguous response must block resubmission")
			}
			if tc.name == "reuse" && r.UploadID != "upload" {
				t.Fatal("discarded upload")
			}
			if tc.name == "attachment" && (r.AudioAttachUncertain || r.UploadID != "upload") {
				t.Fatal("lost attachment state")
			}
			err = withNotionSession("source", func(*notionState, func() error) error { t.Fatal("restarted after limit"); return nil })
			if err == nil || !strings.Contains(err.Error(), tc.detail) {
				t.Fatal("lost error after restart")
			}
			cmd, _, err := notionCmd.Find([]string{"confirm-limit-cleared"})
			if err != nil {
				t.Fatal(err)
			}
			err = cmd.RunE(cmd, nil)
			if (err != nil) != (tc.retry != "") {
				t.Fatalf("incorrect Retry-After enforcement: %v", err)
			}
		})
	}
}

func TestNotionServiceDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		body  string
		limit bool
	}{
		{`{"code":"validation_error","message":"Bad file format"}`, false},
		{`{"code":"validation_error","message":"File size limit exceeded"}`, false},
		{`{"code":"restricted_resource","message":"Not authorized"}`, false},
		{`{"code":"rate_limited","message":"test-only https://example.invalid/path?signature=private"}`, true},
		{`{"message":"Quota exhausted for Bearer private"}`, true},
		{"AI quota exhausted", true},
	} {
		c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403); fmt.Fprint(w, tc.body) })
		err := c.request(context.Background(), "GET", "/check", nil, nil)
		if err == nil || serviceLimited(err) != tc.limit {
			t.Fatal("incorrect limit detection")
		}
		for _, secret := range []string{"test-only", "private", "https://"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatal("sensitive response detail exposed")
			}
		}
	}
	now := time.Now()
	if deadline := retryDeadline("123", now); deadline == nil || deadline.Sub(now) != 123*time.Second {
		t.Fatal("wrong deadline")
	}
}

func TestNotionWatchPausesAcrossPolls(t *testing.T) {
	enableNotionAI(t)
	old := notionStateFile
	defer func() { notionStateFile = old }()
	notionStateFile = filepath.Join(t.TempDir(), "queue.json")
	if err := withNotionState("source", func(s *notionState, save func() error) error {
		s.Records = testNotionState().Records
		return save()
	}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(429)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out := &stopWatchWriter{cancel: cancel}
	if err := runNotionWatch(ctx, out, nil, watchOptions{Interval: time.Millisecond}, c); err != nil {
		t.Fatal(err)
	}
	s, err := loadNotionState(notionStateFile, "source")
	if err != nil || s.ServiceStop == nil || calls != 1 || ctx.Err() != context.Canceled {
		t.Fatal("watch did not pause")
	}
}

type stopWatchWriter struct{ cancel context.CancelFunc }

func (w *stopWatchWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "Notion paused:") {
		time.AfterFunc(15*time.Millisecond, w.cancel)
	}
	return len(p), nil
}
