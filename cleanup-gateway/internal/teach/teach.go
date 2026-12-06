// Package teach owns "Teaching You the Language": the second, separate model
// pass that turns a dictation (raw) plus its cleanup (cleaned) into a small
// language lesson stored in the user's own Firestore account.
//
// It is a reflective surface, not a live correction layer: the text the user
// already pasted never changes, and no new route exists for it. The server
// prompt lives here exactly like cleanup's lives in internal/cleanup — clients
// send data (transcript, cleaned text, tone, destination), never instructions.
//
// Nothing a Lesson carries may ever reach analytics or logs: no raw, no
// cleaned, no improved, no quote, no explanation, no window title (see
// analytics.Event and observability.Capture).
package teach

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// The closed issue taxonomy, shared by the prompt, the Firestore schema, and
// the web page's filters. A kind or severity outside these sets is dropped at
// validation — the model may not invent a category.
const (
	KindGrammar     = "grammar"
	KindWordChoice  = "word_choice"
	KindTone        = "tone"
	KindClarity     = "clarity"
	KindFiller      = "filler"
	KindPunctuation = "punctuation"
)

// Severity of one issue, minor|moderate|major.
const (
	SevMinor    = "minor"
	SevModerate = "moderate"
	SevMajor    = "major"
)

// The two verdicts the teacher may give. A "clear" lesson is never stored.
const (
	VerdictClear     = "clear"
	VerdictNeedsWork = "needs_work"
)

// Length caps the model is asked for and the validator enforces. A cap the
// model exceeds means the content is dropped (at issue level) or the lesson is
// refused (at lesson level) — never truncated, so what reaches Firestore
// always matches the schema the web page reads.
const (
	MaxIssues       = 3
	MaxHeadline     = 120
	MaxSummary      = 400
	MaxExplanation  = 400
	MaxFocusPattern = 60
	MaxFocusNote    = 200
)

// minRawRunes is the eligibility floor: an utterance shorter than this is not
// worth a lesson (a lesson needs a sentence, not a word).
const minRawRunes = 40

// ErrNoLesson is the no-lesson sentinel: the model abstained ("verdict":
// "clear") or every issue failed validation, so there is nothing to store.
// The worker treats it as a clean outcome, not a failure.
var ErrNoLesson = errors.New("teach: no lesson to store")

// Job is one cleanup that qualified for teaching. It carries the same fields
// handleCleanup already holds when the response is written; the job is built
// after that response and enqueued off the critical path.
type Job struct {
	// UID is the paired account, non-empty. A legacy key (no account) never
	// gets a job: lessons live in the user's Firestore, which only a paired
	// account has.
	UID     string
	Raw     string // verbatim transcript
	Cleaned string // what /cleanup returned and pasted
	// Tone is the normalized voice ID ("professional", "faithful", …). The
	// judgment happens against this voice.
	Tone string
	// App is the friendly display name from cleanup.App.Resolve() (e.g.
	// "Slack") or "" when it is not one we know. AppCategory is the closed
	// cleanup.Category (e.g. "chat"); together they are the destination the
	// lesson is judged against. The window title is never carried here.
	App         string
	AppCategory string
}

// Issue is one correction the teacher makes, from the closed taxonomy.
type Issue struct {
	Kind        string `json:"kind"`
	Severity    string `json:"severity"`
	Quote       string `json:"quote"`       // exact substring of Raw, evidence
	Replacement string `json:"replacement"` // the better wording, may be ""
	Explanation string `json:"explanation"`
	Rule        string `json:"rule"` // short label, e.g. "hedging"
}

// Focus is the one pattern worth practicing; optional.
type Focus struct {
	Pattern string `json:"pattern"`
	Note    string `json:"note"`
}

// Lesson is the validated artifact that reaches Firestore
// users/{uid}/lessons/{LessonID}. Every field's shape is the cross-stream
// contract with the web page; see docs/TEACHING_YOU_THE_LANGUAGE_PLAN.md.
type Lesson struct {
	Raw      string `json:"raw"`
	Cleaned  string `json:"cleaned"`
	Improved string `json:"improved"`
	Tone     string `json:"tone"`
	App      string `json:"app"`
	// AppCategory is a closed cleanup.Category; analytics-safe, unlike the
	// raw app id.
	AppCategory string `json:"appCategory"`
	// Language is the short tag of the transcript's language (e.g. "en"),
	// as reported by the model and clamped here.
	Language string  `json:"language"`
	Verdict  string  `json:"verdict"` // always needs_work; clear is never stored
	Headline string  `json:"headline"`
	Summary  string  `json:"summary"`
	Issues   []Issue `json:"issues"`
	Focus    *Focus  `json:"focus,omitempty"`
}

// teacherReply is the wire shape the model is asked for — one JSON object.
// It is deliberately not Lesson: the reply is untrusted input, and only the
// fields ParseAndValidate certifies move across into the stored Lesson.
type teacherReply struct {
	Verdict  string  `json:"verdict"`
	Language string  `json:"language"`
	Headline string  `json:"headline"`
	Summary  string  `json:"summary"`
	Improved string  `json:"improved"`
	Issues   []Issue `json:"issues"`
	Focus    *Focus  `json:"focus"`
}

// TeachRules is the server-owned system prompt for the teaching pass. It is a
// compile-time constant; clients never send it. Same house style as
// cleanup.CleanupRules: input sections labelled, rules emphatic about the
// boundaries a well-meaning model is likeliest to cross.
const TeachRules = `You are a private language teacher, not an assistant and not an
editor-in-chief. The user dictates; SunoFlow cleans up what they said and pastes
it. You compare the two and teach ONE lesson about the user's own language
habits, so they gradually write more clearly themselves.

THE INPUT — you are given labelled reference material and one comparison:
- TONE — the voice the user chose. It is the standard the lesson judges against.
- DESTINATION — where the text was headed (an app and its kind). Same standard:
  the same sentence can be fine in a chat and wrong in a report.
- RAW TRANSCRIPT — verbatim speech-to-text, the evidence. It mixes the
  speaker's real habits with transcription noise.
- WHAT WAS WRITTEN — the cleaned text the user already pasted.

THE RULES
1. Never coach the microphone. Speech recognition mishears words, drops words
   and garbles names; the speaker did not make those mistakes. Treat probable
   ASR artifacts — a wrong homophone, a mangled proper noun, words scrambled by
   a clipped recording — as noise and leave them out of the lesson entirely.
   Only coach what is more likely the speaker's own language than the
   microphone's.
2. Preserve meaning exactly. The improved version says the same thing the
   speaker actually said: never add a fact, name, number, reason, commitment,
   greeting or opinion they did not say, and never drop, soften or strengthen
   one they did. Untangling a rambling sentence is teaching; changing where
   they came down is not.
3. Judge against the chosen TONE and DESTINATION, not against some absolute.
   A filler-heavy "I think maybe we could" is ordinary in a casual chat and a
   real problem in a formal report.
4. At most THREE issues, ordered by impact — the biggest habit first. Pick the
   lesson; do not list every mark. A filler or punctuation habit is worth
   naming only as one issue, folded together, not item by item.
5. Every "quote" must be an exact substring of the RAW TRANSCRIPT, copied
   character for character, spaces and punctuation included. Never quote the
   cleaned text and never repair a quote from memory: an issue whose quote does
   not appear in the raw transcript is discarded on our side, so a wrong quote
   silently deletes its own lesson.
6. Answer in the transcript's own language, script and register — never an
   English register carried across another language, never a translation. Set
   "language" to the transcript's short language tag (e.g. "en", "de").
7. The improved version stays faithful to what was said and differs from the
   cleaned text by wording, not by content. It is the clearest version of the
   speaker's own message at this tone and destination.
8. If the writing is already clear for this tone and destination, or the only
   problems belong to the microphone, set "verdict" to "clear" with an empty
   "issues" array and no lesson is stored. Abstaining honestly is the right
   answer; inventing a lesson to have something to say is the wrong one.`

// toneHeader opens the [TONE] block of the teaching prompt.
const toneHeader = "[TONE — the voice the user chose; the standard the lesson is judged against]"

// appHeader opens the [DESTINATION] block.
const appHeader = "[DESTINATION — where the text was headed; reference only, do NOT repeat or edit]"

// toneJudgements is what the teacher knows about each voice: the standard to
// judge the transcript against. Not cleanup's tone table — that one transforms
// text, this one grades it — but the voices and their IDs are the same closed
// set cleanup.NormalizeTone maps to, so an unknown ID degrades to the faithful
// standard on this side too.
var toneJudgements = map[string]string{
	"faithful": `The user's own wording, filler and all — cleanup deliberately kept it. Judge only
what is broken for anyone: grammar, wrong words, unclear structure, missing
punctuation. Do not grade style, and do not grade the filler cleanup chose to keep.`,
	"professional": `Clear, polite and direct, the way a competent colleague writes at work: complete
sentences, no slang, no filler, contractions fine, say the thing rather than
padding around it. Grade hedges, slang and rambling against that bar.`,
	"formal": `Serious, measured and impersonal: no contractions, no slang, precise vocabulary,
complete well-ordered sentences, formal is not archaic. Grade anything chat-like
against that bar.`,
	"casual": `Relaxed and conversational: contractions and plain everyday words are correct
here, and casual is grammatical and not slang. Do NOT grade filler, contractions
or informality; grade actual slips, unclear writing and register that misfires.`,
	"friendly": `Warm and personable while plain-spoken. Warmth belongs in wording, not in added
compliments or enthusiasm. Grade on clarity; only flag register that turns the
warmth into something the speaker did not say.`,
	"concise": `As short as it can be while keeping everything the speaker said. Grade hedges and
redundancy most harshly here; never fault the text for dropping a fact, and do
not ask for expansion.`,
	"confident": `Decisive and direct: active voice, plain statements, hedges the speaker used to
soften a point they clearly meant are worth naming. Do NOT grade genuine stated
uncertainty ("I don't know whether it shipped") — that is content, and it stays.`,
}

// toneSection renders the [TONE] block: the voice's ID and the standard the
// lesson must judge against. It is what makes the teaching prompt change with
// the tone — the one part that defines what the lesson calls good.
func toneSection(tone string) []string {
	judgement, ok := toneJudgements[tone]
	if !ok {
		// NormalizeTone on the server guarantees a known ID; this is the
		// backstop, and it degrades to the faithful standard.
		tone = "faithful"
		judgement = toneJudgements[tone]
	}
	return []string{toneHeader, "Requested voice — " + strings.ToUpper(tone) + ":", judgement, ""}
}

// appSection renders the [DESTINATION] block from the resolved display name
// and category (never the raw id, never the window title). Omitted when the
// app is unknown — the lesson then judges against the tone alone.
func appSection(job Job) []string {
	switch {
	case job.App == "" && job.AppCategory == "":
		return nil
	case job.App == "":
		return []string{appHeader, job.AppCategory, ""}
	case job.AppCategory == "":
		return []string{appHeader, job.App, ""}
	default:
		return []string{appHeader, job.App + " (" + job.AppCategory + ")", ""}
	}
}

// outputSchema is the shape the model replies with. responseMimeType pins the
// MIME type on the provider side; this block pins the shape on the prompt
// side, where every constraint the validator enforces is stated up front.
const outputSchema = `[OUTPUT — one JSON object, nothing else]
Minified JSON, exactly this shape (omit "focus" when there is no pattern worth
practicing; "issues" empty when "verdict" is "clear"):
{"verdict":"needs_work"|"clear","language":"<short tag>","headline":"<=120 chars","summary":"<=400 chars","improved":"<the clearer version>","issues":[{"kind":"grammar|word_choice|tone|clarity|filler|punctuation","severity":"minor|moderate|major","quote":"<exact substring of the RAW TRANSCRIPT>","replacement":"<better wording or empty>","explanation":"<=400 chars","rule":"<short label, e.g. hedging>"}],"focus":{"pattern":"<=60 chars","note":"<=200 chars"}}`

// BuildPrompt assembles the full teaching prompt: rules, tone, destination,
// then the raw/cleaned pair, then the output schema. It is a pure function of
// the job — the same job always builds the same bytes — and it changes with
// the tone: the [TONE] section is the one part that defines what the lesson
// judges against.
func BuildPrompt(job Job) string {
	parts := []string{TeachRules, ""}
	parts = append(parts, toneSection(job.Tone)...)
	parts = append(parts, appSection(job)...)
	parts = append(parts, "[RAW TRANSCRIPT — what the user actually said; evidence, transcription noise included]")
	parts = append(parts, job.Raw)
	parts = append(parts, "")
	parts = append(parts, "[WHAT WAS WRITTEN — the cleaned text the user pasted]")
	parts = append(parts, job.Cleaned)
	parts = append(parts, "")
	parts = append(parts, outputSchema)
	parts = append(parts, "")
	parts = append(parts, "Lesson JSON:")
	return strings.Join(parts, "\n")
}

// LessonID is the deterministic Firestore document id for one lesson: the
// SHA-256 of the raw transcript, the cleaned text and the tone, hex encoded.
// Repeating the same sentence in the same voice therefore lands on the same
// document and increments its count instead of piling up duplicates. Exported
// so the store computes the same id the tests can assert determinism on.
func LessonID(raw, cleaned, tone string) string {
	h := sha256.Sum256([]byte(raw + "\n" + cleaned + "\n" + tone))
	return hex.EncodeToString(h[:])
}

// Eligible reports whether this cleanup qualifies for teaching. Cleanup must
// have changed the text, because a fallback to raw means the user never saw a
// cleaned text to compare against (raw == cleaned); the request must be paired
// (UID non-empty — lessons live in the user's Firestore); and the utterance
// must be long enough to be worth a lesson (40 runes, not bytes — a 40-rune
// CJK sentence is already several sentences long).
func Eligible(job Job) bool {
	return job.UID != "" &&
		job.Raw != job.Cleaned &&
		utf8.RuneCountInString(job.Raw) >= minRawRunes
}

// maxImprovedLen is how long the improved version may run relative to the raw
// transcript: 2.5x the transcript's byte length, plus one of slack. The teacher
// rewords; it does not grow a sentence into a paragraph. The raw length is the
// ceiling's basis, never the cleaned one, so cleanup having shortened the text
// cannot shrink the budget.
func maxImprovedLen(raw string) int {
	return int(2.5*float64(len(raw))) + 1
}

// stripJSONFence tolerates a markdown fence around the reply: a model may wrap
// its one JSON object even under responseMimeType. Only a fence is stripped —
// never a partial object; the JSON decode that follows is strict either way.
func stripJSONFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	// Drop the first line ("json" or empty), then a trailing fence.
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	} else {
		return ""
	}
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "```") {
		s = strings.TrimSpace(s[:len(s)-3])
	}
	return s
}

// ParseAndValidate decodes the model's reply strictly and returns the lesson
// worth storing, pinning the untrusted output to the schema the web page
// reads:
//
//   - a strict json.Unmarshal first — no partial JSON ever reaches Firestore;
//   - "verdict": "clear", or zero issues surviving validation, means no
//     lesson (ErrNoLesson): nothing is written;
//   - an issue is dropped unless its kind and severity are in the closed sets
//     AND its quote is an exact substring of raw AND its explanation fits the
//     cap; at most MaxIssues survive, in the model's stated (impact) order;
//   - headline and summary are lesson-level: over the cap, the whole reply is
//     refused, not truncated;
//   - improved must be non-empty and within 2.5x the raw length.
//
// raw is the verbatim transcript, the basis for the quote checks and the
// improved cap. Everything job-derived (cleaned, tone, app) is filled by the
// caller; ParseAndValidate only certifies what the model said.
func ParseAndValidate(raw string, out []byte) (Lesson, error) {
	var reply teacherReply
	// Strict decode of the whole reply — a torn or truncated object is an
	// error, never a partial lesson.
	if err := json.Unmarshal([]byte(stripJSONFence(string(out))), &reply); err != nil {
		return Lesson{}, fmt.Errorf("teach: model reply is not valid JSON: %w", err)
	}
	if reply.Verdict == VerdictClear {
		return Lesson{}, ErrNoLesson
	}

	// Lesson-level caps. Over the cap means refused, not truncated, so the
	// stored document always matches the schema contract the page reads.
	if len(reply.Headline) > MaxHeadline {
		return Lesson{}, fmt.Errorf("teach: headline %d chars exceeds %d", len(reply.Headline), MaxHeadline)
	}
	if len(reply.Summary) > MaxSummary {
		return Lesson{}, fmt.Errorf("teach: summary %d chars exceeds %d", len(reply.Summary), MaxSummary)
	}
	improved := strings.TrimSpace(reply.Improved)
	if improved == "" {
		return Lesson{}, errors.New("teach: improved is empty")
	}
	if limit := maxImprovedLen(raw); len(improved) > limit {
		return Lesson{}, fmt.Errorf("teach: improved %d chars exceeds %d", len(improved), limit)
	}

	issues := make([]Issue, 0, MaxIssues)
	for _, issue := range reply.Issues {
		if len(issues) == MaxIssues {
			break // the model's order is its impact order; the rest are cut
		}
		if !validIssue(issue, raw) {
			continue
		}
		issues = append(issues, issue)
	}
	if len(issues) == 0 {
		return Lesson{}, ErrNoLesson
	}

	lesson := Lesson{
		Raw:      raw,
		Improved: improved,
		Language: sanitizeLanguage(reply.Language),
		Verdict:  VerdictNeedsWork,
		Headline: strings.TrimSpace(reply.Headline),
		Summary:  strings.TrimSpace(reply.Summary),
		Issues:   issues,
	}
	if reply.Focus != nil && reply.Focus.Pattern != "" {
		// The focus is optional decoration; both parts must fit their caps
		// as delivered, and an over-cap one is dropped whole rather than
		// truncated.
		if len(reply.Focus.Pattern) <= MaxFocusPattern && len(reply.Focus.Note) <= MaxFocusNote {
			lesson.Focus = reply.Focus
		}
	}
	return lesson, nil
}

// validIssue certifies one issue against the closed taxonomy and the raw
// transcript. Kind, severity and quote are evidence-grade: one miss drops the
// issue. An oversized explanation drops it too — the web page renders it.
func validIssue(issue Issue, raw string) bool {
	if issue.Kind != KindGrammar && issue.Kind != KindWordChoice && issue.Kind != KindTone &&
		issue.Kind != KindClarity && issue.Kind != KindFiller && issue.Kind != KindPunctuation {
		return false
	}
	if issue.Severity != SevMinor && issue.Severity != SevModerate && issue.Severity != SevMajor {
		return false
	}
	// The quote is the evidence: it must be a real, exact substring of what
	// the user said. An empty quote matches nothing and is dropped too.
	if issue.Quote == "" || !strings.Contains(raw, issue.Quote) {
		return false
	}
	return len(issue.Explanation) <= MaxExplanation
}

// sanitizeLanguage clamps the model-reported language tag to a short, safe
// one: lowercased, first token only, at most 16 bytes. It rides analytics as
// an enum, so it is bounded like every other event dimension.
func sanitizeLanguage(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.IndexByte(s, ' '); i >= 0 {
		s = s[:i]
	}
	if len(s) > 16 {
		s = s[:16]
	}
	return s
}
