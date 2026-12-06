# Teaching You the Language — Plan

*Status: plan (2026-11-30). Nothing built, nothing deployed.*

**Mockup:** open `http://localhost:9600/public/teaching-language.html` (or `/public/teaching-language.html`). It follows the web dashboard's design tokens and lets you filter lessons, open one, copy the clearer version, mark it learned, pause lessons, and try the Practice preview.

## Decisions taken (2026-11-30)

- **Surface:** the **web account dashboard**, not the macOS Settings window. The screen is a dedicated `site/language.html` page reached from the dashboard header.
- **Trigger:** automatic only. Every dictation that qualifies is analyzed; there is no manual "Analyze" button in v1.
- **Default:** on whenever cleanup is on.
- **Consequences:** lessons must live server-side in the user's own Firestore account so the web page can read them. This is a deliberate change to the privacy posture and is scoped below. The macOS app and sidecars need **no new route and no UI work** in v1: `/cleanup` already has both texts, the tone, and the account identity.

## What it is

SunoFlow already hears the sentence you actually said (`raw`) and writes the
sentence it thinks you meant (`cleaned`). This feature turns that pair into a
quiet language lesson: **what you said, what SunoFlow wrote, what a clearer
version sounds like, and why** — judged against the tone you chose and the place
you were writing.

It is a reflective surface, not a live correction layer. The text you already
pasted never changes. Lessons accumulate in the dashboard, where recurring
habits become a weekly focus instead of a pile of red marks.

Working name in UI: page title **Teaching you the language**, nav label **Language**.

## The core design decision: a second, separate model pass

The cleanup model cannot be the teacher.

`cleanup.CleanupRules` (`cleanup-gateway/internal/cleanup/cleanup.go:52`) is
deliberately mechanical: it removes filler, fixes punctuation and clear grammar,
applies the dictionary, and explicitly must **not** paraphrase or improve wording
that is already correct (`…:191-196`). A tone changes voice, but it does not
license a rewrite. So `raw → cleaned` can show *fixes* but can almost never show
*poor word choice*, which is half of what the user asked to learn.

The feature therefore has three artifacts, and the UI must never blur them:

| Artifact | Produced by | Purpose | May it be inserted? |
|---|---|---|---|
| **What you said** (`raw`) | STT (local or cloud) | The evidence. Includes ASR mistakes and your real language. | Already happened |
| **What SunoFlow wrote** (`cleaned`) | existing `/cleanup` | The conservative, tone-aware text that was pasted. | Yes — it already was |
| **A clearer way** (`improved`) | **new teacher pass** | A tone-aware rewrite that says the same thing better. | No, unless the user explicitly copies it |

The teacher pass is a second Gemini call with its own prompt, rules, and model
seam. It runs **after** the cleanup response is written, in the gateway, so it
never sits on the dictation's critical path.

### Do not teach transcription noise

The raw transcript contains mistakes the user did not make: misheard names,
homophones, dropped words from a clipped microphone. Coaching those is wrong and
discouraging. The teacher prompt treats likely ASR artifacts as noise unless the
same construction is clearly the speaker's own. The detail footer says
"Speech recognition can mishear words. Lessons coach your language, not the
microphone." so a bad transcript is never presented as a personal failing.

## What the teacher analyzes

Inputs are already in `handleCleanup` when the response is written
(`cleanup-gateway/internal/server/server.go:291-366`):

- `text` — the trimmed raw transcript.
- `cleaned` — the text the cleanup model returned.
- `tone` — normalized by `cleanup.NormalizeTone`; IDs live in `cleanup/tone.go`.
- `app` — normalized app ID/site/detail; used only for a friendly destination
  label and an analytics category. The window title is not stored.
- `dictionary` — not needed for language coaching; leave it out.
- Screen, screenshot, recent dictations, and cursor context — **never stored**,
  and not needed. A lesson is about language, not what was on screen.

The call is skipped unless all of these hold: cleanup is on, the request has a
UID (a paired account, not a legacy key), `raw != cleaned`, and the raw text is at
least ~40 characters. A cleanup fallback to raw therefore produces no lesson.

### Correction taxonomy

A closed set, shared by the prompt, the Firestore schema, the filters, and
analytics:

| `kind` | Catches | Example |
|---|---|---|
| `grammar` | agreement, articles, tense, prepositions, verb forms | "looking forward to **meet** you" → "**meeting**" |
| `word_choice` | vague or wrong words, misused terms, weak verbs | "the thing with the deploy" → "the deployment failure" |
| `tone` | register mismatch for the chosen voice and destination | "hey can you" in a formal client email |
| `clarity` | rambling, run-ons, buried point, ambiguity | "…and…but…so…" → two sentences |
| `filler` | spoken filler and false starts worth naming as a habit | "I think maybe we should probably" |
| `punctuation` | capitalization and punctuation that changes reading | missing sentence break |

Severity is `minor`, `moderate`, or `major`. A lesson shows **at most three**
issues, ordered by impact — a teacher picks the lesson, not every mark. Filler
and punctuation are usually `minor` and are folded into one issue.

### The teacher's stance

Written once, server-side, in a new `internal/teach` package:

- A coach, not a grader. No scores, no "wrong", no manufactured praise.
- Preserve meaning and facts exactly. If the sentence cannot be improved without
  changing what it says, leave `improved` equal to `cleaned` and say so.
- Judge against the chosen tone. A fragment can be fine in `casual`; it is a
  clarity issue in `formal`. "Kind of" is acceptable in `friendly`, hedging in
  `professional`.
- Ignore likely ASR errors and proper nouns not in the dictionary.
- Abstain. `issues: []` with `verdict: "clear"` is valid; if the cleanup found
  nothing to teach, store no lesson at all.
- Every `quote` must be an exact substring of `raw`; every `replacement` is what
  should stand there. The server validates this before writing anything.
- Respond in the transcript's language. The page chrome stays English in v1.

## Architecture: no new public route

The teacher runs as a background job inside the gateway, fed by `/cleanup`.

```mermaid
flowchart LR
  A[App] --> B[Sidecar /transcribe]
  B --> C[Gateway /cleanup]
  C -->|write response: cleaned| B
  C -->|enqueue job: uid, raw, cleaned, tone, app| Q[Bounded teach queue]
  Q --> W[Teach worker]
  W --> G[Gemini TeachBackend]
  G --> V[Validate lesson]
  V --> F[(Firestore users/uid/lessons)]
  F --> P[site/language.html]
  P -->|Firebase Auth| U[Signed-in owner only]
```

Why this shape:

- **No new route, no sidecar change, no app change.** The gateway already has
  everything; a client-triggered `/teach` would add a round trip, a second
  entitlement check, and a monolith/split sidecar change for no user-visible
  benefit.
- **No added latency.** The cleanup response is written first; the job gets a
  detached context (`context.WithoutCancel`) with its own 20s timeout.
- **Bounded and droppable.** A small worker pool and a bounded queue mean a
  provider slowdown can never grow goroutines without limit. When the queue is
  full, the lesson is dropped; dictation is unaffected.
- **Web reads Firestore directly**, using the user's Firebase Auth session. No
  new API endpoint, no device key in the browser.

### Gateway work (`cleanup-gateway/`)

| Area | Work |
|---|---|
| `internal/teach/teach.go` | System prompt, tone-aware builder, JSON schema structs, strict validation, length caps. Server-owned like `cleanup`; clients send data only. |
| `internal/teach/queue.go` | Bounded job queue + workers. Job carries UID and the raw/cleaned/tone/app fields; enqueue is non-blocking and drops on full. Graceful drain on shutdown. |
| `internal/teach/store.go` | `LessonStore` interface + Firestore implementation: `Set` with a deterministic doc ID, `Increment("count")`, `updatedAt`, `expiresAt`; reads the pause preference. |
| `internal/backend/backend.go` | New optional `TeachBackend` seam: `Teach(ctx, prompt) (string, error)`, mirroring `ControlBackend`/`TryonBackend`. |
| `internal/backend/gemini.go` | `GeminiBackend.Teach`: one `generateContent` call using a single function tool with a declared schema (the proven `PlanAction` pattern). Separate `TEACH_MODEL`, `TEACH_THINKING_LEVEL`, `TEACH_TIMEOUT`; default `gemini-3-flash-preview`, `low`, 20s. |
| `internal/server/server.go` | After `writeJSON` in `handleCleanup`, if eligible, build a job and enqueue it. The response shape is unchanged. |
| `internal/ratelimit/teach.go` + `internal/store/store.go` | Per-account daily cap and a `teach_usage` table, following `ReserveSTTUsage`. Suggested 50/day, 100 hard/day. The cap only suppresses lessons; it never affects dictation. |
| `internal/config/config.go` | `TEACH_ENABLED`, `TEACH_MODEL`, `TEACH_THINKING_LEVEL`, `TEACH_TIMEOUT`, `TEACH_RETENTION_DAYS`, quota and worker knobs. |
| `cmd/gateway/main.go` | Construct the Firestore-backed store and queue, pass them to `Server`, start/stop workers. Reuse the same Firestore credentials/project as `account.New`; do not introduce a second credential path. |
| Analytics | `teach` event with counts/flags only: issue counts by kind, verdict, latency, tone, app category, outcome. Never text. |

### Firestore shape

`users/{uid}/lessons/{lessonID}` — readable and deletable by the owner, writable
only by the gateway's Admin SDK:

```json
{
  "raw": "i think maybe the deploy is kind of broken",
  "cleaned": "I think maybe the deploy is kind of broken.",
  "improved": "The deploy is broken — can someone take a look when they get a chance?",
  "tone": "professional",
  "app": "slack",
  "language": "en",
  "verdict": "needs_work",
  "headline": "Cut the hedges and name the problem",
  "summary": "A greeting, two hedges, and a vague “kind of” made a real outage sound like a maybe.",
  "issues": [
    { "kind": "tone", "severity": "moderate", "quote": "i think maybe",
      "replacement": "", "explanation": "…", "rule": "hedging" }
  ],
  "focus": { "pattern": "hedging", "note": "Third time since Monday. …" },
  "seen": false,
  "learned": false,
  "count": 3,
  "createdAt": "<server timestamp>",
  "updatedAt": "<server timestamp>",
  "expiresAt": "<now + 90d>"
}
```

- `lessonID = sha256(raw + "\n" + cleaned + "\n" + tone)` so the same sentence in
  the same voice aggregates (`count`) instead of piling up duplicates. The detail
  shows the latest copy; the count is evidence of a repeated habit.
- `users/{uid}/languagePrefs/settings { enabled: bool }` — written by the owner
  from the web page (`Pause lessons`), read by the gateway worker with a short
  cache. Missing means enabled.
- `users/{uid}/devices/*` is unchanged.
- Query for the page: `collection(db, "users", uid, "lessons")`,
  `orderBy("updatedAt", "desc")`, `limit(100)`. No composite index is required.
- **Retention:** Firestore TTL policy on `expiresAt`, default 90 days
  (`TEACH_RETENTION_DAYS`). The page states the retention and offers
  "Delete all lessons", which batch-deletes the owner's docs.

Rules addition (`firestore.rules`):

```
match /users/{uid}/lessons/{lessonId} {
  allow read, delete: if isOwner(uid);
  allow create, update: if false;
}
match /users/{uid}/languagePrefs/{docId} {
  allow read, write: if isOwner(uid);
}
```

### Server-side validation (non-negotiable)

Before the worker writes a lesson:

1. `quote` must occur in `raw`; otherwise the issue is dropped.
2. `kind` and `severity` must be in the closed sets; unknown values are dropped.
3. At most 3 issues; `headline` ≤ 120 chars; `summary`/`explanation` ≤ 400 chars;
   `improved` ≤ 2.5× the raw length and non-empty.
4. If every issue is dropped, store nothing. A `"clear"` verdict is not a lesson.
5. The model response is JSON-parsed strictly. No partial JSON reaches Firestore.
6. On provider failure, parse failure, or Firestore failure: one Sentry capture,
   one analytics outcome, no retry. The next dictation is a fresh chance.

### Web work (`site/`)

| Area | Work |
|---|---|
| `site/language.html` | New page using the existing dash-bar, `assets/styles.css`, `assets/firebase-init.js`, and the same auth gate as `dashboard.html`. `onAuthStateChanged` → redirect to `login.html`; `onSnapshot` the lessons query. |
| `site/dashboard.html` | Add a small `Account / Language` nav in the dash bar (Language current on the new page). No change to the billing or device sections. |
| `site/assets/styles.css` | Add the language page classes beneath the dashboard block, reusing the existing tokens (`--paper`, `--canvas`, `--sand`, `--ink`, `--body`, `--faint`, `--line`, `--line-2`, `--accent`, `--accent-wash`, radii 8/14/20). |
| Copy/actions | Copy a clearer version, mark learned (client-side only in v1), filter by kind, pause/resume teaching (writes `languagePrefs/settings`), delete all lessons (batch delete). |
| No new JS bundle | Follow the existing page pattern: an inline `<script type="module">` importing the Firebase SDK from gstatic, as `dashboard.html` already does. |

### App and sidecars

**No changes in v1.** This is the payoff of choosing the web dashboard and the
gateway-side trigger. The app continues to dictate, paste, and learn corrections
exactly as today. A later phase can add an in-app note or toggle; the web page is
the control surface for now.

## The screen

`site/language.html`, inside the account dashboard shell.

### Anatomy (top to bottom)

1. **Dash bar** — wordmark, `Account / Language` nav, email/avatar, sign out.
2. **Header** — kicker `LANGUAGE`, h1 **Teaching you the language**, sub "What
   your dictation is quietly teaching you. Lessons are private to your account."
3. **Week strip** — flat figures separated by hairlines: lessons this week,
   patterns, days learning, repeated moments. Nothing scored.
4. **This week's focus** — an accent-wash panel: the top recurring pattern, a
   short encouraging note, and a small day-by-day bar strip. Computed client-side
   from the lessons in the current window.
5. **Toolbar** — filter pills: All · Grammar · Word choice · Tone · Clarity ·
   Filler. Right side: `Unseen only` and `Pause lessons`.
6. **Master/detail** — 360px list + flexible detail. The list is grouped by Today
   / Yesterday / Earlier and is sticky on tall screens; the detail scrolls with
   the page.
7. **Lesson detail** —
   - meta: app + destination + time + tone + language; verdict ("2 notes").
   - **What you said** — raw text with each issue's exact span underlined and
     numbered; clicking a number scrolls to its note.
   - **What SunoFlow wrote** — the inserted text, labeled with the destination;
     a hint explains that the polish is deliberately light.
   - **A clearer way** — the improved sentence on accent-wash with a 2px accent
     rule, plus `Copy this version`. Never inserted automatically.
   - **Why** — numbered teacher notes with kind, rule, quote → replacement, and
     one or two sentences of explanation.
   - **Pattern** — only when the rule recurs; links to the filtered list.
   - Footer: ASR caveat + retention ("Lessons stay in your account and expire
     after 90 days.") + `Delete all lessons`.
8. **Practice (phase 2, preview in the mockup)** — rewrite the sentence, then
   compare with the clearer version and a three-question self-check. No grading.

### States

- **Loading** — existing skeleton treatment while auth/Firestore resolves.
- **Empty** — "Your first lesson appears after a dictation where SunoFlow had
  something to teach. Keep talking." A sample lesson link is optional.
- **Unseen** — a small accent dot; selecting clears it locally (`seen` is stored
  on the document via a future API; v1 keeps it in `localStorage` because the
  browser cannot write lesson docs).
- **Paused** — the focus band is replaced by "Lessons are paused. Resume in this
  page." and no new lessons are generated.
- **Error** — one hairline row: "Couldn't load your lessons just now." with a
  reload action. Auth failure redirects to login.

### Visual rules

Use the site's own design system, not a new one: one 1100px shell, paper `#fff`,
canvas `#faf9f7`, sand `#f4f2ee`, ink `#14141a`, body `#5b5b67`, faint `#8d8d99`,
hairlines `#e7e5e0` / `#d9d6cf`, accent `#4f49b5` / wash `#f2f1fa`, radii 8/14/20.
Accent is rationed to selection, the focus panel, the improved sentence's rule,
and the single filled action. No new palette, no dark mode (the site is
light-only). Responsive: the grid collapses to one column at 900px; the list
becomes the index and the detail appears below.

## Privacy and trust

This is now a **server-stored** feature, and the plan should say so plainly:

- Lessons live in the signed-in user's own Firestore subtree. Only that user can
  read or delete them; only the gateway's Admin SDK can write them.
- Stored: `raw`, `cleaned`, `improved`, issues, tone, app ID, language, timestamps,
  expiry, seen/learned/count. Not stored: audio, screen OCR, screenshots, cursor
  context, recent dictations, dictionary entries, or the focused window title.
- Retention is 90 days by default via Firestore TTL; the page shows the policy and
  offers delete-all.
- Analytics still receives **no text** — only counts, kinds, tone, app category,
  latency, and outcome, matching `internal/analytics/analytics.go:11`.
- The page is the disclosure surface: "Lessons are private to your account and
  expire after 90 days." The `Pause lessons` control is one click.
- The app sends the text to the gateway anyway for cleanup. Teaching adds model
  work and a user-scoped write, not a new third-party recipient (Gemini already
  processes the cleanup text). Still, the shift from "never stored" to "stored
  for 90 days" deserves an explicit review before shipping; it is the main
  trade-off of the web-dashboard choice.

## Cost, quota, and failure modes

- One extra `gemini-3-flash-preview` call at low thinking per qualifying
  dictation. Dictations whose cleanup changed nothing are skipped locally with no
  call. A short dictation (<40 chars) is skipped as not worth a lesson.
- Caps: per-account 50/day, 100 hard/day (tunable), plus a bounded queue and a
  small worker pool. Drop, don't queue, under load.
- Provider, parse, or Firestore failure: no lesson, no retry, one Sentry capture,
  one analytics outcome. The next dictation is unaffected.
- A gateway restart loses queued lessons; that is acceptable and is recorded in
  the analytics outcome, not retried.
- Firestore cost is one write per lesson plus occasional increments. Reading the
  pause preference is cached in the worker for ~60s per UID.
- The `/cleanup` response is written before enqueue, so no user-perceived latency.

## Build order

**Phase 0 — plan + mockup.** Done in this turn.

**Phase 1 — the loop.**
1. `internal/teach`: prompt, schema structs, validation, tests.
2. `TeachBackend` + `GeminiBackend.Teach`, config seams.
3. Queue, Firestore `LessonStore`, pause-pref read, usage table + limiter.
4. Wire into `handleCleanup` after `writeJSON`; start workers in `main`.
5. Firestore rules, TTL policy, retention/deploy note.
6. `site/language.html` + dashboard nav link + styles; auth gate, query, stats,
   focus, filters, detail, copy, pause, delete-all, empty/loading states.
7. Verify end to end with a real paired device.

**Phase 2 — the learning loop.** Practice mode, seen/learned persisted (needs a
small owner-write API or callable), pattern history across weeks, use
`EditLearner` edits as evidence, export lessons (Markdown), tone comparison.

**Phase 3 — reach.** In-app notice/link to the web page; Windows sidecar parity
requires no change (teaching is gateway-side); optionally a Windows-specific
page is unnecessary because the web dashboard is cross-platform.

## Tests that must exist before calling it done

- Prompt invariants: tone section changes with the tone ID; the no-ASR-coaching,
  preserve-meaning, max-three, and abstain rules are present.
- Validation: dropped quote, unknown kind, too many issues, oversized fields,
  unchanged improved with no issues → store nothing.
- Queue: enqueue after response, drop when full, detached context survives the
  request, graceful drain on shutdown, no data race (`go test -race`).
- Firestore store (emulator, following `account_test.go`'s pattern): deterministic
  ID aggregates `count`, `expiresAt` is set, pause pref suppresses writes, TTL field
  is valid.
- Eligibility: cleanup off → no job; raw == cleaned → no job; legacy key (no UID) →
  no job; short text → no job; over daily cap → no job.
- Analytics: event contains no `raw`/`cleaned`/`improved`/quote/explanation.
- Web: auth redirect, empty state, query error, filter, selection, copy, pause,
  delete-all, and the 900px collapse. Manual check in a browser with a real
  signed-in account and one seeded lesson.
- Build: `cd cleanup-gateway && go build ./... && go test ./... && go vet ./...`.

## Remaining decisions

1. **Retention.** Recommendation: 90 days, visible on the page. 30 is safer; 180
   makes the weekly pattern more useful. TTL is one config value.
2. **Toggle placement.** Recommendation: `Pause lessons` on the web page (already
   in the mockup), backed by `languagePrefs/settings`. A matching app toggle can
   come later.
3. **Seen/learned persistence.** v1 can keep these in `localStorage`; phase 2 adds
   an owner-write path (or a callable) so they follow the user across devices.
4. **Consent copy.** Because data is now stored, a one-time line in the page (and
   eventually onboarding) is recommended before the first lesson is generated.

## What this plan deliberately does not do

- Change, replace, or delay the text that gets pasted.
- Add a new app screen, hotkey, popup, or sidecar route in v1.
- Reuse the cleanup prompt for teaching, or the teacher prompt for cleanup.
- Store audio, screenshots, screen OCR, cursor context, or window titles.
- Send lesson text to analytics or to any host other than the model provider and
  the user's own Firestore.
- Add a manual "Analyze" action in v1; the trigger is automatic only.
