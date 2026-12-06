package teach

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// longRaw is a fixture raw transcript long enough to pass Eligible (41 runes)
// and long enough that a sane improved version fits the 2.5x budget.
const longRaw = "i think maybe the deploy is kind of broken and i was just " +
	"wondering if someone could take a look when they get a chance"

// validReply returns a model reply that survives ParseAndValidate for longRaw,
// with the mutation applied so a table can derive its case from one baseline.
func validReplyFor(raw string, mutate func(*teacherReply)) []byte {
	reply := teacherReply{
		Verdict:  VerdictNeedsWork,
		Language: "en",
		Headline: "Cut the hedges and name the problem",
		Summary:  "Two hedges and a vague “kind of” turned a real outage into a maybe.",
		Improved: "The deploy is broken — can someone take a look when they get a chance?",
		Issues: []Issue{{
			Kind:        KindTone,
			Severity:    SevModerate,
			Quote:       "i think maybe",
			Replacement: "",
			Explanation: "Hedges make a real problem sound like a question about mood.",
			Rule:        "hedging",
		}},
		Focus: &Focus{Pattern: "hedging", Note: "Third time this week."},
	}
	if mutate != nil {
		mutate(&reply)
	}
	b, err := json.Marshal(reply)
	if err != nil {
		panic("validReply: " + err.Error())
	}
	return b
}

// validReply is validReplyFor pinned to the shared longRaw fixture.
func validReply(mutate func(*teacherReply)) []byte {
	return validReplyFor(longRaw, mutate)
}

func TestBuildPromptChangesWithTone(t *testing.T) {
	professional := BuildPrompt(Job{Raw: longRaw, Cleaned: strings.ToUpper(longRaw[:1]) + longRaw[1:], Tone: "professional"})
	casual := BuildPrompt(Job{Raw: longRaw, Cleaned: longRaw, Tone: "casual"})
	faithful := BuildPrompt(Job{Raw: longRaw, Cleaned: longRaw})

	if professional == casual {
		t.Fatal("the prompt must change with the tone")
	}
	if !strings.Contains(professional, "PROFESSIONAL") {
		t.Errorf("professional prompt missing its voice label:\n%s", professional)
	}
	if !strings.Contains(casual, "CASUAL") {
		t.Errorf("casual prompt missing its voice label:\n%s", casual)
	}
	// An unknown ID degrades to the faithful standard, the same way
	// cleanup.NormalizeTone does on the request path.
	garbage := BuildPrompt(Job{Raw: longRaw, Cleaned: longRaw, Tone: "shakespearean"})
	if garbage != faithful {
		t.Errorf("unknown tone must degrade to the faithful standard")
	}
	if !strings.Contains(faithful, "FAITHFUL") {
		t.Errorf("faithful prompt missing its voice label:\n%s", faithful)
	}

	// BuildPrompt is a pure function of the job: same job, same bytes.
	if again := BuildPrompt(Job{Raw: longRaw, Cleaned: longRaw, Tone: "casual"}); again != casual {
		t.Error("BuildPrompt must be deterministic for the same job")
	}
}

func TestBuildPromptRulesPresent(t *testing.T) {
	job := Job{Raw: longRaw, Cleaned: "I think maybe the deploy is broken.", Tone: "professional",
		App: "Slack", AppCategory: "chat"}
	prompt := BuildPrompt(job)

	for _, rule := range []struct {
		name    string
		marker  string
		wantAll bool
	}{
		{"no ASR coaching", "Never coach the microphone", true},
		{"no ASR coaching (noise rule)", "ASR artifacts", true},
		{"preserve meaning", "Preserve meaning exactly", true},
		{"max three issues", "At most THREE issues", true},
		{"abstain rule", `"verdict" to "clear"`, true},
		{"exact quote rule", "exact substring of the RAW TRANSCRIPT", true},
		{"respond in transcript language", "own language, script and register", true},
		{"improved stays faithful", "by wording, not by content", true},
		{"raw transcript carried", longRaw, true},
		{"cleaned text carried", job.Cleaned, true},
		{"destination carried", "Slack (chat)", true},
		{"output schema pinned", `"kind":"grammar|word_choice|tone|clarity|filler|punctuation"`, true},
	} {
		if got := strings.Contains(prompt, rule.marker); got != rule.wantAll {
			t.Errorf("prompt %s marker %q: got %v, want %v", rule.name, rule.marker, got, rule.wantAll)
		}
	}
}

func TestLessonID(t *testing.T) {
	first := LessonID(longRaw, "I think the deploy is broken.", "professional")
	again := LessonID(longRaw, "I think the deploy is broken.", "professional")
	if first != again {
		t.Error("LessonID must be deterministic")
	}
	if len(first) != 64 {
		t.Errorf("LessonID should be 64 hex chars, got %d", len(first))
	}
	if other := LessonID(longRaw, "I think the deploy is broken.", "casual"); other == first {
		t.Error("LessonID must differ when the tone differs")
	}
	if other := LessonID(longRaw, "Different cleaned.", "professional"); other == first {
		t.Error("LessonID must differ when the cleaned text differs")
	}
}

func TestEligible(t *testing.T) {
	tests := []struct {
		name string
		job  Job
		want bool
	}{
		{"qualifies", Job{UID: "u1", Raw: longRaw, Cleaned: "cleaned", Tone: "professional"}, true},
		{"raw unchanged (fallback to raw)", Job{UID: "u1", Raw: longRaw, Cleaned: longRaw}, false},
		{"too short", Job{UID: "u1", Raw: "hi there, quick thing", Cleaned: "Hi there, quick thing."}, false},
		{"exactly 40 runes", Job{UID: "u1", Raw: strings.Repeat("a", 40), Cleaned: strings.Repeat("a", 39) + "."}, true},
		{"39 runes", Job{UID: "u1", Raw: strings.Repeat("a", 39), Cleaned: strings.Repeat("a", 38) + "."}, false},
		{"empty uid (legacy key)", Job{UID: "", Raw: longRaw, Cleaned: "cleaned"}, false},
		{"empty raw", Job{UID: "u1", Raw: "", Cleaned: "cleaned"}, false},
	}
	for _, tt := range tests {
		if got := Eligible(tt.job); got != tt.want {
			t.Errorf("Eligible(%s) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestParseAndValidate(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		out  []byte
		// want is the assertion applied to (lesson, err)
		want func(t *testing.T, l Lesson, err error)
	}{
		{
			name: "valid reply passes",
			raw:  longRaw,
			out:  validReply(nil),
			want: func(t *testing.T, l Lesson, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if l.Verdict != VerdictNeedsWork {
					t.Errorf("verdict = %q, want needs_work", l.Verdict)
				}
				if l.Headline != "Cut the hedges and name the problem" ||
					l.Summary == "" || l.Improved == "" || l.Language != "en" {
					t.Errorf("lesson fields not carried: %+v", l)
				}
				if len(l.Issues) != 1 || l.Issues[0].Kind != KindTone || l.Issues[0].Quote != "i think maybe" {
					t.Errorf("issue not carried: %+v", l.Issues)
				}
				if l.Focus == nil || l.Focus.Pattern != "hedging" {
					t.Errorf("focus not carried: %+v", l.Focus)
				}
			},
		},
		{
			name: "markdown fence tolerated",
			raw:  longRaw,
			out:  append(append([]byte("```json\n"), validReply(nil)...), []byte("\n```")...),
			want: func(t *testing.T, l Lesson, err error) {
				if err != nil {
					t.Fatalf("fenced JSON must parse: %v", err)
				}
				if len(l.Issues) != 1 {
					t.Errorf("issues = %d, want 1", len(l.Issues))
				}
			},
		},
		{
			name: "clear verdict means no lesson",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Verdict = VerdictClear }),
			want: func(t *testing.T, l Lesson, err error) {
				if !errors.Is(err, ErrNoLesson) {
					t.Fatalf("want ErrNoLesson, got %v", err)
				}
			},
		},
		{
			name: "no issues means no lesson",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Issues = nil }),
			want: func(t *testing.T, l Lesson, err error) {
				if !errors.Is(err, ErrNoLesson) {
					t.Fatalf("want ErrNoLesson, got %v", err)
				}
			},
		},
		{
			name: "all issues dropped means no lesson",
			raw:  longRaw,
			out: validReply(func(r *teacherReply) {
				for i := range r.Issues {
					r.Issues[i].Quote = "text that is not in the raw transcript at all"
				}
			}),
			want: func(t *testing.T, l Lesson, err error) {
				if !errors.Is(err, ErrNoLesson) {
					t.Fatalf("want ErrNoLesson, got %v", err)
				}
			},
		},
		{
			name: "non-JSON is an error, not an abstention",
			raw:  longRaw,
			out:  []byte("the model answered in prose"),
			want: func(t *testing.T, l Lesson, err error) {
				if err == nil || errors.Is(err, ErrNoLesson) {
					t.Fatalf("want a hard error, got %v", err)
				}
			},
		},
		{
			name: "partial JSON is an error",
			raw:  longRaw,
			out:  []byte(`{"verdict":"needs_work","headline":"Cut`),
			want: func(t *testing.T, l Lesson, err error) {
				if err == nil || errors.Is(err, ErrNoLesson) {
					t.Fatalf("want a hard error, got %v", err)
				}
			},
		},
		{
			name: "quote not in raw is dropped",
			raw:  longRaw,
			out: validReply(func(r *teacherReply) {
				r.Issues[0].Quote = "I think maybe" // cleaned casing, not the raw's
			}),
			want: func(t *testing.T, l Lesson, err error) {
				if !errors.Is(err, ErrNoLesson) {
					t.Fatalf("want ErrNoLesson once the only issue is dropped, got %v", err)
				}
			},
		},
		{
			name: "unknown kind is dropped",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Issues[0].Kind = "spelling" }),
			want: func(t *testing.T, l Lesson, err error) {
				if !errors.Is(err, ErrNoLesson) {
					t.Fatalf("want ErrNoLesson once the only issue is dropped, got %v", err)
				}
			},
		},
		{
			name: "unknown severity is dropped",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Issues[0].Severity = "catastrophic" }),
			want: func(t *testing.T, l Lesson, err error) {
				if !errors.Is(err, ErrNoLesson) {
					t.Fatalf("want ErrNoLesson once the only issue is dropped, got %v", err)
				}
			},
		},
		{
			name: "over-cap explanation is dropped",
			raw:  longRaw,
			out: validReply(func(r *teacherReply) {
				r.Issues[0].Explanation = strings.Repeat("x", MaxExplanation+1)
			}),
			want: func(t *testing.T, l Lesson, err error) {
				if !errors.Is(err, ErrNoLesson) {
					t.Fatalf("want ErrNoLesson once the only issue is dropped, got %v", err)
				}
			},
		},
		{
			name: "at most three issues survive",
			raw:  longRaw,
			out: validReply(func(r *teacherReply) {
				r.Issues = nil
				for i := 0; i < 5; i++ {
					r.Issues = append(r.Issues, Issue{
						Kind: KindGrammar, Severity: SevMinor,
						Quote: "the deploy", Explanation: "ok", Rule: "n",
					})
				}
			}),
			want: func(t *testing.T, l Lesson, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(l.Issues) != MaxIssues {
					t.Fatalf("issues = %d, want %d", len(l.Issues), MaxIssues)
				}
				// The model's order is its impact order: first three kept.
				if l.Issues[0].Quote != "the deploy" || l.Issues[2].Rule != "n" {
					t.Errorf("survivors are not the model's first three: %+v", l.Issues)
				}
			},
		},
		{
			name: "invalid ones are dropped, valid ones kept",
			raw:  longRaw,
			out: validReply(func(r *teacherReply) {
				r.Issues = append(r.Issues,
					Issue{Kind: "made_up", Severity: SevMinor, Quote: "whatever", Explanation: "x"},
					Issue{Kind: KindClarity, Severity: SevMajor, Quote: "not a substring of raw", Explanation: "x"},
					Issue{Kind: KindClarity, Severity: SevMajor, Quote: "wondering if someone", Explanation: "ok"},
				)
			}),
			want: func(t *testing.T, l Lesson, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(l.Issues) != 2 { // tone (original) + clarity (survivor)
					t.Fatalf("issues = %d, want 2: %+v", len(l.Issues), l.Issues)
				}
				if l.Issues[1].Quote != "wondering if someone" {
					t.Errorf("survivor is not the valid one: %+v", l.Issues[1])
				}
			},
		},
		{
			name: "over-cap headline refuses the lesson",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Headline = strings.Repeat("h", MaxHeadline+1) }),
			want: func(t *testing.T, l Lesson, err error) {
				if err == nil || errors.Is(err, ErrNoLesson) {
					t.Fatalf("want a hard error, got %v", err)
				}
			},
		},
		{
			name: "over-cap summary refuses the lesson",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Summary = strings.Repeat("s", MaxSummary+1) }),
			want: func(t *testing.T, l Lesson, err error) {
				if err == nil || errors.Is(err, ErrNoLesson) {
					t.Fatalf("want a hard error, got %v", err)
				}
			},
		},
		{
			name: "empty improved refuses the lesson",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Improved = "   " }),
			want: func(t *testing.T, l Lesson, err error) {
				if err == nil || errors.Is(err, ErrNoLesson) {
					t.Fatalf("want a hard error, got %v", err)
				}
			},
		},
		{
			name: "improved over 2.5x raw refuses the lesson",
			raw:  strings.Repeat("a", 40), // 100 bytes → limit 101
			out: validReply(func(r *teacherReply) {
				r.Improved = strings.Repeat("b", 102)
			}),
			want: func(t *testing.T, l Lesson, err error) {
				if err == nil || errors.Is(err, ErrNoLesson) {
					t.Fatalf("want a hard error, got %v", err)
				}
			},
		},
		{
			name: "improved exactly at the limit passes",
			raw:  strings.Repeat("a", 40), // 100 bytes → limit 101
			out: validReplyFor(strings.Repeat("a", 40), func(r *teacherReply) {
				r.Improved = strings.Repeat("b", 101)
				r.Issues = []Issue{{Kind: KindGrammar, Severity: SevMinor, Quote: strings.Repeat("a", 40), Replacement: "", Explanation: "ok", Rule: "r"}}
			}),
			want: func(t *testing.T, l Lesson, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(l.Improved) != 101 {
					t.Errorf("improved len = %d, want 101", len(l.Improved))
				}
			},
		},
		{
			name: "over-cap focus is dropped whole, lesson kept",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Focus.Note = strings.Repeat("n", MaxFocusNote+1) }),
			want: func(t *testing.T, l Lesson, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if l.Focus != nil {
					t.Errorf("over-cap focus must be dropped, got %+v", l.Focus)
				}
				if len(l.Issues) != 1 {
					t.Errorf("the lesson itself must survive, issues = %d", len(l.Issues))
				}
			},
		},
		{
			name: "language tag sanitized",
			raw:  longRaw,
			out:  validReply(func(r *teacherReply) { r.Language = "  ENGLISH (US) long-tag-here" }),
			want: func(t *testing.T, l Lesson, err error) {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if l.Language != "english" {
					t.Errorf("language = %q, want %q", l.Language, "english")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := ParseAndValidate(tt.raw, tt.out)
			tt.want(t, l, err)
			if err == nil && tt.name == "valid reply passes" {
				// The stored artifact must never carry a job-derived field
				// ParseAndValidate did not set; those come from the job.
				if l.Verdict != VerdictNeedsWork {
					t.Errorf("verdict = %q, want %q", l.Verdict, VerdictNeedsWork)
				}
			}
		})
	}
}
