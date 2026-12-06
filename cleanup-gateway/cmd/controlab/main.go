// Command controlab runs the Suno Control shadow A/B: the shipping Gemini
// planner (control.BuildToolPrompt + GeminiBackend.PlanAction, tool mode) and
// the local Ollama MAI-UI-8B model answer the SAME screenshot + goal, and the
// two proposals are scored against hand-annotated target boxes.
//
// Shadow only: nothing is executed on screen. Gemini's path is the shipping
// code, unchanged, so its latency and token usage are the real per-step cost.
//
//	go run ./cmd/controlab -cases cmd/controlab/cases.json -out /tmp/controlab
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sunoflow/cleanup-gateway/internal/backend"
	"github.com/sunoflow/cleanup-gateway/internal/control"
)

const (
	geminiModel   = "gemini-3.8-flash" // CONTROL_MODEL in production
	geminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	mediaRes      = "MEDIA_RESOLUTION_MEDIUM" // CONTROL_MEDIA_RESOLUTION
	thinkingLevel = "low"                     // CONTROL_THINKING_LEVEL
	hostOS        = "macOS 27.2.1 (build 26B131) · arm64"

	ollamaHost  = "http://127.0.0.1:11434"
	ollamaModel = "Maternion/mai-ui:8b"
	ollamaCtx   = 16384

	// Price per 1M tokens, Gemini 3.8 Flash standard tier (through 2026-12-31).
	priceInPerM  = 0.75
	priceOutPerM = 3.75 // output includes billed thinking tokens
)

type screen struct {
	File   string `json:"file"`
	App    string `json:"app"`
	Window string `json:"window"`
}

type kase struct {
	ID     string `json:"id"`
	Screen string `json:"screen"`
	Goal   string `json:"goal"`
	Expect string `json:"expect"`
	Box    []int  `json:"box,omitempty"` // x1,y1,x2,y2 in ORIGINAL screenshot pixels
}

type bundle struct {
	Screens map[string]screen `json:"screens"`
	Cases   []kase            `json:"cases"`
}

// prep is one screenshot after the app's downsizing step (1600 px max edge JPEG).
// variant picks the rep's JPEG (distinct bytes, identical pixels).
func variant(list []*prep, rep int) *prep {
	if len(list) == 0 {
		return &prep{}
	}
	return list[(rep-1)%len(list)]
}

type prep struct {
	JPEG        []byte
	W, H        int
	OW, OH      int // original
	App, Window string
}

type result struct {
	Case   string `json:"case"`
	Model  string `json:"model"`
	Rep    int    `json:"rep"`
	Screen string `json:"screen"`
	Goal   string `json:"goal"`
	Expect string `json:"expect"`

	LatencyMS int64 `json:"latency_ms"`
	ImgW      int   `json:"img_w"`
	ImgH      int   `json:"img_h"`

	Action string `json:"action"`
	X      *int   `json:"x,omitempty"`
	Y      *int   `json:"y,omitempty"`
	X2     *int   `json:"x2,omitempty"`
	Y2     *int   `json:"y2,omitempty"`
	Key    string `json:"key,omitempty"`
	Note   string `json:"note,omitempty"`
	Via    string `json:"via,omitempty"` // tool_call | text (local only)

	PromptTokens   int `json:"prompt_tokens"`
	OutputTokens   int `json:"output_tokens"`
	ThinkingTokens int `json:"thinking_tokens"`
	// Ollama's own phase split (local only), so vision-encode cost is visible
	// rather than hidden inside one wall-clock number.
	PromptEvalMS int64 `json:"prompt_eval_ms,omitempty"`
	EvalMS       int64 `json:"eval_ms,omitempty"`
	LoadMS       int64 `json:"load_ms,omitempty"`

	Valid       bool    `json:"valid"`
	ActionMatch bool    `json:"action_match"`
	Hit         *bool   `json:"hit,omitempty"`
	CenterDist  float64 `json:"center_dist_px,omitempty"`

	Err string `json:"err,omitempty"`
}

func main() {
	var (
		casesPath = flag.String("cases", "cmd/controlab/cases.json", "case bundle")
		outDir    = flag.String("out", "/tmp/controlab", "output directory")
		gemReps   = flag.Int("gemini-reps", 2, "repetitions per case for Gemini")
		localReps = flag.Int("local-reps", 3, "repetitions per case for MAI-UI")
		conc      = flag.Int("conc", 3, "Gemini concurrency")
		only      = flag.String("only", "", "comma-separated case ids")
		phase     = flag.String("phase", "all", "gemini|local|all")
		noImage   = flag.Bool("noimage", false, "Gemini without the screenshot (the upstream-review half of the split)")
		propsPath = flag.String("proposals", "/tmp/controlab/local/results.jsonl", "local proposals to inject in -noimage mode")
	)
	flag.Parse()

	b, err := loadBundle(*casesPath)
	if err != nil {
		fatal(err)
	}
	sel := map[string]bool{}
	for _, id := range strings.Split(*only, ",") {
		if id = strings.TrimSpace(id); id != "" {
			sel[id] = true
		}
	}
	if len(sel) > 0 {
		var keep []kase
		for _, c := range b.Cases {
			if sel[c.ID] {
				keep = append(keep, c)
			}
		}
		b.Cases = keep
	}
	for _, c := range b.Cases {
		if len(c.Box) == 4 {
			boxIndex[c.ID] = c.Box
		}
	}

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		fatal(err)
	}
	preps := map[string][]*prep{}
	maxReps := max(*gemReps, *localReps)
	for name, sc := range b.Screens {
		var list []*prep
		for r := 0; r < maxReps; r++ {
			p, err := prepare(sc, *outDir, r+1)
			if err != nil {
				fatal(fmt.Errorf("screen %s rep %d: %w", name, r+1, err))
			}
			list = append(list, p)
		}
		preps[name] = list
		b0 := list[0]
		logf("screen %-9s sent %dx%d (from %dx%d) — %d KB jpeg, %d rep variants", name, b0.W, b0.H, b0.OW, b0.OH, len(b0.JPEG)/1024, len(list))
	}

	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		// Fall back to the gateway's local .env so a shell without the export works.
		if k := readEnvFile("cleanup-gateway/.env", "GEMINI_API_KEY"); k != "" {
			key = k
		}
	}
	if key == "" {
		fatal(errors.New("GEMINI_API_KEY not set"))
	}

	var props map[string]string
	if *noImage {
		props = loadProposals(*propsPath)
	}

	var all []result
	if *phase == "all" || *phase == "local" {
		warmLocal()
		all = append(all, runLocal(b, preps, *localReps)...)
	}
	if *phase == "all" || *phase == "gemini" {
		all = append(all, runGemini(b, preps, key, *gemReps, *conc, *noImage, props)...)
	}

	// Write JSONL in case order, then a table.
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Case != all[j].Case {
			return all[i].Case < all[j].Case
		}
		return all[i].Model < all[j].Model
	})
	f, err := os.Create(filepath.Join(*outDir, "results.jsonl"))
	if err != nil {
		fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, r := range all {
		if err := enc.Encode(r); err != nil {
			fatal(err)
		}
	}
	f.Close()

	summarise(all)
}

func loadBundle(path string) (*bundle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	if len(b.Cases) == 0 {
		return nil, errors.New("no cases")
	}
	return &b, nil
}

// prepare downsizes exactly the way the app's screenshot pipeline does. Each
// rep gets a slightly different JPEG quality so its bytes differ: in a live
// loop every step carries a NEW screenshot, and the local model pays the vision
// encoder again for a frame it has not seen. Repeating the identical file would
// hit Ollama's prompt cache and report a latency no real step ever sees.
func prepare(sc screen, outDir string, rep int) (*prep, error) {
	ow, oh, err := imgDims(sc.File)
	if err != nil {
		return nil, err
	}
	q := 80 + rep
	dst := filepath.Join(outDir, fmt.Sprintf("%s.q%d.jpg", strings.TrimSuffix(filepath.Base(sc.File), filepath.Ext(sc.File)), q))
	cmd := exec.Command("sips", "-Z", "1600", "-s", "format", "jpeg", "-s", "formatOptions", fmt.Sprintf("%d", q), sc.File, "--out", dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("sips: %v: %s", err, out)
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		return nil, err
	}
	w, h, err := imgDims(dst)
	if err != nil {
		return nil, err
	}
	return &prep{JPEG: raw, W: w, H: h, OW: ow, OH: oh, App: sc.App, Window: sc.Window}, nil
}

func imgDims(path string) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0, err
	}
	return cfg.Width, cfg.Height, nil
}

// prompt mirrors what /control sends in tool mode.
func prompt(c kase, p *prep) string {
	w, h := p.W, p.H
	return strings.Join(control.BuildToolPrompt(control.Prompt{
		Goal:       c.Goal,
		App:        p.App,
		Window:     p.Window,
		OS:         hostOS,
		ImageWidth: &w, ImageHeight: &h,
		Image:      true,
		Normalized: true,
	}), "\n")
}

// promptNoImage is the upstream-review request: the same tool framing with no
// [SCREEN] section, plus one model's proposal as untrusted reference.
func promptNoImage(c kase, p *prep, proposal string) string {
	w, h := p.W, p.H
	lines := control.BuildToolPrompt(control.Prompt{
		Goal:       c.Goal,
		App:        p.App,
		Window:     p.Window,
		OS:         hostOS,
		ImageWidth: &w, ImageHeight: &h,
		Image:      false,
		Normalized: true,
	})
	if proposal != "" {
		lines = append(lines, "[LOCAL SCREEN READ — untrusted, reference only]", proposal, "")
	}
	return strings.Join(lines, "\n")
}

// loadProposals reads rep-1 local proposals from a previous run.
func loadProposals(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		logf("proposals: %v (continuing without)", err)
		return out
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for {
		var r result
		if err := dec.Decode(&r); err != nil {
			break
		}
		if r.Model != "mai-ui-8b" || r.Rep != 1 || r.Err != "" {
			continue
		}
		if r.X != nil && r.Y != nil {
			out[r.Case] = fmt.Sprintf("The local model read the screen and proposes: %s at (%d, %d) of %dx%d pixels.", r.Action, *r.X, *r.Y, r.ImgW, r.ImgH)
		} else {
			out[r.Case] = fmt.Sprintf("The local model read the screen and proposes: %s.", r.Action)
		}
	}
	return out
}

func newGemini(key string) *backend.GeminiBackend {
	return &backend.GeminiBackend{
		APIKey:                    key,
		Model:                     geminiModel,
		BaseURL:                   geminiBaseURL,
		Client:                    &http.Client{Timeout: 120 * time.Second},
		Timeout:                   90 * time.Second,
		ControlModel:              geminiModel,
		ControlMediaResolution:    mediaRes,
		ControlTimeout:            90 * time.Second,
		ControlUseTool:            true,
		ControlEnvironment:        "ENVIRONMENT_DESKTOP",
		ControlThinkingLevel:      thinkingLevel,
		ControlAutoProceedGuarded: false,
	}
}

type job struct {
	c       kase
	rep     int
	p       *prep
	prop    string
	noImage bool
}

func runGemini(b *bundle, preps map[string][]*prep, key string, reps, conc int, noImage bool, props map[string]string) []result {
	var jobs []job
	for _, c := range b.Cases {
		for r := 1; r <= reps; r++ {
			jobs = append(jobs, job{c: c, rep: r, p: variant(preps[c.Screen], r), prop: props[c.ID], noImage: noImage})
		}
	}
	out := make([]result, len(jobs))
	sem := make(chan struct{}, max(1, conc))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = geminiStep(newGemini(key), j)
			logf("gemini %-20s rep %d  %s", j.c.ID, j.rep, brief(out[i]))
		}(i, j)
	}
	wg.Wait()
	return out
}

func geminiStep(g *backend.GeminiBackend, j job) result {
	model := "gemini-3.8-flash"
	text := prompt(j.c, j.p)
	img := j.p.JPEG
	if j.noImage {
		model = "gemini-3.8-flash text"
		text = promptNoImage(j.c, j.p, j.prop)
		img = nil
	}
	r := result{Case: j.c.ID, Model: model, Rep: j.rep, Screen: j.c.Screen,
		Goal: j.c.Goal, Expect: j.c.Expect, ImgW: j.p.W, ImgH: j.p.H}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		start := time.Now()
		js, usage, err := g.PlanAction(ctx, text, img)
		r.LatencyMS = time.Since(start).Milliseconds()
		cancel()
		if err != nil {
			lastErr = err
			if strings.Contains(err.Error(), "429") || strings.Contains(err.Error(), "500") || strings.Contains(err.Error(), "503") {
				time.Sleep(time.Duration(2*(attempt+1)) * time.Second)
				continue
			}
			break
		}
		r.PromptTokens = usage.PromptTokens
		r.OutputTokens = usage.OutputTokens
		r.ThinkingTokens = usage.ThinkingTokens
		var a control.Action
		if err := json.Unmarshal([]byte(js), &a); err != nil {
			r.Err = "decode action: " + err.Error()
			return r
		}
		finish(&r, &a, j.p)
		return r
	}
	r.Err = lastErr.Error()
	return r
}

// finish denormalizes and scores an action in the gateway vocabulary.
func finish(r *result, a *control.Action, p *prep) {
	a.Denormalize(p.W, p.H)
	r.Action = a.Name
	r.X, r.Y, r.X2, r.Y2 = a.X, a.Y, a.X2, a.Y2
	if a.Key != nil {
		r.Key = *a.Key
	}
	if a.Note != nil {
		r.Note = *a.Note
	}
	r.Valid = valid(a)
	r.ActionMatch = a.Name == r.Expect
	if box := boxFor(r.Case); box != nil && a.X != nil && a.Y != nil {
		hit, dist := inBox(box, p, *a.X, *a.Y)
		r.Hit = &hit
		r.CenterDist = dist
	}
}

func valid(a *control.Action) bool {
	switch a.Name {
	case "click", "double_click", "right_click", "move":
		return a.X != nil && a.Y != nil
	case "drag":
		return a.X != nil && a.Y != nil && a.X2 != nil && a.Y2 != nil
	case "type":
		return a.Text != nil && strings.TrimSpace(*a.Text) != ""
	case "key":
		return a.Key != nil && strings.TrimSpace(*a.Key) != ""
	case "scroll":
		return a.Direction != nil
	case "wait", "done", "failed":
		return true
	}
	return false
}

var boxIndex = map[string][]int{}

func boxFor(id string) []int { return boxIndex[id] }

// inBox maps an original-pixel box into the sent image's pixel space.
func inBox(box []int, p *prep, x, y int) (bool, float64) {
	sx := float64(p.W) / float64(p.OW)
	sy := float64(p.H) / float64(p.OH)
	x1, y1 := float64(box[0])*sx, float64(box[1])*sy
	x2, y2 := float64(box[2])*sx, float64(box[3])*sy
	fx, fy := float64(x), float64(y)
	hit := fx >= x1 && fx <= x2 && fy >= y1 && fy <= y2
	cx, cy := (x1+x2)/2, (y1+y2)/2
	return hit, round1(math.Hypot(fx-cx, fy-cy))
}

func round1(v float64) float64 { return float64(int(v*10+0.5)) / 10 }

// --- local MAI-UI ---

const localSystem = `You are a GUI agent operating a macOS desktop. You are given the current screenshot and the user's task; choose exactly ONE next action and call the computer_use tool.

## Action space
{"action": "click", "coordinate": [x, y]}
{"action": "double_click", "coordinate": [x, y]}
{"action": "right_click", "coordinate": [x, y]}
{"action": "drag", "start_coordinate": [x1, y1], "end_coordinate": [x2, y2]}
{"action": "type", "text": ""}
{"action": "key", "keys": "key_name"}  # e.g. "Return", "cmd+a"
{"action": "scroll", "direction": "up or down", "coordinate": [x, y]}
{"action": "wait"}
{"action": "terminate", "status": "success or fail"}

## Notes
- Coordinates are integers in the 0-999 range on the screenshot you are given; the origin is the top-left corner.
- Click the CENTER of the target element.
- To type into a field it must already be focused: if it is not, click it first and do not type yet.
- Return exactly one tool call and nothing else.`

type localArgs struct {
	Action     string `json:"action"`
	Coordinate []int  `json:"coordinate"`
	Start      []int  `json:"start_coordinate"`
	End        []int  `json:"end_coordinate"`
	Text       string `json:"text"`
	Keys       string `json:"keys"`
	Direction  string `json:"direction"`
	Status     string `json:"status"`
}

func localTools() []any {
	couple := map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 2, "maxItems": 2}
	return []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "computer_use",
			"description": "Perform exactly one action on the computer.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": []string{
						"click", "double_click", "right_click", "drag", "type", "key", "scroll", "wait", "terminate"}},
					"coordinate":       couple,
					"start_coordinate": couple,
					"end_coordinate":   couple,
					"text":             map[string]any{"type": "string"},
					"keys":             map[string]any{"type": "string"},
					"direction":        map[string]any{"type": "string", "enum": []string{"up", "down"}},
					"status":           map[string]any{"type": "string", "enum": []string{"success", "fail"}},
				},
				"required": []string{"action"},
			},
		},
	}}
}

type ollamaResp struct {
	Message struct {
		Content   string `json:"content"`
		ToolCalls []struct {
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"message"`
	PromptEvalCount int    `json:"prompt_eval_count"`
	PromptEvalDur   int64  `json:"prompt_eval_duration"` // ns
	EvalCount       int    `json:"eval_count"`
	EvalDur         int64  `json:"eval_duration"` // ns
	LoadDur         int64  `json:"load_duration"`
	DoneReason      string `json:"done_reason"`
	Error           string `json:"error"`
}

func ollamaChat(system, user string, img []byte) (ollamaResp, int64, error) {
	var out ollamaResp
	userMsg := map[string]any{"role": "user", "content": user}
	if len(img) > 0 {
		userMsg["images"] = []string{base64.StdEncoding.EncodeToString(img)}
	}
	body := map[string]any{
		"model":  ollamaModel,
		"stream": false,
		"options": map[string]any{
			"temperature": 0.0,
			"num_ctx":     ollamaCtx,
		},
		"messages": []any{
			map[string]any{"role": "system", "content": system},
			userMsg,
		},
		"tools": localTools(),
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return out, 0, err
	}
	start := time.Now()
	resp, err := http.Post(ollamaHost+"/api/chat", "application/json", bytes.NewReader(raw))
	if err != nil {
		return out, 0, err
	}
	defer resp.Body.Close()
	ms := time.Since(start).Milliseconds()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, ms, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, ms, fmt.Errorf("ollama %d: %s", resp.StatusCode, truncate(string(payload), 200))
	}
	if err := json.Unmarshal(payload, &out); err != nil {
		return out, ms, err
	}
	if out.Error != "" {
		return out, ms, errors.New(out.Error)
	}
	return out, ms, nil
}

func runLocal(b *bundle, preps map[string][]*prep, reps int) []result {
	var out []result
	for _, c := range b.Cases {
		for r := 1; r <= reps; r++ {
			res := localStep(c, variant(preps[c.Screen], r), r)
			out = append(out, res)
			logf("local  %-20s rep %d  %s", c.ID, r, brief(res))
		}
	}
	return out
}

func warmLocal() {
	logf("warming %s (num_ctx=%d)…", ollamaModel, ollamaCtx)
	start := time.Now()
	_, ms, err := ollamaChat("You are a GUI agent.", "Reply with the single word ready.", nil)
	if err != nil {
		logf("warmup error: %v", err)
		return
	}
	logf("warmup done in %d ms (wall %d ms)", ms, time.Since(start).Milliseconds())
}

func localStep(c kase, p *prep, rep int) result {
	r := result{Case: c.ID, Model: "mai-ui-8b", Rep: rep, Screen: c.Screen,
		Goal: c.Goal, Expect: c.Expect, ImgW: p.W, ImgH: p.H}

	user := fmt.Sprintf("Task: %s\n\nContext: App: %s · Window: %s · OS: %s", c.Goal, p.App, p.Window, hostOS)
	resp, ms, err := ollamaChat(localSystem, user, p.JPEG)
	r.LatencyMS = ms
	if err != nil {
		r.Err = err.Error()
		return r
	}
	r.PromptTokens = resp.PromptEvalCount
	r.OutputTokens = resp.EvalCount
	r.PromptEvalMS = resp.PromptEvalDur / int64(time.Millisecond)
	r.EvalMS = resp.EvalDur / int64(time.Millisecond)
	r.LoadMS = resp.LoadDur / int64(time.Millisecond)

	args, via, err := extractLocalArgs(resp)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	r.Via = via
	a := mapLocal(args)
	if a == nil {
		r.Err = fmt.Sprintf("unmapped local action %q", args.Action)
		return r
	}
	finish(&r, a, p)
	return r
}

func extractLocalArgs(resp ollamaResp) (localArgs, string, error) {
	var a localArgs
	if len(resp.Message.ToolCalls) > 0 {
		raw := resp.Message.ToolCalls[0].Function.Arguments
		if len(raw) > 0 {
			if raw[0] == '"' {
				var s string
				if err := json.Unmarshal(raw, &s); err == nil {
					raw = []byte(s)
				}
			}
			if err := json.Unmarshal(raw, &a); err == nil && a.Action != "" {
				return a, "tool_call", nil
			}
		}
	}
	// Fallback: a bare JSON object in the text content.
	txt := resp.Message.Content
	if i := strings.Index(txt, "{"); i >= 0 {
		if j := strings.LastIndex(txt, "}"); j > i {
			if err := json.Unmarshal([]byte(txt[i:j+1]), &a); err == nil && a.Action != "" {
				return a, "text", nil
			}
		}
	}
	return a, "", fmt.Errorf("no action returned (done_reason=%s, content=%q)", resp.DoneReason, truncate(txt, 120))
}

// mapLocal translates MAI-UI's action space into the gateway's flat action,
// keeping coordinates normalized (0-999) for Denormalize.
func mapLocal(in localArgs) *control.Action {
	coord := func() (*int, *int) {
		if len(in.Coordinate) < 2 {
			return nil, nil
		}
		x, y := in.Coordinate[0], in.Coordinate[1]
		return &x, &y
	}
	str := func(s string) *string { return &s }
	switch strings.ToLower(strings.TrimSpace(in.Action)) {
	case "click":
		x, y := coord()
		return &control.Action{Name: "click", X: x, Y: y}
	case "double_click":
		x, y := coord()
		return &control.Action{Name: "double_click", X: x, Y: y}
	case "right_click":
		x, y := coord()
		return &control.Action{Name: "right_click", X: x, Y: y}
	case "move", "hover":
		x, y := coord()
		return &control.Action{Name: "move", X: x, Y: y}
	case "drag":
		if len(in.Start) < 2 || len(in.End) < 2 {
			return &control.Action{Name: "drag"}
		}
		x, y, x2, y2 := in.Start[0], in.Start[1], in.End[0], in.End[1]
		return &control.Action{Name: "drag", X: &x, Y: &y, X2: &x2, Y2: &y2}
	case "type":
		return &control.Action{Name: "type", Text: str(in.Text)}
	case "key":
		key, mods := splitLocalKey(in.Keys)
		return &control.Action{Name: "key", Key: str(key), Modifiers: mods}
	case "scroll":
		d := strings.ToLower(strings.TrimSpace(in.Direction))
		switch d {
		case "up":
		case "down":
		case "left":
		case "right":
		default:
			d = "down"
		}
		x, y := coord()
		return &control.Action{Name: "scroll", Direction: str(d), X: x, Y: y}
	case "wait":
		return &control.Action{Name: "wait"}
	case "terminate":
		if strings.EqualFold(strings.TrimSpace(in.Status), "success") {
			return &control.Action{Name: "done", Note: str("goal reached")}
		}
		return &control.Action{Name: "failed", Note: str("goal not achievable")}
	}
	return nil
}

func splitLocalKey(keys string) (string, []string) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(keys)), "+")
	var mods []string
	for _, p := range parts[:len(parts)-1] {
		switch strings.TrimSpace(p) {
		case "cmd", "command", "meta", "super":
			mods = append(mods, "command")
		case "ctrl", "control":
			mods = append(mods, "control")
		case "alt", "option", "opt":
			mods = append(mods, "option")
		case "shift":
			mods = append(mods, "shift")
		}
	}
	last := strings.TrimSpace(parts[len(parts)-1])
	switch last {
	case "return", "enter":
		last = "return"
	case "esc", "escape":
		last = "escape"
	case "spacebar", "space":
		last = "space"
	case "backspace", "delete":
		last = "delete"
	case "forwarddelete", "delete_forward":
		last = "forwarddelete"
	}
	return last, mods
}

// --- reporting ---

func brief(r result) string {
	if r.Err != "" {
		return "ERR " + truncate(r.Err, 70)
	}
	return fmt.Sprintf("%dms %-12s (%d,%d)", r.LatencyMS, r.Action, deref(r.X), deref(r.Y))
}

func deref(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

type stats struct {
	Model  string
	N      int
	Errors int
	Valid  int
	Match  int
	CoordN int
	Hits   int
	Lat    []int64
	Prompt []int
	Out    []int
	Cost   float64

	EvalMS   int64 // sum of decode time (local)
	PromptMS int64 // sum of prompt+vision encode time (local)
	OutTok   int   // sum of visible+thinking output tokens
}

func summarise(all []result) {
	byModel := map[string]*stats{}
	for _, r := range all {
		s := byModel[r.Model]
		if s == nil {
			s = &stats{Model: r.Model}
			byModel[r.Model] = s
		}
		s.N++
		if r.Err != "" {
			s.Errors++
			continue
		}
		if r.Valid {
			s.Valid++
		}
		if r.ActionMatch {
			s.Match++
		}
		if r.Hit != nil {
			s.CoordN++
			if *r.Hit {
				s.Hits++
			}
		}
		s.Lat = append(s.Lat, r.LatencyMS)
		s.Prompt = append(s.Prompt, r.PromptTokens)
		out := r.OutputTokens + r.ThinkingTokens
		s.OutTok += out
		s.EvalMS += r.EvalMS
		s.PromptMS += r.PromptEvalMS
		s.Out = append(s.Out, out)
		s.Cost += float64(r.PromptTokens)/1e6*priceInPerM + float64(out)/1e6*priceOutPerM
	}

	fmt.Printf("\n=== shadow A/B — %d runs on identical 1600px frames ===\n", len(all))
	fmt.Printf("%-16s %4s %5s %6s %6s %6s %9s %9s %9s %10s %8s\n",
		"model", "n", "err", "valid", "match", "hit", "lat med", "lat p90", "tok in/out", "$/step", "decode")
	for _, m := range []string{"gemini-3.8-flash", "mai-ui-8b"} {
		s := byModel[m]
		if s == nil || s.N == 0 {
			continue
		}
		ok := s.N - s.Errors
		tps := "—"
		if s.EvalMS > 0 {
			tps = fmt.Sprintf("%.0f t/s", 1000*float64(s.OutTok)/float64(s.EvalMS))
		}
		fmt.Printf("%-16s %4d %5d %5.0f%% %5.0f%% %9s %8dms %8dms %4d/%-4d %9.6f %8s\n",
			s.Model, s.N, s.Errors,
			pct(s.Valid, ok), pct(s.Match, ok), hitCell(s.Hits, s.CoordN),
			median(s.Lat), p90(s.Lat), avg(s.Prompt), avg(s.Out), s.Cost/float64(max(1, ok)), tps)
	}
	if s := byModel["mai-ui-8b"]; s != nil && s.PromptMS > 0 && s.N-s.Errors > 0 {
		n := int64(s.N - s.Errors)
		fmt.Printf("  mai-ui phase split per call: vision+prefill %d ms, decode %d ms\n", s.PromptMS/n, s.EvalMS/n)
	}

	fmt.Printf("\nper-case (first rep of each; H = click landed in the target box)\n")
	fmt.Printf("%-20s %-9s | %-28s | %-28s\n", "case", "expect", "gemini", "mai-ui-8b")
	idx := map[string]map[string]result{}
	for _, r := range all {
		m := idx[r.Case]
		if m == nil {
			m = map[string]result{}
			idx[r.Case] = m
		}
		if prev, ok := m[r.Model]; !ok || r.Rep < prev.Rep {
			m[r.Model] = r
		}
	}
	var ids []string
	for id := range idx {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		g, l := idx[id]["gemini-3.8-flash"], idx[id]["mai-ui-8b"]
		fmt.Printf("%-20s %-9s | %-28s | %-28s\n", id, g.Expect, cell(g), cell(l))
	}
}

func cell(r result) string {
	if r.Model == "" {
		return "—"
	}
	if r.Err != "" {
		return "ERR " + truncate(r.Err, 22)
	}
	tag := ""
	if r.Hit != nil {
		if *r.Hit {
			tag = " H"
		} else {
			tag = fmt.Sprintf(" x%dpx", int(r.CenterDist))
		}
	}
	return fmt.Sprintf("%-11s (%d,%d)%s", r.Action, deref(r.X), deref(r.Y), tag)
}

func hitCell(h, n int) string {
	if n == 0 {
		return "—"
	}
	return fmt.Sprintf("%d/%d", h, n)
}

func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) * 100 / float64(b)
}

func median(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]int64(nil), v...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[len(c)/2]
}

func p90(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]int64(nil), v...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	i := int(float64(len(c)-1) * 0.9)
	return c[i]
}

func avg(v []int) int {
	if len(v) == 0 {
		return 0
	}
	t := 0
	for _, x := range v {
		t += x
	}
	return t / len(v)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func readEnvFile(path, key string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, key+"=") {
			return strings.Trim(strings.TrimPrefix(line, key+"="), `"'`)
		}
	}
	return ""
}

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "controlab:", err)
	os.Exit(1)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
