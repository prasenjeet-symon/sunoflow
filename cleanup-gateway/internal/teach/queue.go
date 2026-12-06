package teach

// The bounded queue + worker pool that runs the teaching pass off the
// dictation's critical path. Jobs enqueue after the cleanup response is already
// written, workers call the model and the store on their OWN context (never
// the request's), and every failure is one Sentry capture plus one analytics
// outcome — never a retry, never anything the user waits on.

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/sunoflow/cleanup-gateway/internal/analytics"
	"github.com/sunoflow/cleanup-gateway/internal/backend"
	"github.com/sunoflow/cleanup-gateway/internal/observability"
)

// component is the Sentry dimension every teach failure carries.
const component = "teach"

// Defaults are the backstops NewQueue applies when a knob arrives unset;
// production supplies them from the TEACH_* config.
const (
	DefaultTimeout  time.Duration = 20 * time.Second
	DefaultQueueCap               = 64
)

// Analytics outcomes, enums and counts only — no lesson text ever rides one.
const (
	outcomeStored         = "stored"
	outcomeAbstained      = "abstained" // verdict "clear", nothing written
	outcomePaused         = "paused"    // user's pause preference suppressed it
	outcomeQuotaExhausted = "quota_exhausted"
	outcomeQuotaError     = "quota_error" // cannot meter ⇒ refuse, fail closed
	outcomeProviderError  = "provider_error"
	outcomeParseError     = "parse_error"
	outcomeStoreError     = "store_error"
	outcomeNotEligible    = "not_eligible"
	outcomeQueueFull      = "queue_full"
)

// Quota is the per-account daily ledger the worker reserves against, one
// reservation per attempt before any model call. *store.Store implements it
// via ReserveTeachUsage; declared as an interface so the queue can be tested
// without SQLite.
type Quota interface {
	ReserveTeachUsage(ctx context.Context, meterKey string, daily, hard int) (bool, error)
}

// Queue holds the bounded work channel, its workers, and everything a worker
// needs to turn one Job into a stored lesson.
type Queue struct {
	be    backend.TeachBackend
	st    Store
	quota Quota
	daily int
	hard  int
	stats *analytics.Client
	log   *slog.Logger

	jobs chan Job

	// timeout governs one worker attempt: the model call plus the store
	// write run inside it, on a context detached from any request.
	timeout time.Duration

	mu      sync.Mutex
	closed  bool
	dropped int // jobs rejected Enqueue after Close or because the queue was full
	wg      sync.WaitGroup
}

// NewQueue starts the workers and returns the queue. workers ≤ 0 becomes one
// worker, queueCap ≤ 0 becomes the default of 64, timeout ≤ 0 becomes
// DefaultTimeout — the backstops behind the TEACH_* config knobs.
//
// be, st and quota may be nil only where that stage is unwired (be is
// required in practice: the queue exists to call it); stats may be nil, in
// which case nothing is reported anywhere.
func NewQueue(be backend.TeachBackend, st Store, quota Quota, daily, hard, workers, queueCap int, timeout time.Duration, stats *analytics.Client, log *slog.Logger) *Queue {
	if workers <= 0 {
		workers = 1
	}
	if queueCap <= 0 {
		queueCap = DefaultQueueCap
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	q := &Queue{
		be:      be,
		st:      st,
		quota:   quota,
		daily:   daily,
		hard:    hard,
		stats:   stats,
		log:     log,
		jobs:    make(chan Job, queueCap),
		timeout: timeout,
	}
	q.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go q.worker()
	}
	return q
}

// Enqueue hands one qualifying cleanup to the workers. It never blocks: when
// the queue is full the job is dropped — under load, losing a lesson is
// correct, delaying a dictation is not. Returns false both when dropped
// (queue full) and when refusing work after Close. The CALLER reports a
// dropped job (it holds the request identity); the workers report everything
// else, so exactly one outcome is recorded per attempt either way.
func (q *Queue) Enqueue(job Job) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	select {
	case q.jobs <- job:
		return true
	default:
		q.dropped++
		return false
	}
}

// Close stops accepting jobs, waits for the workers to drain everything
// already accepted, and reports how many were dropped. Safe twice.
func (q *Queue) Close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	close(q.jobs)
	q.mu.Unlock()

	q.wg.Wait()
	q.mu.Lock()
	dropped := q.dropped
	q.mu.Unlock()
	if dropped > 0 {
		q.log.Warn("teach jobs dropped; counts under-report stored lessons", "dropped", dropped)
	}
}

// worker consumes jobs until Close closes the channel, then exits.
func (q *Queue) worker() {
	defer q.wg.Done()
	for job := range q.jobs {
		q.process(job)
	}
}

// process turns one job into a stored lesson, or into one outcome. Every step
// runs on this worker's own detached context: the HTTP request that enqueued
// this job may be long gone, and cancelling it must not kill the lesson.
func (q *Queue) process(job Job) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), q.timeout)
	defer cancel()

	if !Eligible(job) {
		// The server enqueues only eligible jobs; a stray one logs an
		// outcome and leaves otherwise — no capture, it is not a failure.
		q.event(job, outcomeNotEligible, nil, started)
		return
	}

	// Daily quota first: one reservation per attempt, before any model call.
	// The cap only suppresses lessons; refusing unmetered spend mirrors the
	// STT limiter's fail-closed posture at no user-visible cost.
	if q.quota != nil && q.daily > 0 {
		ok, err := q.quota.ReserveTeachUsage(ctx, job.UID, q.daily, q.hard)
		if err != nil {
			q.log.Warn("teach quota reservation failed; dropping job", "err", err)
			observability.Capture(ctx, err, component, "quota_reserve")
			q.event(job, outcomeQuotaError, nil, started)
			return
		}
		if !ok {
			q.event(job, outcomeQuotaExhausted, nil, started)
			return
		}
	}

	// The user's pause preference suppresses the write. A read error is
	// treated as not paused: missing means enabled, and a broken read must
	// not silently disable teaching — the Save below is what actually
	// reports a Firestore problem.
	if q.st != nil {
		paused, err := q.st.Paused(ctx, job.UID)
		if err != nil {
			q.log.Warn("teach pause-pref read failed; treating as enabled", "err", err)
		} else if paused {
			q.event(job, outcomePaused, nil, started)
			return
		}
	}

	if q.be == nil || q.st == nil {
		// Wired only in tests of the queue gates; nothing to do.
		q.event(job, outcomeNotEligible, nil, started)
		return
	}

	out, err := q.be.Teach(ctx, BuildPrompt(job))
	if err != nil {
		// One capture, one outcome, no retry (plan §failure modes). The
		// prompt is never logged; the error text carries provider detail
		// only.
		observability.Capture(ctx, err, component, "provider")
		q.log.Warn("teach provider call failed", "err", err)
		q.event(job, outcomeProviderError, nil, started)
		return
	}

	lesson, err := ParseAndValidate(job.Raw, []byte(out))
	if err != nil {
		if errors.Is(err, ErrNoLesson) {
			// An honest abstention is a good teacher, not a failure.
			q.event(job, outcomeAbstained, nil, started)
			return
		}
		strict := err
		observability.Capture(ctx, strict, component, "parse")
		q.log.Warn("teach reply rejected", "err", err)
		q.event(job, outcomeParseError, nil, started)
		return
	}

	lesson.Cleaned = job.Cleaned
	lesson.Tone = job.Tone
	lesson.App = job.App
	lesson.AppCategory = job.AppCategory

	id := LessonID(job.Raw, job.Cleaned, job.Tone)
	if err := q.st.Save(ctx, job.UID, lesson); err != nil {
		observability.Capture(ctx, err, component, "store")
		// The id is a hash, safe to log; the lesson text is not.
		q.log.Warn("teach lesson store failed", "id", id, "err", err)
		q.event(job, outcomeStoreError, nil, started)
		return
	}
	// Counts and enums only: the id, the issue count, nothing textual.
	q.log.Info("teach lesson stored", "id", id, "issues", len(lesson.Issues))
	q.event(job, outcomeStored, &lesson, started)
}

// event records one teach outcome. Properties are counts/enums only: tone,
// app category, issue count, language tag, latency — never raw, cleaned,
// improved, a quote, an explanation or a window title (plan §Privacy).
func (q *Queue) event(job Job, outcome string, lesson *Lesson, started time.Time) {
	if q.stats == nil {
		return
	}
	props := map[string]any{
		"outcome":    outcome,
		"latency_ms": time.Since(started).Milliseconds(),
	}
	if job.Tone != "" {
		props["tone"] = job.Tone
	}
	if job.AppCategory != "" {
		props["app_category"] = job.AppCategory
	}
	if lesson != nil {
		props["language"] = lesson.Language
		props["issue_count"] = len(lesson.Issues)
	}
	q.stats.Capture(analytics.Event{
		Name:       "teach",
		DistinctID: job.UID,
		Properties: props,
	})
}
