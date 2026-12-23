package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func audioFixture(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audio.m4a")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path
}
func TestNotionAudioSingleAndMultipart(t *testing.T) {
	for _, size := range []int64{512, 21 * 1024 * 1024} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			sends, completes := 0, 0
			var total int64
			c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/file_uploads":
					fmt.Fprint(w, `{"id":"upload","status":"pending"}`)
				case strings.HasSuffix(r.URL.Path, "/send"):
					sends++
					if err := r.ParseMultipartForm(32 << 20); err != nil {
						t.Error(err)
					}
					defer r.MultipartForm.RemoveAll()
					f, _, err := r.FormFile("file")
					if err != nil {
						t.Error(err)
						return
					}
					n, _ := io.Copy(io.Discard, f)
					f.Close()
					total += n
					if size > 20*1024*1024 && r.FormValue("part_number") != fmt.Sprint(sends) {
						t.Error("wrong part number")
					}
					fmt.Fprint(w, `{"id":"upload","status":"uploaded"}`)
				case strings.HasSuffix(r.URL.Path, "/complete"):
					completes++
					fmt.Fprint(w, `{"id":"upload","status":"uploaded"}`)
				default:
					fmt.Fprint(w, `{"id":"upload","status":"uploaded"}`)
				}
			})
			id, err := c.uploadAudio(context.Background(), audioFixture(t, size))
			if err != nil {
				t.Fatal(err)
			}
			if id != "upload" || total != size {
				t.Fatalf("id=%s bytes=%d", id, total)
			}
			if size == 512 && (sends != 1 || completes != 0) {
				t.Fatal("single part workflow")
			}
			if size > 20*1024*1024 && (sends != 3 || completes != 1) {
				t.Fatal("multipart workflow")
			}
		})
	}
}
func TestNotionMeetingIntentAndReady(t *testing.T) {
	r := testNotionState().Records["123"]
	r.PageID = "page"
	r.AudioPath = audioFixture(t, 10)
	r.UploadID = "upload"
	r.AudioBlockID = "audio-block"
	r.DurationSeconds = 100
	enableNotionAI(t)
	saved := false
	creates := 0
	c := mockNotion(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/file_uploads/upload":
			fmt.Fprint(w, `{"status":"uploaded"}`)
		case "/blocks/page/children":
			fmt.Fprint(w, `{"results":[{"id":"audio-block"}]}`)
		case "/blocks/meeting_notes":
			creates++
			if !saved {
				t.Error("intent not durable")
			}
			fmt.Fprint(w, `{"id":"note"}`)
		case "/blocks/note":
			fmt.Fprint(w, `{"meeting_notes":{"status":"notes_ready"}}`)
		default:
			t.Error(req.URL.Path)
		}
	})
	save := func() error { saved = r.MeetingUncertain; return nil }
	if err := processNotionAudio(context.Background(), c, r, save); err != nil {
		t.Fatal(err)
	}
	if r.MeetingID != "note" || r.MeetingUncertain {
		t.Fatal("note ID not saved")
	}
	if err := processNotionAudio(context.Background(), c, r, save); err != nil {
		t.Fatal(err)
	}
	if creates != 1 || r.MeetingStatus != "notes_ready" {
		t.Fatal("not ready")
	}
}
func TestNotionMeetingUncertainNeverRetries(t *testing.T) {
	s := testNotionState()
	r := s.Records["123"]
	r.PageID = "page"
	r.AudioPath = audioFixture(t, 10)
	r.UploadID = "upload"
	r.AudioBlockID = "audio-block"
	r.DurationSeconds = 100
	enableNotionAI(t)
	creates := 0
	c := mockNotion(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/blocks/meeting_notes" {
			creates++
			w.WriteHeader(503)
		} else {
			fmt.Fprint(w, `{"status":"uploaded"}`)
		}
	})
	for i := 0; i < 2; i++ {
		r.AudioNextAttempt = time.Time{}
		if err := syncNotionAudio(context.Background(), io.Discard, c, s, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if creates != 1 || !r.MeetingUncertain {
		t.Fatal("uncertain note retried")
	}
}
func TestNotionCompletedAudioRequiresMarker(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LIVE48_OUTPUT_DIR", "")
	dir := filepath.Join(os.Getenv("HOME"), "Downloads", "person-261107-1200-123")
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, filepath.Base(dir)+".m4a")
	os.WriteFile(path, []byte("audio"), 0600)
	if got, err := completedNotionAudio("123"); err != nil || got != "" {
		t.Fatal("legacy/incomplete file accepted")
	}
	os.WriteFile(path+".complete", []byte("123\n"), 0600)
	if got, err := completedNotionAudio("123"); err != nil || got != path {
		t.Fatalf("got %q error %v", got, err)
	}
}

func TestNotionExpiredUploadRecreatesUpload(t *testing.T) {
	r := testNotionState().Records["123"]
	r.PageID = "page"
	r.AudioPath = audioFixture(t, 10)
	r.UploadID = "expired"
	r.DurationSeconds = 100
	enableNotionAI(t)
	uploads := 0
	c := mockNotion(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/file_uploads/expired":
			w.WriteHeader(404)
		case "/file_uploads":
			uploads++
			fmt.Fprint(w, `{"id":"fresh"}`)
		case "/file_uploads/fresh/send":
			fmt.Fprint(w, `{"status":"uploaded"}`)
		case "/file_uploads/fresh":
			fmt.Fprint(w, `{"status":"uploaded"}`)
		case "/blocks/page/children":
			fmt.Fprint(w, `{"results":[{"id":"audio-block"}]}`)
		case "/blocks/meeting_notes":
			fmt.Fprint(w, `{"id":"meeting"}`)
		default:
			t.Error(req.URL.Path)
		}
	})
	if err := processNotionAudio(context.Background(), c, r, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if uploads != 1 || r.UploadID != "fresh" || r.MeetingID != "meeting" {
		t.Fatal("expired upload not recovered")
	}
}

func enableNotionAI(t *testing.T) {
	old := notionAudio
	notionAudio = true
	t.Cleanup(func() { notionAudio = old })
}

func TestNotionAudioOptions(t *testing.T) {
	t.Setenv("LIVE48_NOTION_AI_HOURS", "0")
	enableNotionAI(t)
	if validateNotionAudioOptions() == nil {
		t.Fatal("legacy environment enabled AI")
	}
	t.Setenv("LIVE48_NOTION_AI_HOURS", "")
	oldUpload, oldHours := notionUploadOnly, legacyAIHours
	flag := rootCmd.PersistentFlags().Lookup("notion-ai-hours")
	oldChanged := flag.Changed
	defer func() { notionUploadOnly, legacyAIHours, flag.Changed = oldUpload, oldHours, oldChanged }()
	if err := validateNotionAudioOptions(); err != nil {
		t.Fatal(err)
	}
	notionUploadOnly = true
	if validateNotionAudioOptions() == nil {
		t.Fatal("overlapping AI and upload-only accepted")
	}
	notionUploadOnly = false
	flag.Changed = true
	legacyAIHours = 0
	if validateNotionAudioOptions() == nil {
		t.Fatal("explicit zero enabled AI")
	}
	legacyAIHours = 99
	if err := validateNotionAudioOptions(); err != nil {
		t.Fatal(err)
	}
}

func TestNotionLegacyPendingNoDurationGate(t *testing.T) {
	enableNotionAI(t)
	s := testNotionState()
	r := s.Records["123"]
	r.PageID, r.AudioPath, r.AudioBlockID = "page", "verified", "audio"
	r.DurationSeconds = 50 * 3600
	r.MeetingStatus = "waiting_for_local_budget"
	previous := notionAIReservation{LiveID: "prev", At: time.Now(), Seconds: 20 * 3600}
	s.AIReservations = []notionAIReservation{previous}
	c := mockNotion(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/blocks/meeting_notes" {
			t.Error(req.URL.Path)
		}
		fmt.Fprint(w, `{"id":"note"}`)
	})
	if err := syncNotionAudio(context.Background(), io.Discard, c, s, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if r.MeetingID != "note" || len(s.AIReservations) != 1 || s.AIReservations[0] != previous {
		t.Fatal("blocked or rewrote legacy state")
	}
}

func TestNotionUploadOnlyDoesNotStartAI(t *testing.T) {
	old := notionAudio
	notionAudio = false
	defer func() { notionAudio = old }()
	r := testNotionState().Records["123"]
	r.PageID = "page"
	r.AudioPath = audioFixture(t, 10)
	r.UploadID = "upload"
	attachments := 0
	c := mockNotion(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/file_uploads/upload":
			fmt.Fprint(w, `{"status":"uploaded"}`)
		case "/blocks/page/children":
			attachments++
			fmt.Fprint(w, `{"results":[{"id":"audio-block"}]}`)
		default:
			t.Error("unexpected request: " + req.URL.Path)
		}
	})
	if err := processNotionAudio(context.Background(), c, r, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if r.AudioBlockID != "audio-block" || attachments != 1 || r.MeetingID != "" {
		t.Fatal("wrong upload-only state")
	}
	if err := processNotionAudio(context.Background(), c, r, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if attachments != 1 {
		t.Fatal("duplicate audio attachment")
	}
}

func TestNotionDefiniteRejectionAndUncertainWrites(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 429, 408, 409, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			enableNotionAI(t)
			s := testNotionState()
			r := s.Records["123"]
			r.PageID = "page"
			r.AudioPath = "not-read"
			r.AudioBlockID = "audio-block"
			r.DurationSeconds = 100
			var savedUncertain bool
			c := mockNotion(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/blocks/meeting_notes" {
					t.Error(req.URL.Path)
				}
				w.WriteHeader(status)
			})
			save := func() error { savedUncertain = r.MeetingUncertain; return nil }
			err := runNotionSession(s, save, func() error { return processNotionAudio(context.Background(), c, r, save) })
			if err == nil {
				t.Fatal("missing HTTP error")
			}
			definite := status == 400 || status == 401 || status == 403 || status == 404 || status == 429
			if r.MeetingUncertain == definite || savedUncertain != r.MeetingUncertain {
				t.Fatal("wrong persisted uncertainty state")
			}

		})
	}
}

func TestNotionMeetingLanguagePayload(t *testing.T) {
	old := notionLanguage
	defer func() { notionLanguage = old }()
	r := testNotionState().Records["123"]
	r.AudioBlockID = "audio-block"
	for _, language := range []string{"zh-CN", "en", "auto", ""} {
		notionLanguage = language
		body := notionMeetingRequest(r)
		got, present := body["language"]
		if language == "" || language == "auto" {
			if present {
				t.Fatalf("auto language sent: %v", got)
			}
		} else if !present || got != language {
			t.Fatalf("language=%v want=%s", got, language)
		}
		if _, exists := body["parent"]; exists {
			t.Fatal("block-source request must not include parent")
		}
	}
}
