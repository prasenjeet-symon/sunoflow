package server

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/sunoflow/cleanup-gateway/internal/backend"
	"github.com/sunoflow/cleanup-gateway/internal/observability"
)

// reportErr files an unexpected server-side failure with Sentry, alongside the
// structured log line this writes. It is deliberately separate from
// s.Analytics (PostHog): that records what the user experienced, this records
// what broke technically — the split docs/OBSERVABILITY_DECISION.md draws, and
// the reason a 429, a 401, or a safety block never reaches here.
//
// It is for 5xx the gateway itself failed to serve: a store that would not
// write, a Firestore lookup that fell over, an invariant violation in its own
// wiring. component and operation are stable, non-sensitive tags so Sentry can
// group by subsystem rather than by path; the err is sent as the exception.
func (s *Server) reportErr(r *http.Request, err error, component, operation string) {
	if err == nil {
		return
	}
	s.Logger.Error("unexpected failure",
		"component", component,
		"operation", operation,
		"path", r.URL.Path,
		"err", err.Error())
	observability.Capture(r.Context(), err, component, operation)
}

// reportProviderErr files an upstream provider failure with Sentry. Only the
// failures that are ours to investigate are sent; the expected, user-facing
// outcomes are filtered by isExpectedProviderErr and stay in PostHog alone.
//
// It does not log: the calling handler has already written its own Warn with
// the operation it was attempting, so a second line here would only repeat it.
// It takes a bare context rather than the request because some of these
// failures surface below the handler (cleanup's fallback), where no request is
// in scope.
func (s *Server) reportProviderErr(ctx context.Context, err error, component, operation string) {
	if err == nil || isExpectedProviderErr(err) {
		return
	}
	observability.Capture(ctx, err, component, operation)
}

// isExpectedProviderErr reports whether a provider error is an outcome the user
// experienced rather than a defect we should investigate.
//
// Filtered out, all of them PostHog outcomes per docs/OBSERVABILITY_DECISION.md:
// a cancelled context is the client giving up; a deadline is the model taking
// longer than the request was allowed; a safety block is the provider declining
// this specific prompt; and a transport failure is network unavailability.
//
// What is left is reported, and it is the part that can be our own bug: a
// provider answering 4xx or 5xx (a request we built wrong, a key that lapsed),
// a body that will not decode, a reply outside the protocol we expect. Those
// are "serious integration failures" and "unexpected decoding failures", and
// they are invisible today — every one of them is soft-failed to raw text.
func isExpectedProviderErr(err error) bool {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, backend.ErrSafetyBlock) {
		return true
	}
	// Any transport-level failure. net.Error covers url.Error and the OpError
	// beneath it, so this catches DNS, refused connections and read timeouts
	// while leaving a provider's HTTP response — a plain error — reported.
	var netErr net.Error
	return errors.As(err, &netErr)
}
