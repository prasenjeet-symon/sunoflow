package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/sunoflow/cleanup-gateway/internal/caller"
	"github.com/sunoflow/cleanup-gateway/internal/store"
)

func newSTTLimiter(t *testing.T, rpm, daily, hard int) (*STTLimiter, *store.Store) {
	t.Helper()
	st, err := store.New(t.TempDir() + "/keys.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewSTT(st, rpm, daily, hard, nil), st
}

func TestSTTDailyQuotaIsEnforced(t *testing.T) {
	l, _ := newSTTLimiter(t, 1000, 4, 0)
	h := withIdentity(caller.Identity{KeyID: "k1", UID: "u1"}, l.Middleware(ok))

	served, status := drive(t, h, 10)
	if served != 4 {
		t.Errorf("served %d of 10 with a 4/day STT quota, want 4", served)
	}
	if status != http.StatusTooManyRequests {
		t.Errorf("refusal status = %d, want 429", status)
	}
}

// The hard ceiling is gateway-wide. Metering it against the caller's own key —
// as the check-then-increment version did — let it never bind at all, so a fleet
// of accounts could each stay under their own allowance while the provider bill
// ran without limit.
func TestSTTGlobalCeilingBindsAcrossAccounts(t *testing.T) {
	l, _ := newSTTLimiter(t, 1000, 100, 5)
	alice := withIdentity(caller.Identity{KeyID: "k-a", UID: "alice"}, l.Middleware(ok))
	bob := withIdentity(caller.Identity{KeyID: "k-b", UID: "bob"}, l.Middleware(ok))

	// Alice is under both her own allowance (100) and the ceiling (5).
	a, _ := drive(t, alice, 3)
	if a != 3 {
		t.Fatalf("alice served %d, want 3", a)
	}
	// Bob has spent nothing, but only 2 of the gateway's 5 remain.
	b, status := drive(t, bob, 5)
	if b != 2 {
		t.Errorf("bob served %d after alice used 3 of a 5-wide ceiling, want 2", b)
	}
	if status != http.StatusTooManyRequests {
		t.Errorf("refusal status = %d, want 429", status)
	}
	// A third account gets nothing: the ceiling is spent.
	carol := withIdentity(caller.Identity{KeyID: "k-c", UID: "carol"}, l.Middleware(ok))
	if c, _ := drive(t, carol, 1); c != 0 {
		t.Errorf("carol served %d with the ceiling exhausted, want 0", c)
	}
}

// A ledger we cannot write is a ledger we cannot meter, and an unmetered cloud
// transcription is a provider bill nobody notices. Refuse rather than serve.
func TestSTTRefusesWhenTheLedgerIsUnavailable(t *testing.T) {
	l, st := newSTTLimiter(t, 1000, 100, 0)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	h := withIdentity(caller.Identity{KeyID: "k1", UID: "u1"}, l.Middleware(ok))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/stt", nil))
	if rec.Code == http.StatusOK {
		t.Fatal("served a transcription it could not meter")
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", rec.Code)
	}
}

// The race the reservation closes: check-then-increment let concurrent requests
// all read the same pre-limit count and every one of them through. The limit is
// 1 here so any second winner is unambiguous.
func TestSTTConcurrentRequestsCannotRacePastTheAllowance(t *testing.T) {
	l, _ := newSTTLimiter(t, 1000, 1, 0)
	h := withIdentity(caller.Identity{KeyID: "k1", UID: "u1"}, l.Middleware(ok))

	var mu sync.Mutex
	served := 0
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/stt", nil))
			if rec.Code == http.StatusOK {
				mu.Lock()
				served++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if served != 1 {
		t.Errorf("served %d of 8 concurrent requests against a 1/day quota, want 1", served)
	}
}

// A zero daily allowance disables the route outright rather than defaulting to
// unlimited.
func TestSTTDisabledWhenTheDailyAllowanceIsZero(t *testing.T) {
	l, _ := newSTTLimiter(t, 1000, 0, 0)
	h := withIdentity(caller.Identity{KeyID: "k1", UID: "u1"}, l.Middleware(ok))

	if served, status := drive(t, h, 1); served != 0 {
		t.Errorf("served %d with the daily allowance at 0, want 0", served)
	} else if status != http.StatusTooManyRequests {
		t.Errorf("refusal status = %d, want 429", status)
	}
}

// The STT bucket map is the one most exposed to unbounded growth: every device
// that warms up contributes a key. It reclaims idle entries the same way the
// dictation Limiter does — exercised here so the shared sweep stays wired into
// both.
func TestSTTIdleBucketsAreReclaimed(t *testing.T) {
	l, _ := newSTTLimiter(t, 1000, 1000, 0)
	clock := time.Unix(0, 0)
	l.now = func() time.Time { return clock }

	l.allow("meter-x")
	clock = clock.Add(2 * bucketIdleTTL)
	l.allow("meter-y")

	l.mu.Lock()
	_, present := l.buckets["meter-x"]
	l.mu.Unlock()
	if present {
		t.Error("meter-x survived past bucketIdleTTL — the STT bucket map leaks")
	}
}
