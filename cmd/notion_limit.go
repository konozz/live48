package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type notionHTTPError struct {
	status                               int
	code, message, requestID, retryAfter string
}

func (e notionHTTPError) Error() string {
	text := fmt.Sprintf("Notion HTTP %d", e.status)
	if e.code != "" {
		text += " " + e.code
	}
	if e.message != "" {
		text += ": " + e.message
	}
	if e.requestID != "" {
		text += " request_id=" + e.requestID
	}
	if e.retryAfter != "" {
		text += " Retry-After=" + e.retryAfter
	}
	return text
}

var notionSensitive = regexp.MustCompile(`(?i)https?://\S+|(?:ntn_|secret_|bearer\s+|(?:token|password|signature)\s*[:=]\s*)\S+`)
var notionLimitText = regexp.MustCompile(`(?i)quota|rate[ _-]?limit|too many requests|(?:usage|workspace|daily|monthly|ai|credit|transcription|meeting[ _-]?notes?)[ _-]+limit|(?:out of|insufficient|exhausted)[ _-]+(?:ai[ _-]+)?credits|credits[ _-]+exhausted|^limit_exceeded\b`)

func serviceLimited(err error) bool {
	var e notionHTTPError
	return errors.As(err, &e) && (e.status == http.StatusTooManyRequests || e.retryAfter != "" || notionLimitText.MatchString(e.code+" "+e.message))
}

// Only retain the service's diagnostic fields. Never log a request, raw body,
// file URL or an echoed integration credential.
func (c *notionClient) responseError(resp *http.Response) error {
	retry := resp.Header.Get("Retry-After")
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && retry == "" {
		return nil
	}
	var body struct {
		Code      string
		Message   string
		RequestID string `json:"request_id"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(raw, &body) != nil && len(raw) <= 4096 && !strings.ContainsAny(string(raw), "{<>") {
		body.Message = strings.TrimSpace(string(raw))
	}
	clean := func(s string) string {
		if c.token != "" {
			s = strings.ReplaceAll(s, c.token, "[redacted]")
		}
		return notionSensitive.ReplaceAllString(s, "[redacted]")
	}
	return notionHTTPError{status: resp.StatusCode, code: clean(body.Code), message: clean(body.Message), requestID: clean(body.RequestID), retryAfter: clean(retry)}
}

// This is a service stop shared by all entries, including separate daily
// invocations. Retry-After is a lower bound, never permission to repeat a write.
type notionServiceStop struct {
	Error   string     `json:"error"`
	At      time.Time  `json:"at"`
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

func retryDeadline(value string, now time.Time) *time.Time {
	if d, err := http.ParseTime(value); err == nil {
		return &d
	}
	if n, err := strconv.ParseUint(value, 10, 63); err == nil {
		// Saturate instead of overflowing a large delay into the past.
		d := now.Add(time.Duration(min(n, uint64((1<<63-1)/time.Second))) * time.Second)
		return &d
	}
	return nil
}

func runNotionSession(s *notionState, save func() error, work func() error) error {
	if s.ServiceStop != nil {
		return fmt.Errorf("Notion submissions paused after %s", s.ServiceStop.Error)
	}
	err := work()
	if serviceLimited(err) {
		var e notionHTTPError
		errors.As(err, &e)
		now := time.Now()
		s.ServiceStop = &notionServiceStop{Error: err.Error(), At: now, RetryAt: retryDeadline(e.retryAfter, now)}
		if saveErr := save(); saveErr != nil {
			return errors.Join(err, saveErr)
		}
	}
	return err
}

func withNotionSession(source string, fn func(*notionState, func() error) error) error {
	return withNotionState(source, func(s *notionState, save func() error) error {
		return runNotionSession(s, save, func() error { return fn(s, save) })
	})
}

func init() {
	notionCmd.AddCommand(&cobra.Command{
		Use:   "confirm-limit-cleared",
		Short: "After verifying service recovery and pending writes, clear the local pause without submitting anything",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withNotionState("", func(s *notionState, save func() error) error {
				if s.ServiceStop == nil {
					return nil
				}
				if d := s.ServiceStop.RetryAt; d != nil && time.Now().Before(*d) {
					return fmt.Errorf("wait until %s: %s", d.Format(time.RFC3339), s.ServiceStop.Error)
				}
				s.ServiceStop = nil
				return save()
			})
		},
	})
}
