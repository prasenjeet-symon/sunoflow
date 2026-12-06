package teach

// Firestore-backed store tests. Like account_test.go, they only run against
// the emulator: set FIRESTORE_EMULATOR_HOST and (for convenience) nothing else.

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
)

func emulatorStore(t *testing.T, retention time.Duration) *FirestoreStore {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("set FIRESTORE_EMULATOR_HOST to run the Firestore-backed teach store tests")
	}
	s, err := NewFirestoreStore(context.Background(), "sunoflow-app", "", retention)
	if err != nil {
		t.Fatalf("new firestore store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

type storedLessonDoc struct {
	Raw       string            `firestore:"raw"`
	Cleaned   string            `firestore:"cleaned"`
	Improved  string            `firestore:"improved"`
	Tone      string            `firestore:"tone"`
	Verdict   string            `firestore:"verdict"`
	Count     int               `firestore:"count"`
	CreatedAt *time.Time        `firestore:"createdAt"`
	UpdatedAt *time.Time        `firestore:"updatedAt"`
	ExpiresAt *time.Time        `firestore:"expiresAt"`
	Issues    []map[string]any  `firestore:"issues"`
	Focus     map[string]string `firestore:"focus"`

	extra map[string]any
	_     firestore.Client // keep the import honest if the struct tests change
}

func TestSaveAggregatesCountOnRepeat(t *testing.T) {
	s := emulatorStore(t, 30*24*time.Hour)
	fs := s.fs
	ctx := context.Background()
	uid := fmt.Sprintf("teach-t-%d", time.Now().UnixNano())

	lesson := Lesson{Raw: longRaw, Cleaned: "I think maybe the deploy is broken.",
		Improved: "The deploy is broken — can someone take a look?", Tone: "professional",
		Verdict: VerdictNeedsWork, Headline: "Name the problem", Summary: "Hedges.",
		Issues: []Issue{{Kind: KindTone, Severity: SevModerate, Quote: "i think maybe",
			Explanation: "Hedges soften it.", Rule: "hedging"}},
		Focus: &Focus{Pattern: "hedging", Note: "Third time."}}
	id := LessonID(lesson.Raw, lesson.Cleaned, lesson.Tone)
	ref := fs.Collection("users").Doc(uid).Collection("lessons").Doc(id)

	if err := s.Save(ctx, uid, lesson); err != nil {
		t.Fatalf("first save: %v", err)
	}
	var doc storedLessonDoc
	if err := readDoc(ctx, ref, &doc); err != nil {
		t.Fatalf("read after first save: %v", err)
	}
	if doc.Verdict != VerdictNeedsWork || doc.Count != 1 || doc.CreatedAt == nil || doc.ExpiresAt == nil {
		t.Fatalf("first write missing core fields: count=%d createdAt=%v expiresAt=%v",
			doc.Count, doc.CreatedAt, doc.ExpiresAt)
	}
	createdAt := *doc.CreatedAt
	if want := time.Now().Add(30 * 24 * time.Hour); doc.ExpiresAt.Sub(want) > 2*time.Minute || want.Sub(*doc.ExpiresAt) > 2*time.Minute {
		t.Errorf("expiresAt not now+retention: got %v, want ~%v", *doc.ExpiresAt, want)
	}
	if len(doc.Issues) != 1 || doc.Focus == nil || doc.Focus["pattern"] != "hedging" {
		t.Errorf("issues/focus not written: issues=%v focus=%v", doc.Issues, doc.Focus)
	}

	if err := s.Save(ctx, uid, lesson); err != nil {
		t.Fatalf("repeat save: %v", err)
	}
	if err := readDoc(ctx, ref, &doc); err != nil {
		t.Fatalf("read after repeat save: %v", err)
	}
	if doc.Count != 2 {
		t.Errorf("count = %d, want 2 (repeat aggregates instead of duplicating)", doc.Count)
	}
	if doc.CreatedAt == nil || !doc.CreatedAt.Equal(createdAt) {
		t.Errorf("createdAt must survive the repeat: first %v, now %v", createdAt, doc.CreatedAt)
	}
	if doc.UpdatedAt == nil || doc.UpdatedAt.Before(createdAt) {
		t.Errorf("updatedAt must refresh past createdAt: createdAt=%v updatedAt=%v", createdAt, doc.UpdatedAt)
	}

	// A different lesson lands on a different document: same user, new id.
	other := lesson
	other.Cleaned = "Completely different cleaned text."
	if err := s.Save(ctx, uid, other); err != nil {
		t.Fatalf("other save: %v", err)
	}
	var otherDoc storedLessonDoc
	if err := readDoc(ctx, fs.Collection("users").Doc(uid).Collection("lessons").Doc(LessonID(other.Raw, other.Cleaned, other.Tone)), &otherDoc); err != nil {
		t.Fatalf("read other: %v", err)
	}
	if otherDoc.Count != 1 {
		t.Errorf("different lesson must count from 1, got %d", otherDoc.Count)
	}
}

func TestPausedPrefMissingMeansEnabled(t *testing.T) {
	s := emulatorStore(t, 30*24*time.Hour)
	ctx := context.Background()
	uid := fmt.Sprintf("teach-t-%d", time.Now().UnixNano())

	paused, err := s.Paused(ctx, uid)
	if err != nil {
		t.Fatalf("paused on missing pref: %v", err)
	}
	if paused {
		t.Error("a missing pref means enabled (not paused), got paused=true")
	}

	// The browser writes the pref; the gateway reads it.
	settings := s.fs.Collection("users").Doc(uid).Collection("languagePrefs").Doc("settings")
	if _, err := settings.Set(ctx, map[string]any{"enabled": false}); err != nil {
		t.Fatalf("write pref: %v", err)
	}
	paused, err = s.Paused(ctx, uid)
	if err != nil {
		t.Fatalf("paused after pref write: %v", err)
	}
	if !paused {
		t.Error("enabled=false must read as paused")
	}

	// enabled=true reads as not paused.
	if _, err := settings.Set(ctx, map[string]any{"enabled": true}); err != nil {
		t.Fatalf("write pref: %v", err)
	}
	if paused, _ = s.Paused(ctx, uid); paused {
		t.Error("enabled=true must read as not paused")
	}
}

func readDoc(ctx context.Context, ref *firestore.DocumentRef, out *storedLessonDoc) error {
	snap, err := ref.Get(ctx)
	if err != nil {
		return err
	}
	snapData := snap.Data()
	if err := snap.DataTo(out); err != nil {
		return err
	}
	_ = snapData
	return nil
}
