package teach

// The queue tests run the real worker loop against fakes: a backend whose
// reply (or failure, or gate) is fixed, a store that records what landed, and
// a quota that can refuse. They pin the four behaviours the feature leans on —
// non-blocking enqueue that drops, detached worker context, graceful drain on
// Close, and the quota/pause gates — and are expected to run under -race
// (go test -race ./internal/teach/...).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sunoflow/cleanup-gateway/internal/backend"
)

// teachTimeoutForTests is small enough that a wedged worker fails a test
// quickly; production gets its value from TEACH_TIMEOUT.
const teachTimeoutForTests = 2 * time.Second

// waitFor polls cond until it holds or the deadline passes, then fails.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

// fakeBackend implements backend.TeachBackend: it returns resp (or err), and
// blocks inside Teach on gate until it is closed, if one is set. All fields
// are mutex-guarded because workers run concurrently.
type fakeBackend struct {
	mu      sync.Mutex
	resp    string
	err     error
	gate    chan struct{}
	started chan struct{} // closed on the first Teach, for queue-full wiring
	prompt  string
	ctx     context.Context
	ctxErr  error // ctx.Err() sampled inside Teach: post-hoc reads race the worker's deferred cancel
	calls   int
}

func (f *fakeBackend) Teach(ctx context.Context, prompt string) (string, error) {
	f.mu.Lock()
	f.calls++
	f.prompt = prompt
	f.ctx = ctx
	f.ctxErr = ctx.Err()
	f.mu.Unlock()
	if f.started != nil {
		select {
		case <-f.started:
		default:
			close(f.started)
		}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if f.err != nil {
		return "", f.err
	}
	return f.resp, nil
}

func (f *fakeBackend) snapshot() (int, context.Context, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.ctx, f.prompt
}

func (f *fakeBackend) callCtxErr() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctxErr
}

// fakeStore implements Store and records what the workers saved.
type fakeStore struct {
	mu           sync.Mutex
	saved        []Lesson
	paused       bool
	pausedCalled int
	saveErr      error
}

func (s *fakeStore) Save(_ context.Context, uid string, lesson Lesson) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	lesson.App = uid + "/" + lesson.App // stamp the uid in, proving it arrived
	s.saved = append(s.saved, lesson)
	return nil
}

func (s *fakeStore) Paused(_ context.Context, _ string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pausedCalled++
	return s.paused, nil
}

func (s *fakeStore) savedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.saved)
}

// fakeQuota implements Quota.
type fakeQuota struct {
	mu         sync.Mutex
	allow      bool
	err        error
	calls      int
	lastLimits [2]int
}

func (q *fakeQuota) ReserveTeachUsage(_ context.Context, _ string, daily, hard int) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls++
	q.lastLimits = [2]int{daily, hard}
	return q.allow, q.err
}

func (q *fakeQuota) reserveCalls() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.calls
}

func (q *fakeQuota) limits() [2]int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.lastLimits
}

func newTestQueue(be backend.TeachBackend, st Store, quota Quota, workers, capacity int) *Queue {
	return NewQueue(be, st, quota, 50, 100, workers, capacity, teachTimeoutForTests, nil, nil)
}

func eligibleJob(uid string) Job {
	return Job{
		UID:         uid,
		Raw:         longRaw,
		Cleaned:     "I think maybe the deploy is kind of broken.",
		Tone:        "professional",
		App:         "Slack",
		AppCategory: "chat",
	}
}

func TestQueueStoresValidatedLesson(t *testing.T) {
	be := &fakeBackend{resp: string(validReply(nil))}
	st := &fakeStore{}
	q := newTestQueue(be, st, &fakeQuota{allow: true}, 1, 4)
	defer q.Close()

	if !q.Enqueue(eligibleJob("user-1")) {
		t.Fatal("enqueue on an empty queue must succeed")
	}
	waitFor(t, teachTimeoutForTests, func() bool { return st.savedCount() == 1 })

	l := st.saved[0]
	if l.Raw != longRaw || l.Cleaned != "I think maybe the deploy is kind of broken." {
		t.Errorf("lesson raw/cleaned not carried from the job: %+v", l)
	}
	if l.Tone != "professional" || l.App != "user-1/Slack" || l.AppCategory != "chat" {
		t.Errorf("job-derived fields missing: tone=%q app=%q cat=%q", l.Tone, l.App, l.AppCategory)
	}
	if l.Verdict != VerdictNeedsWork || len(l.Issues) != 1 {
		t.Errorf("lesson not validated as expected: verdict=%q issues=%d", l.Verdict, len(l.Issues))
	}

	calls, _, prompt := be.snapshot()
	if calls != 1 {
		t.Fatalf("backend calls = %d, want 1", calls)
	}
	if !strings.Contains(prompt, longRaw) || !strings.Contains(prompt, "PROFESSIONAL") {
		t.Error("the worker must send the built tone-aware prompt")
	}
}

func TestQueueWorkerContextIsDetached(t *testing.T) {
	be := &fakeBackend{resp: string(validReply(nil))}
	q := newTestQueue(be, &fakeStore{}, nil, 1, 4)
	defer q.Close()

	// The request the job came from goes away long before the worker gets to
	// it; there is no request context in the queue at all, and the worker
	// must present its own deadline to the backend.
	_, cancel := context.WithCancel(context.Background())
	q.Enqueue(eligibleJob("user-1"))
	cancel()

	waitFor(t, teachTimeoutForTests, func() bool {
		calls, _, _ := be.snapshot()
		return calls > 0
	})
	calls, ctx, _ := be.snapshot()
	if calls == 0 {
		t.Fatal("backend was never called")
	}
	if err := be.callCtxErr(); err != nil {
		t.Fatalf("worker context was already dead at call time: %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("worker context must carry the TEACH_TIMEOUT deadline")
	}
	remaining := time.Until(deadline)
	if remaining <= 0 || remaining > teachTimeoutForTests+100*time.Millisecond {
		t.Errorf("worker deadline = %v from now, want within ~%v", remaining, teachTimeoutForTests)
	}
}

func TestQueueEnqueueDropsWhenFull(t *testing.T) {
	be := &fakeBackend{
		resp:    string(validReply(nil)),
		gate:    make(chan struct{}),
		started: make(chan struct{}),
	}
	st := &fakeStore{}
	q := newTestQueue(be, st, nil, 1, 2) // one worker, capacity 2

	// j1 is picked up immediately and blocks inside the gated backend. The
	// worker took it OUT of the channel, so both slots are free again — fill
	// them, and the third enqueue must drop, not block.
	q.Enqueue(eligibleJob("user-1"))
	<-be.started // worker is inside Teach, blocked on the gate

	q.Enqueue(eligibleJob("user-2"))
	q.Enqueue(eligibleJob("user-3"))
	if q.Enqueue(eligibleJob("user-4")) {
		t.Error("enqueue into a full queue must drop, not block or succeed")
	}

	close(be.gate) // let the worker finish everything
	q.Close()      // drains: 1 in progress + 2 buffered

	if got := st.savedCount(); got != 3 {
		t.Errorf("saved = %d, want 3 (in-progress + buffered)", got)
	}
	if q.Enqueue(eligibleJob("user-5")) {
		t.Error("enqueue after Close must refuse, not panic on a closed channel")
	}
}

func TestQueueCloseDrains(t *testing.T) {
	be := &fakeBackend{resp: string(validReply(nil))}
	st := &fakeStore{}
	q := newTestQueue(be, st, nil, 2, 8)

	const n = 6
	for i := 0; i < n; i++ {
		if !q.Enqueue(eligibleJob("user-1")) {
			t.Fatalf("enqueue %d unexpectedly dropped", i)
		}
	}
	q.Close() // blocks until both workers drained everything

	if got := st.savedCount(); got != n {
		t.Errorf("Close did not drain: saved = %d, want %d", got, n)
	}
	q.Close() // idempotent, must not re-process
	if got := st.savedCount(); got != n {
		t.Errorf("after second Close: saved = %d, want %d", got, n)
	}
}

func TestQueueAbstainsWhenClear(t *testing.T) {
	be := &fakeBackend{resp: string(validReply(func(r *teacherReply) { r.Verdict = VerdictClear }))}
	st := &fakeStore{}
	q := newTestQueue(be, st, nil, 1, 4)
	defer q.Close()

	q.Enqueue(eligibleJob("user-1"))
	waitFor(t, teachTimeoutForTests, func() bool {
		calls, _, _ := be.snapshot()
		return calls > 0
	})
	// Give the worker a beat to (not) store, then assert nothing landed.
	time.Sleep(50 * time.Millisecond)
	if st.savedCount() != 0 {
		t.Errorf("a clear verdict must store nothing, saved = %d", st.savedCount())
	}
}

func TestQueueQuotaGates(t *testing.T) {
	t.Run("exhausted drops before the model call", func(t *testing.T) {
		quota := &fakeQuota{allow: false}
		be := &fakeBackend{resp: string(validReply(nil))}
		st := &fakeStore{}
		q := newTestQueue(be, st, quota, 1, 4)
		defer q.Close()

		q.Enqueue(eligibleJob("user-1"))
		waitFor(t, teachTimeoutForTests, func() bool { return quota.reserveCalls() > 0 })
		time.Sleep(50 * time.Millisecond)
		if st.savedCount() != 0 {
			t.Errorf("un-reserved job must not reach the store, saved = %d", st.savedCount())
		}
		if calls, _, _ := be.snapshot(); calls != 0 {
			t.Errorf("model calls = %d, want 0", calls)
		}
		if got := quota.limits(); got[0] != 50 || got[1] != 100 {
			t.Errorf("quota called with limits %v, want [50 100]", got)
		}
	})

	t.Run("quota error refuses the spend", func(t *testing.T) {
		quota := &fakeQuota{err: errors.New("ledger down")}
		be := &fakeBackend{resp: string(validReply(nil))}
		st := &fakeStore{}
		q := newTestQueue(be, st, quota, 1, 4)
		defer q.Close()

		q.Enqueue(eligibleJob("user-1"))
		waitFor(t, teachTimeoutForTests, func() bool { return quota.reserveCalls() > 0 })
		time.Sleep(50 * time.Millisecond)
		if st.savedCount() != 0 {
			t.Errorf("quota error must drop the job, saved = %d", st.savedCount())
		}
		if calls, _, _ := be.snapshot(); calls != 0 {
			t.Errorf("model calls = %d, want 0 (fail closed)", calls)
		}
	})
}

func TestQueuePausedSuppressed(t *testing.T) {
	be := &fakeBackend{resp: string(validReply(nil))}
	st := &fakeStore{paused: true}
	q := newTestQueue(be, st, nil, 1, 4)
	defer q.Close()

	q.Enqueue(eligibleJob("user-1"))
	waitFor(t, teachTimeoutForTests, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.pausedCalled > 0
	})
	time.Sleep(50 * time.Millisecond)
	if calls, _, _ := be.snapshot(); calls != 0 {
		t.Errorf("model calls = %d, want 0 (user paused)", calls)
	}
	if st.savedCount() != 0 {
		t.Errorf("paused user must not get lessons, saved = %d", st.savedCount())
	}
}

func TestQueueProviderErrorStoresNothing(t *testing.T) {
	be := &fakeBackend{err: errors.New("gemini returned 500")}
	st := &fakeStore{}
	q := newTestQueue(be, st, nil, 1, 4)
	defer q.Close()

	q.Enqueue(eligibleJob("user-1"))
	waitFor(t, teachTimeoutForTests, func() bool {
		calls, _, _ := be.snapshot()
		return calls > 0
	})
	time.Sleep(50 * time.Millisecond)
	if st.savedCount() != 0 {
		t.Errorf("provider failure must store nothing, saved = %d", st.savedCount())
	}
}

func TestQueueIneligibleJobSkipsModel(t *testing.T) {
	be := &fakeBackend{resp: string(validReply(nil))}
	st := &fakeStore{}
	q := newTestQueue(be, st, nil, 1, 4)
	defer q.Close()

	job := eligibleJob("user-1")
	job.Raw = job.Cleaned // ineligible: raw == cleaned
	q.Enqueue(job)

	// Give the worker a beat to decline it; assert no model call and no
	// store write. (The server-side gate makes this unreachable in
	// production; this pins the worker's own defence.)
	time.Sleep(100 * time.Millisecond)
	if calls, _, _ := be.snapshot(); calls > 0 {
		t.Error("ineligible job must not reach the model")
	}
	if st.savedCount() != 0 {
		t.Errorf("ineligible job must store nothing, saved = %d", st.savedCount())
	}
}

func TestQueueConcurrentEnqueueClose(t *testing.T) {
	// Run with -race: enqueuers racing Close must neither panic on a closed
	// channel nor trip the mutex protecting it. The assertion is that this
	// compiles, completes and stays race-clean.
	q := newTestQueue(&fakeBackend{resp: string(validReply(nil))}, &fakeStore{}, nil, 2, 16)

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.Enqueue(eligibleJob("user-1"))
		}()
	}
	wg.Wait()
	q.Close()
}
