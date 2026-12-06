package teach

import (
	"context"
	"sync"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Store is what the teaching worker needs from a lesson store, and the only
// surface the queue depends on: save the validated lesson into the user's own
// account, and read their pause preference. The Firestore implementation is
// the production one; tests substitute their own.
type Store interface {
	Save(ctx context.Context, uid string, lesson Lesson) error
	Paused(ctx context.Context, uid string) (bool, error)
}

// pauseCacheTTL bounds how stale the pause preference may be read from the
// cache per UID. Lessons are already at most one write per dictation, so a
// ~60s read cache costs a paused user's next lesson at most, and keeps the
// worker from a Firestore read on every attempt (plan §Cost).
const pauseCacheTTL = 60 * time.Second

// FirestoreStore writes lessons to users/{uid}/lessons/{LessonID} and reads
// the pause preference from users/{uid}/languagePrefs/settings. It connects
// exactly the way account.New does — same project, same optional credentials
// file, same emulator support — so main never introduces a second credential
// path.
type FirestoreStore struct {
	fs        *firestore.Client
	retention time.Duration

	now func() time.Time

	mu         sync.Mutex
	pauseCache map[string]cachedPause
}

type cachedPause struct {
	paused bool
	at     time.Time
}

// NewFirestoreStore connects to Firestore. credentialsFile may be empty, in
// which case Application Default Credentials are used (and
// FIRESTORE_EMULATOR_HOST is honoured, which is how the tests run) — the same
// construction path as account.New. retention is how long one lesson lives
// before the TTL policy deletes it (expiresAt = now + retention).
func NewFirestoreStore(ctx context.Context, projectID, credentialsFile string, retention time.Duration) (*FirestoreStore, error) {
	var opts []option.ClientOption
	if credentialsFile != "" {
		opts = append(opts, option.WithCredentialsFile(credentialsFile))
	}
	fs, err := firestore.NewClient(ctx, projectID, opts...)
	if err != nil {
		return nil, err
	}
	return &FirestoreStore{
		fs:         fs,
		retention:  retention,
		now:        time.Now,
		pauseCache: map[string]cachedPause{},
	}, nil
}

// Close releases the Firestore client.
func (s *FirestoreStore) Close() error { return s.fs.Close() }

// Save writes the lesson to users/{uid}/lessons/{LessonID} in one transaction:
// read the existing document, merge, and set. Fields carried in a map instead
// of struct tags because the camelCase keys are the cross-stream contract with
// the web page — written literally rather than left to a marshalling rule.
//
//   - count becomes old+1 (1 on create): a repeat of the same sentence in the
//     same voice aggregates instead of piling up duplicates;
//   - createdAt is set only on create, so the first time the user got it
//     wrong is the date the page shows;
//   - updatedAt is the server timestamp, the field the web query orders by;
//   - expiresAt is now+retention, refreshed on every write — the Firestore
//     TTL policy deletes it when that passes;
//   - every lesson field is overwritten with the latest copy; the detail view
//     shows the newest attempt.
func (s *FirestoreStore) Save(ctx context.Context, uid string, lesson Lesson) error {
	ref := s.fs.Collection("users").Doc(uid).Collection("lessons").Doc(LessonID(lesson.Raw, lesson.Cleaned, lesson.Tone))

	fields := map[string]any{
		"raw":         lesson.Raw,
		"cleaned":     lesson.Cleaned,
		"improved":    lesson.Improved,
		"tone":        lesson.Tone,
		"app":         lesson.App,
		"appCategory": lesson.AppCategory,
		"language":    lesson.Language,
		"verdict":     lesson.Verdict,
		"headline":    lesson.Headline,
		"summary":     lesson.Summary,
		"count":       1,
		"expiresAt":   s.now().Add(s.retention),
	}
	issues := make([]map[string]any, 0, len(lesson.Issues))
	for _, issue := range lesson.Issues {
		issues = append(issues, map[string]any{
			"kind":        issue.Kind,
			"severity":    issue.Severity,
			"quote":       issue.Quote,
			"replacement": issue.Replacement,
			"explanation": issue.Explanation,
			"rule":        issue.Rule,
		})
	}
	fields["issues"] = issues
	if lesson.Focus != nil {
		fields["focus"] = map[string]any{
			"pattern": lesson.Focus.Pattern,
			"note":    lesson.Focus.Note,
		}
	}

	return s.fs.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		switch {
		case err == nil:
			// Repeating lesson: aggregate the count. A count field that
			// somehow does not decode leaves count at 1 — still correct.
			var old struct {
				Count int `firestore:"count"`
			}
			if snap.DataTo(&old) == nil && old.Count > 0 {
				fields["count"] = old.Count + 1
			}
		case status.Code(err) == codes.NotFound:
			// First lesson: createdAt fixed at first sight.
			fields["createdAt"] = firestore.ServerTimestamp
		default:
			return err
		}
		fields["updatedAt"] = firestore.ServerTimestamp
		return tx.Set(ref, fields)
	})
}

// Paused reads users/{uid}/languagePrefs/settings { enabled } with a short
// per-UID cache. Missing document or missing field means enabled (not paused);
// the browser owns the pref, the gateway only reads it. Read errors surface to
// the caller uncached.
func (s *FirestoreStore) Paused(ctx context.Context, uid string) (bool, error) {
	s.mu.Lock()
	if c, ok := s.pauseCache[uid]; ok && s.now().Sub(c.at) < pauseCacheTTL {
		paused := c.paused
		s.mu.Unlock()
		return paused, nil
	}
	s.mu.Unlock()

	snap, err := s.fs.Collection("users").Doc(uid).Collection("languagePrefs").Doc("settings").Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			// Missing means enabled — cacheable, it is the answer until the
			// browser writes the pref.
			s.cachePause(uid, false)
			return false, nil
		}
		return false, err
	}
	var pref struct {
		Enabled *bool `firestore:"enabled"`
	}
	paused := false
	if snap.DataTo(&pref) == nil && pref.Enabled != nil {
		paused = !*pref.Enabled
	}
	s.cachePause(uid, paused)
	return paused, nil
}

func (s *FirestoreStore) cachePause(uid string, paused bool) {
	s.mu.Lock()
	s.pauseCache[uid] = cachedPause{paused: paused, at: s.now()}
	s.mu.Unlock()
}
