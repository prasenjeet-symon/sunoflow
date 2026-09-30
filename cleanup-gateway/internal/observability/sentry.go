// Package observability owns opt-in engineering telemetry for the gateway.
// Product events remain in analytics (PostHog); this package reports only
// unexpected gateway failures and release health metadata.
package observability

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	sentryhttp "github.com/getsentry/sentry-go/http"
	"github.com/sunoflow/cleanup-gateway/internal/caller"
)

func env(name string) string { return strings.TrimSpace(os.Getenv(name)) }

func boolEnv(name string) bool {
	v := strings.ToLower(env(name))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func sampleRate() float64 {
	v, err := strconv.ParseFloat(env("SENTRY_TRACES_SAMPLE_RATE"), 64)
	if err != nil || v < 0 || v > 1 {
		return 0
	}
	return v
}

// enabled reports whether Sentry is configured to send at all. It is the one
// predicate every entry point checks, so a gateway that has not been given a
// DSN is inert: no client, no transport, no network.
func enabled() bool { return boolEnv("SENTRY_ENABLED") && env("SENTRY_DSN") != "" }

// Init starts Sentry only when both the explicit enablement flag and DSN are
// present. The returned function flushes buffered events during shutdown.
func Init() (func(), error) {
	if !enabled() {
		return func() {}, nil
	}
	if err := sentry.Init(clientOptions()); err != nil {
		return func() {}, err
	}
	return func() { sentry.Flush(2 * time.Second) }, nil
}

// clientOptions is the configuration Init starts Sentry with, read from the
// environment. It is separate so tests run against exactly what a deployment
// gets.
func clientOptions() sentry.ClientOptions {
	opts := sentry.ClientOptions{
		Dsn:              env("SENTRY_DSN"),
		Environment:      env("SENTRY_ENVIRONMENT"),
		Release:          env("SENTRY_RELEASE"),
		SendDefaultPII:   false,
		AttachStacktrace: true,
		// Middleware's request scope records every request body of 10KB or less
		// and attaches it to any event reported while that request is in
		// scope, whatever SendDefaultPII says. Here that body is the user's
		// transcript, the text around their cursor and the words on their
		// screen, none of which may reach Sentry
		// (docs/OBSERVABILITY_DECISION.md). Removing it on the way out covers
		// every kind of event — a recovered panic, Capture, a trace — instead
		// of relying on each of them to leave it off.
		BeforeSend:            withoutRequestBody,
		BeforeSendTransaction: withoutRequestBody,
	}
	if boolEnv("SENTRY_TRACES_ENABLED") {
		opts.EnableTracing = true
		opts.TracesSampleRate = sampleRate()
	}
	return opts
}

// withoutRequestBody drops the request body from an outgoing event. The method,
// path and non-sensitive headers stay: they say which route failed without
// repeating anything the user said.
func withoutRequestBody(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	if event != nil && event.Request != nil {
		event.Request.Data = ""
	}
	return event
}

// Middleware reports recovered HTTP panics while preserving net/http behavior.
// Panic events are anonymous: the account identity is attached by Capture, and
// a panic has no completed handler to have established one.
func Middleware(next http.Handler) http.Handler {
	if !enabled() {
		return next
	}
	return sentryhttp.New(sentryhttp.Options{Repanic: true}).Handle(next)
}

// Capture records an unexpected error with stable, non-sensitive dimensions:
// the component that failed and the operation it was attempting, and nothing
// about the payload — neither a transcript nor a screenshot is ever in scope
// here.
//
// It reports against the request-scoped hub Middleware installed when ctx
// carries one, and attaches the account/device identity the authenticating
// middleware established in ctx. Identity is read here rather than from a
// wrapping middleware because the authenticating middleware runs *inside* the
// mux, by which point any outer wrapper has already looked and found nothing —
// an earlier version did exactly that and so never attached an identity at all.
func Capture(ctx context.Context, err error, component, operation string) {
	if err == nil || !enabled() {
		return
	}
	hub := sentry.CurrentHub()
	if h := sentry.GetHubFromContext(ctx); h != nil {
		hub = h
	}
	id, ok := caller.From(ctx)
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("component", component)
		scope.SetTag("operation", operation)
		if ok {
			scope.SetUser(sentry.User{ID: id.MeterKey()})
		}
		hub.CaptureException(err)
	})
}
