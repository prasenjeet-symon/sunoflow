// Package observability owns opt-in engineering telemetry for the gateway.
// Product events remain in analytics (PostHog); this package reports only
// unexpected gateway failures and release health metadata.
package observability

import (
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

// Init starts Sentry only when both the explicit enablement flag and DSN are
// present. The returned function flushes buffered events during shutdown.
func Init() (func(), error) {
	if !boolEnv("SENTRY_ENABLED") || env("SENTRY_DSN") == "" {
		return func() {}, nil
	}

	opts := sentry.ClientOptions{
		Dsn:              env("SENTRY_DSN"),
		Environment:      env("SENTRY_ENVIRONMENT"),
		Release:          env("SENTRY_RELEASE"),
		SendDefaultPII:   false,
		AttachStacktrace: true,
	}
	if boolEnv("SENTRY_TRACES_ENABLED") {
		opts.EnableTracing = true
		opts.TracesSampleRate = sampleRate()
	}
	if err := sentry.Init(opts); err != nil {
		return func() {}, err
	}
	return func() { sentry.Flush(2 * time.Second) }, nil
}

// Middleware reports recovered HTTP panics while preserving net/http behavior.
// It also attaches the same account/device identity used by PostHog to the
// request-local Sentry scope. The account UID is preferred by caller.Identity,
// with the device key ID retained for legacy callers.
func Middleware(next http.Handler) http.Handler {
	if !boolEnv("SENTRY_ENABLED") || env("SENTRY_DSN") == "" {
		return next
	}
	return sentryhttp.New(sentryhttp.Options{Repanic: true}).Handle(withIdentity(next))
}

func withIdentity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := caller.From(r.Context())
		if ok {
			if hub := sentry.GetHubFromContext(r.Context()); hub != nil {
				hub.ConfigureScope(func(scope *sentry.Scope) {
					scope.SetUser(sentry.User{ID: id.MeterKey()})
				})
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Capture records an unexpected error with stable, non-sensitive dimensions.
func Capture(err error, component, operation string) {
	if err == nil || env("SENTRY_DSN") == "" || !boolEnv("SENTRY_ENABLED") {
		return
	}
	sentry.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("component", component)
		scope.SetTag("operation", operation)
		sentry.CaptureException(err)
	})
}
