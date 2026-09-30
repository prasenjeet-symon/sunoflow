package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/getsentry/sentry-go"

	"github.com/sunoflow/cleanup-gateway/internal/backend"
)

// withMockSentry enables the Sentry gate and binds a capturing transport, so a
// test can assert exactly which failures a handler chose to report. Nothing
// leaves the process: the transport is the SDK's in-memory mock.
func withMockSentry(t *testing.T) *sentry.MockTransport {
	t.Helper()
	t.Setenv("SENTRY_ENABLED", "1")
	t.Setenv("SENTRY_DSN", "https://public@example.invalid/1")
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{
		Dsn:       "https://public@example.invalid/1",
		Transport: tr,
	}); err != nil {
		t.Fatalf("init sentry: %v", err)
	}
	t.Cleanup(func() { sentry.CurrentHub().BindClient(nil) })
	return tr
}

// The classification rule is the whole point of the change: a deadline, an
// abort and a safety block are outcomes the user experienced and are counted in
// PostHog, so they must not become Sentry noise that buries the real failures.
func TestExpectedProviderOutcomesAreNotReported(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"deadline", context.DeadlineExceeded},
		{"client abort", context.Canceled},
		{"safety block", backend.ErrSafetyBlock},
		{"network down", &url.Error{Op: "Post", Err: errors.New("dial tcp: connection refused")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := withMockSentry(t)
			fb := &fakeBackend{err: tc.err}
			ts, _, key := newTestServer(t, fb)

			postCleanup(t, ts.URL, key, map[string]string{"text": "hello"})

			if n := len(tr.Events()); n != 0 {
				t.Fatalf("reported %d event(s) for an expected outcome; want 0", n)
			}
		})
	}
}

// A provider failure that is not one of the expected outcomes is a defect with
// a stack trace behind it, and is exactly what the Sentry half of the
// observability split is for.
func TestUnexpectedProviderFailureIsReported(t *testing.T) {
	tr := withMockSentry(t)
	fb := &fakeBackend{err: errors.New("gemini returned 500: internal")}
	ts, _, key := newTestServer(t, fb)

	// With context present, runCleanup takes its retry path and still ends on
	// the error, which is the site that reports.
	postCleanup(t, ts.URL, key, map[string]string{"text": "hello", "context": "already typed"})

	events := tr.Events()
	if len(events) != 1 {
		t.Fatalf("got %d event(s); want 1", len(events))
	}
	if got := events[0].Tags["component"]; got != "cleanup" {
		t.Errorf("component tag = %q; want %q", got, "cleanup")
	}
	if got := events[0].Tags["operation"]; got != "cleanup_backend" {
		t.Errorf("operation tag = %q; want %q", got, "cleanup_backend")
	}
}

// A 500 the gateway itself failed to serve — here, the store is closed under
// the handler — is reported. This is the class of failure the gateway used to
// be blind to, because only a panic reached Sentry.
func TestServerSideFailureIsReported(t *testing.T) {
	tr := withMockSentry(t)
	fb := &fakeBackend{}
	ts, st, _ := newTestServer(t, fb)

	// Closing the store makes any query fail, which is a genuine outage.
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/keys", nil)
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("admin list: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500", resp.StatusCode)
	}

	events := tr.Events()
	if len(events) != 1 {
		t.Fatalf("got %d event(s); want 1", len(events))
	}
	if got := events[0].Tags["component"]; got != "admin" {
		t.Errorf("component tag = %q; want %q", got, "admin")
	}
}

// A reported event must name the account it happened to. The authenticating
// middleware runs inside the mux, so identity has to be read off the request
// context at capture time — a wrapper outside the mux sees nothing.
//
// The failure chosen is a provider error, which surfaces only after auth has
// succeeded, so an identity is genuinely in scope.
func TestReportedFailureCarriesTheAuthenticatedIdentity(t *testing.T) {
	tr := withMockSentry(t)
	fb := &fakeBackend{err: errors.New("gemini returned 500: internal")}
	ts, _, key := newTestServer(t, fb)

	postCleanup(t, ts.URL, key, map[string]string{"text": "hello", "context": "already typed"})

	events := tr.Events()
	if len(events) != 1 {
		t.Fatalf("got %d event(s); want 1", len(events))
	}
	// The test key is a legacy key, so it meters against its own id — which is
	// what the event should name.
	if events[0].User.ID == "" {
		t.Error("reported event carried no user id; the account could not be identified")
	}
}

// A refusal is a product outcome, not a defect: 401 and 429 must never reach
// Sentry even though they are 4xx responses a caller would call a failure.
func TestRefusalsAreNotReported(t *testing.T) {
	tr := withMockSentry(t)
	fb := &fakeBackend{}
	ts, _, key := newTestServer(t, fb)

	// A key the store does not know.
	postCleanup(t, ts.URL, "not-a-real-key", map[string]string{"text": "hi"})
	// A malformed body on a valid key.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/cleanup", bytes.NewReader([]byte("{")))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("malformed cleanup: %v", err)
	}
	resp.Body.Close()

	if n := len(tr.Events()); n != 0 {
		t.Fatalf("reported %d event(s) for refusals; want 0", n)
	}
}

func postCleanup(t *testing.T, base, key string, body map[string]string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, base+"/cleanup", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	resp.Body.Close()
}
