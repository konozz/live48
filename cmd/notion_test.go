package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mockNotion(t *testing.T, handler http.HandlerFunc) *notionClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &notionClient{token: "test-only", source: "source", base: server.URL, http: server.Client()}
}
func testNotionState() *notionState {
	return &notionState{DataSource: "source", Owners: watchCache{}, Records: map[string]*notionRecord{"123": {Live: historyLive{ID: "123", Title: "Hello", Nickname: "GNZ48-朱怡欣", Time: time.Date(2026, 11, 7, 20, 0, 0, 0, time.UTC)}, Owner: "owner"}}}
}
func TestNotionProperties(t *testing.T) {
	p := notionProperties(testNotionState().Records["123"].Live)
	data, _ := json.Marshal(p)
	for _, want := range []string{`"Live ID"`, `"content":"123"`, `"name":"朱怡欣"`, `"start":"2026-11-08"`, `"name":"直播"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %s in %s", want, data)
		}
	}
	p = notionProperties(historyLive{ID: "124", Nickname: "Unknown"})
	if _, ok := p["人物"]; ok {
		t.Fatal("unknown nickname must not create an option")
	}
}
func TestNotionExistingPageNeverCreates(t *testing.T) {
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pages") {
			t.Error("unexpected create")
		}
		fmt.Fprint(w, `{"results":[{"id":"existing"}]}`)
	})
	s := testNotionState()
	if err := syncNotion(context.Background(), io.Discard, c, s, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if s.Records["123"].PageID != "existing" {
		t.Fatal("not reconciled")
	}
}
func TestNotionCreateIntentSavedBeforeWrite(t *testing.T) {
	s := testNotionState()
	savedIntent := false
	creates := 0
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-only" || r.Header.Get("Notion-Version") != "2026-03-11" {
			t.Error("missing headers")
		}
		if r.URL.Path == "/pages" {
			creates++
			if !savedIntent {
				t.Error("intent not persisted")
			}
			var b map[string]any
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `{"id":"created"}`)
		} else {
			fmt.Fprint(w, `{"results":[]}`)
		}
	})
	save := func() error { savedIntent = s.Records["123"].Uncertain; return nil }
	if err := syncNotion(context.Background(), io.Discard, c, s, save); err != nil {
		t.Fatal(err)
	}
	if err := syncNotion(context.Background(), io.Discard, c, s, save); err != nil {
		t.Fatal(err)
	}
	if creates != 1 || s.Records["123"].PageID != "created" || s.Records["123"].Uncertain {
		t.Fatalf("creates=%d record=%+v", creates, s.Records["123"])
	}
}
func TestNotionUncertainCreateReconcilesWithoutRetry(t *testing.T) {
	creates := 0
	found := false
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pages" {
			creates++
			w.WriteHeader(503)
			return
		}
		if found {
			fmt.Fprint(w, `{"results":[{"id":"actually-created"}]}`)
		} else {
			fmt.Fprint(w, `{"results":[]}`)
		}
	})
	s := testNotionState()
	save := func() error { return nil }
	for i := 0; i < 2; i++ {
		s.Records["123"].NextAttempt = time.Time{}
		if err := syncNotion(context.Background(), io.Discard, c, s, save); err != nil {
			t.Fatal(err)
		}
	}
	if creates != 1 || !s.Records["123"].Uncertain {
		t.Fatalf("unsafe retry: %d", creates)
	}
	found = true
	s.Records["123"].NextAttempt = time.Time{}
	if err := syncNotion(context.Background(), io.Discard, c, s, save); err != nil {
		t.Fatal(err)
	}
	if s.Records["123"].PageID != "actually-created" || s.Records["123"].Uncertain {
		t.Fatal("not reconciled")
	}
}
func TestNotionRateLimitRetryAndQueryFailure(t *testing.T) {
	creates := 0
	failQuery := true
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pages" {
			creates++
			w.WriteHeader(429)
		} else if failQuery {
			w.WriteHeader(403)
		} else {
			fmt.Fprint(w, `{"results":[]}`)
		}
	})
	s := testNotionState()
	save := func() error { return nil }
	_ = syncNotion(context.Background(), io.Discard, c, s, save)
	if creates != 0 {
		t.Fatal("created after failed query")
	}
	failQuery = false
	s.Records["123"].NextAttempt = time.Time{}
	_ = syncNotion(context.Background(), io.Discard, c, s, save)
	if creates != 1 || s.Records["123"].Uncertain {
		t.Fatal("429 should be retryable")
	}
	_ = syncNotion(context.Background(), io.Discard, c, s, save)
	if creates != 1 {
		t.Fatal("backoff ignored")
	}
	s.Records["123"].NextAttempt = time.Time{}
	_ = syncNotion(context.Background(), io.Discard, c, s, save)
	if creates != 2 {
		t.Fatal("not retried")
	}
}
func TestNotionIntentPersistenceFailurePreventsCreate(t *testing.T) {
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pages" {
			t.Error("create after save failure")
		}
		fmt.Fprint(w, `{"results":[]}`)
	})
	err := syncNotion(context.Background(), io.Discard, c, testNotionState(), func() error { return errors.New("disk full") })
	if err == nil {
		t.Fatal("missing error")
	}
}
func TestNotionQueueDurabilityIsolationAndLock(t *testing.T) {
	old := notionStateFile
	notionStateFile = filepath.Join(t.TempDir(), "queue.json")
	defer func() { notionStateFile = old }()
	err := withNotionState("source", func(s *notionState, save func() error) error {
		if err := withNotionState("source", func(*notionState, func() error) error { return nil }); err == nil {
			t.Fatal("second writer accepted")
		}
		s.Records = testNotionState().Records
		s.Records["123"].Uncertain = true
		return save()
	})
	if err != nil {
		t.Fatal(err)
	}
	err = withNotionState("source", func(s *notionState, save func() error) error {
		if !s.Records["123"].Uncertain {
			t.Fatal("intent lost")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := withNotionState("different", func(*notionState, func() error) error { return nil }); err == nil {
		t.Fatal("wrong database accepted")
	}
	info, _ := os.Stat(notionStateFile)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("permissions %v", info.Mode())
	}
}
func TestNotionDiscoveryIndependentAndInitialZero(t *testing.T) {
	s := testNotionState()
	s.Records = map[string]*notionRecord{}
	lives := []historyLive{{ID: "105"}, {ID: "103"}, {ID: "101"}}
	if err := enqueueNotion(s, "owner", lives, 2); err != nil {
		t.Fatal(err)
	}
	if len(s.Records) != 2 || s.Owners["owner"] != 105 {
		t.Fatal("wrong discovery")
	}
	if err := enqueueNotion(s, "owner", lives, 2); err != nil {
		t.Fatal(err)
	}
	if len(s.Records) != 2 {
		t.Fatal("duplicates")
	}
	if err := enqueueNotion(s, "other", lives, 0); err != nil {
		t.Fatal(err)
	}
	if len(s.Records) != 2 || s.Owners["other"] != 105 {
		t.Fatal("initial zero backfilled")
	}
}
func TestNotionTestModeRejected(t *testing.T) {
	if err := runWatch(context.Background(), io.Discard, []string{"owner"}, watchOptions{Notion: true, TestMode: true}); err == nil {
		t.Fatal("unsafe test mode")
	}
}

func TestNotionDuplicateRemoteIDsDoNotCreate(t *testing.T) {
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pages" {
			t.Error("created duplicate")
		}
		fmt.Fprint(w, `{"results":[{"id":"one"},{"id":"two"}]}`)
	})
	s := testNotionState()
	if err := syncNotion(context.Background(), io.Discard, c, s, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if s.Records["123"].PageID != "" || s.Records["123"].Uncertain {
		t.Fatal("duplicate incorrectly resolved")
	}
}
func TestNotionStatusCanReadWhileWriterHoldsLock(t *testing.T) {
	old := notionStateFile
	notionStateFile = filepath.Join(t.TempDir(), "queue.json")
	defer func() { notionStateFile = old }()
	err := withNotionState("source", func(s *notionState, save func() error) error {
		s.Records = testNotionState().Records
		if err := save(); err != nil {
			return err
		}
		snapshot, err := loadNotionState(notionStateFile, "source")
		if err != nil {
			return err
		}
		if snapshot.Records["123"] == nil {
			t.Fatal("snapshot missing")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNotionRequestBodySemantics(t *testing.T) {
	for _, tc := range []struct {
		name, method, wantBody, wantType string
		body                             any
	}{
		{name: "get", method: http.MethodGet},
		{name: "post_without_body", method: http.MethodPost},
		{name: "post_json", method: http.MethodPost, body: map[string]string{"key": "value"}, wantBody: `{"key":"value"}`, wantType: "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if string(data) != tc.wantBody {
					t.Errorf("body=%q want=%q", data, tc.wantBody)
				}
				if got := r.Header.Get("Content-Type"); got != tc.wantType {
					t.Errorf("content type=%q", got)
				}
				if tc.wantBody == "" && r.ContentLength != 0 {
					t.Errorf("unexpected content length %d", r.ContentLength)
				}
				fmt.Fprint(w, `{}`)
			})
			var result map[string]any
			if err := c.request(context.Background(), tc.method, "/check", tc.body, &result); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestNotionGETRejectsUnexpectedBody(t *testing.T) {
	c := mockNotion(t, func(w http.ResponseWriter, r *http.Request) { t.Error("invalid GET reached server") })
	var result any
	if err := c.request(context.Background(), http.MethodGet, "/check", map[string]string{"unexpected": "value"}, &result); err == nil {
		t.Fatal("body-bearing GET accepted")
	}
}
func TestNotionTokenCompatibility(t *testing.T) {
	t.Setenv("NOTION_DATA_SOURCE_ID", "source")
	t.Setenv("NOTION_TOKEN", "")
	t.Setenv("NOTION_LIVE48_TOKEN", "fallback-test-token")
	c, err := newNotionClient()
	if err != nil || c.token != "fallback-test-token" {
		t.Fatal("fallback not used")
	}
	t.Setenv("NOTION_TOKEN", "primary-test-token")
	c, err = newNotionClient()
	if err != nil || c.token != "primary-test-token" {
		t.Fatal("primary not preferred")
	}
	t.Setenv("NOTION_TOKEN", "")
	t.Setenv("NOTION_LIVE48_TOKEN", "")
	if _, err = newNotionClient(); err == nil {
		t.Fatal("missing tokens accepted")
	}
}
