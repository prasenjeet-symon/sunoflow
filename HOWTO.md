# SunoFlow — verified procedures

## Verify site/language.html headlessly (teach-web)

Verified: 2026-11-30 @ ogcode (teach-web stream, teaching-language feature)
Touches: serves the repo read-only; writes /tmp/lang-*.png; drives headless Chrome

1. `sidecar/.venv/bin/python .ogcode/scripts/lang_probe.py` (system python3 has no `websockets`; the sidecar venv does)
2. The script serves the repo at http://127.0.0.1:9734, boots `/site/language.html?demo=1` in headless Google Chrome over CDP (`--remote-debugging-port=9223`, throwaway profile in /tmp), runs ~31 DOM/interaction checks (filters, selection, highlight-scroll, copy + clipboard, practice, learned + localStorage `sf.lang.learned.*`, unseen-only, pause, mobile collapse + back, delete-all → exact empty copy, week-strip stats), and screenshots 1710×983 and 760×1000.

Done when: prints `all checks passed` (exit 0) — any page console error or failed assertion fails the run. Screenshots land at `/tmp/lang-1710x983.png`, `/tmp/lang-1710x983-practice.png`, `/tmp/lang-760x1000.png`, `/tmp/lang-760x1000-detail.png`. It also opens the normal path (no `?demo=1`) once and reports whether the signed-out visitor is redirected to `login.html` (needs no emulator in practice — onAuthStateChanged fires null and redirects).

## Run the Firebase-backed web pages locally

Verified: 2026-11-30 (see `site/assets/firebase-init.js` — localhost auto-connects to the emulators)

1. `cd /Users/prasenjeet/Downloads/work/sunoapp && sidecar/.venv/bin/python -m http.server 9734`
2. Open `http://127.0.0.1:9734/site/dashboard.html` — localhost makes firebase-init.js hit auth `127.0.0.1:9199` + Firestore `127.0.0.1:8099` instead of production; sign in through `login.html` with the auth emulator seeded.
3. Without the emulators running, pages still resolve auth to signed-out and redirect to `login.html` (verified via the probe's normal-path check).

Done when: lessons created by a real `/cleanup` dictation (or seeded lesson docs) appear in `site/language.html` and the pause toggle writes `users/{uid}/languagePrefs/settings {enabled}`.

## Inspect a macOS screenshot with the local MAI-UI vision model

Verified: 2026-12-01 @ ogcode
Touches: reads a PNG/JPG; writes a resized JPEG to /tmp; calls Ollama on 127.0.0.1:11434

1. `screencapture -x /tmp/shot.png` (retina captures are fine — the harness downsizes to 1600 px max edge first).
2. Locate one element: `python3 .ogcode/scripts/maiui.py --image /tmp/shot.png --mode ground --goal "the Send button"`
3. One agent step: `--mode act --goal "..." --history "step 1: click(500,500)"`; plain description: `--mode describe`.
4. Pass `options.num_ctx` (16384 for multi-screenshot history) and keep the same value on every call in a run — changing it forces a ~30 s model reload.

Done when: `ground` prints `<answer>{"coordinate":[x,y]}</answer>` and the printed pixel mapping lands inside the intended element of the original image; `act` returns a `tool_calls` action whose 0–999 pair does the same.

## Run the Suno Control shadow A/B (Gemini vs local MAI-UI)

Verified: 2026-12-01 @ ogcode
Touches: reads PNG screenshots + `cleanup-gateway/cmd/controlab/cases.json`; writes `/tmp/controlab/*/results.jsonl`; calls Gemini generateContent and Ollama `127.0.0.1:11434`

1. Capture real screens with the browser on the page you want (`open -a Firefox <url>; sleep 4; screencapture -x /tmp/shot.png`); retina 3420×2214 is fine, the harness downsizes to 1600 px itself.
2. Add one case per goal to `cleanup-gateway/cmd/controlab/cases.json` — `goal`, `expect` action, and `box` as x1,y1,x2,y2 in **original screenshot pixels** — then draw the boxes and eyeball them before trusting any score (a 40 px annotation slip reads as a model miss).
3. Gemini half, shipping config (tool mode, `gemini-3.8-flash`, thinking `low`, `MEDIA_RESOLUTION_MEDIUM`): `cd cleanup-gateway && go run ./cmd/controlab -cases cmd/controlab/cases.json -out /tmp/controlab/gem -phase gemini -gemini-reps 2 -conc 3`.
4. Local half: same command with `-phase local -out /tmp/controlab/local -local-reps 2`. It warms the model first; expect ~30 s if unloaded.
5. Upstream-review half: `-phase gemini -noimage -out /tmp/controlab/gemtext -gemini-reps 1` (injects each case's local rep-1 proposal from `-proposals`).
6. Merge: `python3 .ogcode/scripts/controlab-analyze.py /tmp/controlab/*/results.jsonl`.

Done when: the per-case table marks each run `H` (click inside its box) or the centre error, and every per-step latency claim comes from a **genuinely new frame** — the harness rotates JPEG quality per rep for exactly this reason. A repeated identical screenshot hits Ollama's image cache and reads ~10× faster than a real step (see MEMORY.md).
