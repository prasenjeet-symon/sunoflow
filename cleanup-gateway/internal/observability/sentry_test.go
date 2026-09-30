package observability

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getsentry/sentry-go"
)

// const testDSN is a syntactically valid DSN that is never dialed: every test
// installs a MockTransport, so nothing leaves the process.
const testDSN = "https://public@example.invalid/1"

// withMockSentry enables the gate and binds a capturing transport to the
// process hub with the options Init uses, so every test here runs against
// what a real deployment gets.
func withMockSentry(t *testing.T) *sentry.MockTransport {
	t.Helper()
	t.Setenv("SENTRY_ENABLED", "1")
	t.Setenv("SENTRY_DSN", testDSN)
	tr := &sentry.MockTransport{}
	opts := clientOptions()
	opts.Transport = tr
	if err := sentry.Init(opts); err != nil {
		t.Fatalf("init sentry: %v", err)
	}
	t.Cleanup(func() { sentry.CurrentHub().BindClient(nil) })
	return tr
}

// failCleanup is the order a failing /cleanup takes behind Middleware: the
// handler reads the request body, then reports.
var failCleanup = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	Capture(r.Context(), errors.New("gemini returned 500: internal"), "cleanup", "cleanup_backend")
	w.WriteHeader(http.StatusOK)
})

const cleanupBody = `{"text":"my card number is four two four two","screen":"Inbox - Bank statement"}`

// A request's body must never reach Sentry. Middleware's request scope buffers
// any body of 10KB or less and attaches it to every event reported inside that
// request, whatever SendDefaultPII says — for this gateway, the user's
// transcript, the text around their cursor and their screen.
func TestReportedEventsCarryNoRequestBody(t *testing.T) {
	tr := withMockSentry(t)

	req := httptest.NewRequest(http.MethodPost, "/cleanup", strings.NewReader(cleanupBody))
	Middleware(failCleanup).ServeHTTP(httptest.NewRecorder(), req)

	events := tr.Events()
	if len(events) != 1 {
		t.Fatalf("got %d event(s); want 1", len(events))
	}
	if events[0].Request == nil {
		t.Fatal("event carried no request; the middleware's request scope was not used")
	}
	if got := events[0].Request.Data; got != "" {
		t.Errorf("event carried the request body: %q", got)
	}
}

// A trace is built from the same request scope, body included, and Sentry sends
// it through a separate hook from errors.
func TestTracesCarryNoRequestBody(t *testing.T) {
	t.Setenv("SENTRY_TRACES_ENABLED", "1")
	t.Setenv("SENTRY_TRACES_SAMPLE_RATE", "1")
	tr := withMockSentry(t)

	req := httptest.NewRequest(http.MethodPost, "/cleanup", strings.NewReader(cleanupBody))
	Middleware(failCleanup).ServeHTTP(httptest.NewRecorder(), req)

	var sawTrace bool
	for _, ev := range tr.Events() {
		kind := "error"
		if ev.Type == "transaction" {
			kind, sawTrace = "transaction", true
		}
		if ev.Request != nil && ev.Request.Data != "" {
			t.Errorf("%s event carried the request body: %q", kind, ev.Request.Data)
		}
	}
	if !sawTrace {
		t.Fatal("no transaction was sent; tracing did not engage")
	}
}

// The gate is what makes a gateway with no DSN inert. The client is bound here
// on purpose: with both env vars unset, Capture must still send nothing.
func TestCaptureIsInertWhenSentryIsNotEnabled(t *testing.T) {
	tr := &sentry.MockTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: testDSN, Transport: tr}); err != nil {
		t.Fatalf("init sentry: %v", err)
	}
	t.Cleanup(func() { sentry.CurrentHub().BindClient(nil) })

	Capture(context.Background(), errors.New("boom"), "store", "write")

	if n := len(tr.Events()); n != 0 {
		t.Fatalf("Capture sent %d event(s) with SENTRY_ENABLED/SENTRY_DSN unset; want 0", n)
	}
}

func TestCaptureIsANoOpForANilError(t *testing.T) {
	tr := withMockSentry(t)

	Capture(context.Background(), nil, "store", "write")

	if n := len(tr.Events()); n != 0 {
		t.Fatalf("Capture sent %d event(s) for a nil error; want 0", n)
	}
}

func TestCaptureTagsTheComponentAndOperation(t *testing.T) {
	tr := withMockSentry(t)

	Capture(context.Background(), errors.New("disk on fire"), "store", "write")

	events := tr.Events()
	if len(events) != 1 {
		t.Fatalf("got %d event(s); want 1", len(events))
	}
	ev := events[0]
	if got := ev.Tags["component"]; got != "store" {
		t.Errorf("component tag = %q; want %q", got, "store")
	}
	if got := ev.Tags["operation"]; got != "write" {
		t.Errorf("operation tag = %q; want %q", got, "write")
	}
	if len(ev.Exception) == 0 || ev.Exception[0].Value != "disk on fire" {
		t.Errorf("exception did not carry the error: %+v", ev.Exception)
	}
}

// A failure inside a request must keep the identity Middleware attached, which
// only happens if Capture reports on the request-scoped hub rather than the
// process one. This is what lets a Sentry issue say which account was affected.
func TestCaptureUsesTheRequestScopedHub(t *testing.T) {
	tr := withMockSentry(t)

	hub := sentry.NewHub(sentry.CurrentHub().Client(), sentry.NewScope())
	hub.Scope().SetUser(sentry.User{ID: "acct-42"})
	ctx := sentry.SetHubOnContext(context.Background(), hub)

	Capture(ctx, errors.New("boom"), "ratelimit", "usage_lookup")

	events := tr.Events()
	if len(events) != 1 {
		t.Fatalf("got %d event(s); want 1", len(events))
	}
	if got := events[0].User.ID; got != "acct-42" {
		t.Errorf("event user = %q; want %q — the request hub was not used", got, "acct-42")
	}
}
