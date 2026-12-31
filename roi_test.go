package main

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

func writeLines(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClaudeTranscript(t *testing.T) {
	p := writeLines(t,
		`{"type":"api-request-blob","message":{"role":"user","content":"ignored"}}`,
		`{"type":"user","timestamp":"t1","permissionMode":"acceptEdits","message":{"role":"user","content":"fix the bug"}}`,
		`{"type":"user","isMeta":true,"message":{"role":"user","content":[{"type":"text","text":"meta"}]}}`,
		`{"type":"user","message":{"role":"user","content":"<system-reminder>x</system-reminder>"}}`,
		`{"type":"user","message":{"role":"user","content":"<command-name>/clear</command-name><command-args>now</command-args>"}}`,
		`{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"subagent chatter"}]}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"Looking."},{"type":"tool_use","id":"a1","name":"Bash","input":{"command":"go test ./...","description":"Run tests"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a1","is_error":true,"content":[{"type":"text","text":"FAIL"}]}]}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"a2","name":"Edit","input":{"file_path":"/x/main.go","old_string":"a","new_string":"b"}}]}}`,
		`{"type":"user","toolUseResult":{"filePath":"/x/main.go","structuredPatch":[{"lines":[" ctx","-a","+b","+c"]}]},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a2","content":"ok"}]}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"a3","name":"TodoWrite","input":{"todos":[{"content":"one","status":"completed"},{"content":"two","status":"in_progress"}]}}]}}`,
		`{"type":"permission-mode","permissionMode":"plan"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"a4","name":"AskUserQuestion","input":{"questions":[{"question":"Which?","header":"Pick","options":[{"label":"A","description":"first"},{"label":"B","description":"second"}]}]}}]}}`,
	)
	tr := newTranscript("claude", p)
	tr.Update()
	items, plan, mode, _, _ := tr.Snapshot(100)
	var kinds []string
	for _, it := range items {
		kinds = append(kinds, it.Kind)
	}
	if got, want := strings.Join(kinds, ","), "user,user,assistant,tool,tool,tool,tool"; got != want {
		t.Fatalf("kinds = %s, want %s", got, want)
	}
	if items[0].Text != "fix the bug" || items[1].Text != "/clear now" {
		t.Errorf("user texts = %q, %q", items[0].Text, items[1].Text)
	}
	bash := items[3]
	if bash.Summary != "go test ./..." || !bash.Error || bash.Pending || bash.Output != "FAIL" {
		t.Errorf("bash item = %+v", bash)
	}
	if d := items[4].Diff; d == nil || d.Added != 2 || d.Removed != 1 || d.File != "/x/main.go" {
		t.Errorf("diff = %+v", items[4].Diff)
	}
	if len(plan) != 2 || plan[1].Status != "in_progress" {
		t.Errorf("plan = %+v", plan)
	}
	if mode != "plan" {
		t.Errorf("mode = %q", mode)
	}
	pt := tr.PendingTool("")
	if pt == nil || pt.Name != "AskUserQuestion" || len(pt.Questions) != 1 || pt.Questions[0].Options[1].Description != "second" {
		t.Errorf("pending = %+v", pt)
	}

	// Appending is picked up incrementally, and a half-written line waits.
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Done **now**.\n\nMore."}]}}` + "\n" + `{"type":"assistant","message":{"role":"assi`)
	f.Close()
	tr.Update()
	items, _, _, _, _ = tr.Snapshot(100)
	if len(items) != 8 || tr.LastAssistant() != "Done **now**.\n\nMore." {
		t.Fatalf("after append: %d items, last %q", len(items), tr.LastAssistant())
	}
	if got := oneLine(tr.LastAssistant()); got != "Done now." {
		t.Errorf("oneLine = %q", got)
	}
	if got, _, _, trunc, _ := tr.Snapshot(3); len(got) != 3 || !trunc {
		t.Errorf("snapshot cap: %d items, truncated %v", len(got), trunc)
	}
}

func TestCodexTranscript(t *testing.T) {
	p := writeLines(t,
		`{"type":"session_meta","payload":{"cwd":"/proj"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"rules"}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<turn_aborted>x"}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"set it up"}]}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"c1","name":"exec","input":"text(await tools.exec_command({cmd:\"ls -la \\\"x y\\\"\",yield_time_ms:1000}));"}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c1","output":"[{\"type\":\"input_text\",\"text\":\"total 0\"}]"}}`,
		`{"type":"response_item","payload":{"type":"function_call","call_id":"c2","name":"shell","arguments":"{\"command\":[\"git\",\"status\"]}"}}`,
		`{"type":"event_msg","payload":{"type":"turn_aborted"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"All set."}]}}`,
	)
	if !codexMainThread(p) {
		t.Error("did not recognize a Codex rollout without source fields")
	}
	tr := newTranscript("codex", p)
	tr.Update()
	items, _, _, _, _ := tr.Snapshot(100)
	if len(items) != 5 {
		t.Fatalf("items = %+v", items)
	}
	if items[0].Text != "set it up" || items[1].Summary != `ls -la "x y"` || items[1].Output != "total 0" || items[1].Pending {
		t.Errorf("items[0..1] = %+v", items[:2])
	}
	if items[2].Summary != "git status" || !items[2].Pending || items[3].Kind != "note" || items[4].Text != "All set." {
		t.Errorf("items[2..4] = %+v", items[2:])
	}
}

func TestCodexPaneTranscripts(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(home, ".codex", "sessions", "2026", "12", "31")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rollout := func(name, source string) string {
		path := filepath.Join(sessions, "rollout-"+name+".jsonl")
		write(path, `{"type":"session_meta","payload":{"cwd":"/shared","source":`+source+`}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+name+`"}]}}
`)
		return path
	}
	alpha := rollout("alpha", `"cli"`)
	beta := rollout("beta", `"cli"`)
	child := rollout("child", `{"subagent":{"thread_spawn":{}}}`)

	// The first pane runs Codex under a launcher, the second directly.
	rex := filepath.Join(home, "rex")
	write(rex, `#!/bin/sh
case "$*" in
  *process*alpha*) echo '{"foreground":{"pid":100,"name":"bun","cwd":"/shared"}}' ;;
  *process*beta*)  echo '{"foreground":{"pid":200,"name":"codex","cwd":"/shared"}}' ;;
  *program_status*) echo '{"records":[{"effective_app":"codex","state":"idle"}]}' ;;
  *title*) echo '{"title":"codex"}' ;;
esac
`)
	fd := func(access, path string) string { return "f7\x00a" + access + "\x00n" + path + "\x00\n" }
	snapshot := func(alphaFiles string) processSnapshot {
		listing := "p101\x00\n" + alphaFiles + "p200\x00\n" + fd("w", beta)
		return processSnapshot{
			children:   func() map[int][]int { return map[int][]int{100: {101}} },
			codexFiles: func() map[int][]string { return codexWriters([]byte(listing)) },
		}
	}
	h := newHub(&Rex{bin: rex}, home, home)
	check := func(procs processSnapshot, id, path, line string) {
		t.Helper()
		if !h.refreshBlock(rexSession{ID: "session"}, rexBlock{ID: "block:" + id}, procs) {
			t.Fatalf("missing pane %s", id)
		}
		a, _ := h.Get(id)
		if a.tr.pathOrEmpty() != path || a.Line != line {
			t.Errorf("pane %s: got %q %q, want %q %q", id, a.tr.pathOrEmpty(), a.Line, path, line)
		}
	}
	procs := snapshot(fd("r", beta) + fd("u", child) + fd("u", alpha))
	check(procs, "alpha", alpha, "alpha")
	check(procs, "beta", beta, "beta")

	// A new thread can have no file yet, or an unfinished header. Its
	// previous transcript must disappear even if the launcher keeps its PID.
	check(snapshot(fd("u", child)), "alpha", "", "Idle")
	resumed := filepath.Join(sessions, "rollout-resumed.jsonl")
	write(resumed, `{"type":"session_meta","payload":`)
	procs = snapshot(fd("u", resumed))
	check(procs, "alpha", "", "Idle")
	rollout("resumed", `"cli"`)
	check(procs, "alpha", resumed, "resumed")
	check(procs, "beta", beta, "beta")
	check(snapshot(fd("u", alpha)+fd("u", resumed)), "alpha", "", "Idle")
}

func TestAgentTabNames(t *testing.T) {
	dir := t.TempDir()
	rex := filepath.Join(dir, "rex")
	// Two panes in the same tab. Only the second has a conversation title.
	script := `#!/bin/sh
case "$*" in
  *session.list*) echo '{"sessions":[{"session_id":"s","label":"Work"}]}' ;;
  *session.view*) printf '{"windows":[{"window_id":"window:01234567-89ab-cdef-0123-456789abcdef","label":"%s","layers":[{"blocks":[
    {"block_id":"block:one","creator_name":"com.superlogical.terminal"},
    {"block_id":"block:two","creator_name":"com.superlogical.terminal"}
  ]}]}]}' "$ROI_TEST_TAB" ;;
  *process*) echo '{"foreground":{"name":"codex","pid":100,"cwd":"/work/app"}}' ;;
  *program_status*) echo '{"records":[]}' ;;
  *title*block:one*) echo '{"title":"codex ~/work/app"}' ;;
  *title*block:two*) echo '{"title":"✳ Fix login"}' ;;
esac
`
	if err := os.WriteFile(rex, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	h := newHub(&Rex{bin: rex}, dir, dir)
	check := func(id, want string) {
		t.Helper()
		a, ok := h.Get(id)
		if !ok || a.Title != want || a.Project != "app" || a.SessionLabel != "Work" {
			t.Fatalf("pane %s: got title %q, project %q, session %q, want %q, app, Work", id, a.Title, a.Project, a.SessionLabel, want)
		}
	}
	t.Setenv("ROI_TEST_TAB", "Release")
	h.refreshAll()
	check("one", "Release")
	check("two", "Release · Fix login")
	// Status events carry just the IDs. Keep the tab name across updates.
	h.refreshBlock(rexSession{ID: "s"}, rexBlock{ID: "block:two"}, newProcessSnapshot())
	check("two", "Release · Fix login")

	for _, tc := range []struct{ tab, one, two string }{
		{"🚀 Ship", "🚀 Ship", "🚀 Ship · Fix login"},
		{"Fix login", "Fix login", "Fix login"},
		{"app", "app", "Fix login"},
		{"Window 12345678", "Window 12345678", "Window 12345678 · Fix login"},
		{"Window 89abcdef", "app", "Fix login"},
		{"", "app", "Fix login"},
	} {
		t.Setenv("ROI_TEST_TAB", tc.tab)
		h.refreshAll()
		check("one", tc.one)
		check("two", tc.two)
	}
}

func TestAgyTranscript(t *testing.T) {
	p := writeLines(t,
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"t0","content":"<USER_REQUEST>\nfix it\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: now.\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-medium","thinking":"hm","tool_calls":[{"name":"run_command","args":{"CommandLine":"date","WaitMsBeforeAsync":5000,"toolSummary":"Run date"}},{"name":"read_file","args":{"Path":"/p/note.txt"}}]}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","content":"Created At: a\nCompleted At: b\nCommand exited with code 0.\n\nCommand output:\nSat"}`,
		`{"step_index":3,"source":"MODEL","type":"VIEW_FILE","status":"ERROR","content":"Created At: a\nCompleted At: b\nEncountered error in step execution: nope"}`,
		`{"step_index":4,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"Reminder: work efficiently."}`,
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","model":"gemini-4-neon-medium","content":"On it.","tool_calls":[{"name":"update_steps","args":{"steps":[{"status":"done","title":"Look"},{"status":"in_progress","title":"Edit the note"}]}},{"name":"edit_file","args":{"Path":"/p/note.txt","Target":"a\nhello\nz","Replacement":"a\nhowdy\nthere\nz"}},{"name":"run_command","args":{"CommandLine":"make test"}}]}`,
		`{"step_index":6,"source":"MODEL","type":"GENERIC","status":"DONE","content":"Created At: a\nCompleted At: b\nok"}`,
	)
	tr := newTranscript("agy", p)
	tr.Update()
	items, plan, _, _, _ := tr.Snapshot(100)
	if len(items) != 7 {
		t.Fatalf("items = %+v", items)
	}
	if items[0].Kind != "user" || items[0].Text != "fix it" {
		t.Errorf("user = %+v", items[0])
	}
	if it := items[1]; it.Name != "Bash" || it.Summary != "date" || it.Input != "date" || it.Pending || !strings.HasPrefix(it.Output, "Command exited") {
		t.Errorf("command = %+v", it)
	}
	if it := items[2]; it.Name != "Read" || it.Summary != "/p/note.txt" || !it.Error || it.Pending {
		t.Errorf("read = %+v", it)
	}
	if items[3].Kind != "assistant" || items[3].Text != "On it." {
		t.Errorf("assistant = %+v", items[3])
	}
	if it := items[4]; it.Name != "Steps" || it.Summary != "Edit the note" || it.Pending || it.Output != "ok" {
		t.Errorf("steps = %+v", it)
	}
	if len(plan) != 2 || plan[0].Status != "completed" || plan[1].Text != "Edit the note" {
		t.Errorf("plan = %+v", plan)
	}
	d := items[5].Diff
	if d == nil || d.File != "/p/note.txt" || d.Added != 2 || d.Removed != 1 || strings.Join(d.Lines, "|") != "-hello|+howdy|+there" || !items[5].Pending {
		t.Errorf("edit = %+v, diff %+v", items[5], d)
	}
	if id, effort := tr.Model(); id != "gemini-4-neon" || effort != "medium" || modelName(id) != "Gemini 4 Neon" {
		t.Errorf("model = %q %q", id, effort)
	}
	// Two calls wait; the agent's message names the one it is asking about.
	if pt := tr.PendingTool("Approve Bash: make test"); pt == nil || pt.Summary != "make test" {
		t.Errorf("pending by hint = %+v", pt)
	}
	if pt := tr.PendingTool(""); pt == nil || pt.Name != "Edit" {
		t.Errorf("pending = %+v", pt)
	}
	// A new turn means whatever was still waiting was cancelled.
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"step_index":7,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nstop\n</USER_REQUEST>"}` + "\n")
	f.Close()
	tr.Update()
	items, _, _, _, _ = tr.Snapshot(100)
	if len(items) != 8 || items[5].Pending || items[6].Pending || items[7].Text != "stop" || tr.PendingTool("") != nil {
		t.Errorf("after a new turn: %+v", items[5:])
	}
}

func TestAgyLocate(t *testing.T) {
	home := t.TempDir()
	dir := agyDir(home)
	conv := "1924ef04-8d75-49bb-80ad-93988cd106e0"
	old := "a9931e98-b6f7-42eb-bd12-13f7c38d9bf5"
	logs := filepath.Join(dir, "brain", conv, ".system_generated", "logs")
	for _, d := range []string{filepath.Join(dir, "log"), filepath.Join(dir, "annotations"), logs} {
		os.MkdirAll(d, 0o700)
	}
	write := func(p, s string) { os.WriteFile(p, []byte(s), 0o600) }
	write(filepath.Join(dir, "log", "cli-20261205_200604.log"), "I1205 server.go:2994] Starting language server process with pid 4242\nI1205 x] Streaming conversation "+old+"\n")
	write(filepath.Join(dir, "log", "cli-20261205_221303.log"), "I1205 server.go:2994] Starting language server process with pid 4242\nI1205 x] Created conversation "+old+" (backend=B)\nI1205 x] Streaming conversation "+conv+"\nI1205 x] Streaming conversation "+old)
	write(filepath.Join(dir, "annotations", conv+".pbtxt"), `title:"Saying \"Yo\" In One Word"`)
	if got := agyTranscriptPath(home, 4242); got != "" {
		t.Errorf("no transcript yet, got %q", got)
	}
	want := filepath.Join(logs, "transcript_full.jsonl")
	write(want, "")
	// The newer log wins a reused pid, and its unfinished last line waits.
	if got := agyTranscriptPath(home, 4242); got != want {
		t.Errorf("agyTranscriptPath = %q, want %q", got, want)
	}
	if got := agyTranscriptPath(home, 7); got != "" {
		t.Errorf("unknown pid: %q", got)
	}
	if got := agyTitle(home, want); got != `Saying "Yo" In One Word` {
		t.Errorf("agyTitle = %q", got)
	}
}

func TestAgyFooter(t *testing.T) {
	type foot struct {
		mode, model, effort string
		ok                  bool
	}
	for line, want := range map[string]foot{
		"? for shortcuts                       plan · Gemini 4 Neon · medium":  {"plan", "Gemini 4 Neon", "medium", true},
		"? for shortcuts                              Gemini 4 Neon · medium":  {"default", "Gemini 4 Neon", "medium", true},
		"esc to cancel                 accept-edits · Gemini 4 Carbon · high":  {"acceptEdits", "Gemini 4 Carbon", "high", true},
		"                                      auto · Claude Opus 5.5 · xhigh": {"auto", "Claude Opus 5.5", "xhigh", true},
		"? for shortcuts                                 auto · Orchestrator":  {"auto", "Orchestrator", "", true},
		"  4. No, cancel": {"default", "4. No, cancel", "", false},
	} {
		mode, model, effort, ok := agyFooter("> hi\n────\n" + line + "\n")
		if got := (foot{mode, model, effort, ok}); got != want {
			t.Errorf("agyFooter(%q) = %+v, want %+v", line, got, want)
		}
	}
	if got := modeOf("agy", "some output\n  4. No, cancel"); got != "" {
		t.Errorf("modeOf without a footer = %q", got)
	}
}

func TestTailWindowSkipsPartialLine(t *testing.T) {
	big := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("x", 1<<20) + `"}]}}`
	lines := make([]string, 0, 30)
	for i := 0; i < 28; i++ {
		lines = append(lines, big)
	}
	lines = append(lines, `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"tail"}]}}`)
	tr := newTranscript("claude", writeLines(t, lines...))
	tr.Update()
	items, _, _, trunc, _ := tr.Snapshot(1000)
	if !trunc || len(items) < 20 || len(items) >= 29 || items[len(items)-1].Text != "tail" {
		t.Fatalf("got %d items, truncated %v", len(items), trunc)
	}
}

func TestCleanUserText(t *testing.T) {
	cases := map[string][2]string{
		"hello": {"hello", "user"},
		"<system-reminder>a</system-reminder>\nreal text":                      {"real text", "user"},
		"<local-command-stdout>x</local-command-stdout>":                       {"", ""},
		"[Request interrupted by user for tool use]":                           {"Interrupted", "note"},
		"<task-notification>done</task-notification>":                          {"", ""},
		"Caveat: The messages below were generated by the user":                {"", ""},
		"<command-name>/compact</command-name>\n<command-args></command-args>": {"/compact", "user"},
		"a < b and c > d": {"a < b and c > d", "user"},
	}
	for in, want := range cases {
		if text, kind := cleanUserText(in); text != want[0] || kind != want[1] {
			t.Errorf("cleanUserText(%q) = %q, %q; want %q, %q", in, text, kind, want[0], want[1])
		}
	}
}

func TestParseOptions(t *testing.T) {
	perm := "● Bash(rm -rf build)\n\n 1. first list item in prose\n 2. second\n\n╭──────────────╮\n│ Bash command │\n│ Do you want to proceed?\n│ ❯ 1. Yes\n│   2. Yes, and don't ask again for rm commands in /x  │\n│   3. No, and tell Claude what to do differently (esc)\n╰──────────────╯"
	got := parseOptions(perm)
	if len(got) != 3 || got[0].Label != "Yes" || !got[0].Selected || got[1].Selected || !strings.HasPrefix(got[2].Label, "No, and tell") {
		t.Fatalf("permission options = %+v", got)
	}
	if strings.HasSuffix(got[1].Label, "│") {
		t.Errorf("box border left in label %q", got[1].Label)
	}
	ask := "Which transport?\n\n❯ 1. Embedded Tailscale\n     One process on the Mac\n  2. Relay\n     Works anywhere\n  3. Type something.\n\nEnter to select"
	if got := parseOptions(ask); len(got) != 3 || got[1].Label != "Relay" || got[1].N != 2 {
		t.Fatalf("question options = %+v", got)
	}
	wrapped := "Do you want to proceed?\n❯ 1. Yes\n  2. Yes, and always allow access to /private/tmp/roi-e2e-proj from this\n     project\n  3. No\n\n   Esc to cancel"
	if got := parseOptions(wrapped); len(got) != 3 || got[1].cont != "project" || got[2].cont != "" {
		t.Fatalf("wrapped options = %+v", got)
	}
	if got := parseOptions(ask); got[0].cont != "One process on the Mac" {
		t.Errorf("description line not kept: %+v", got[0])
	}
	if got := parseOptions("just some output\n$ ls\nfile"); got != nil {
		t.Errorf("expected no options, got %+v", got)
	}
	if got := parseOptions("1. only one item"); got != nil {
		t.Errorf("a single numbered line is not a prompt: %+v", got)
	}
}

func TestParseCursorList(t *testing.T) {
	trust := "Do you trust the contents of this project?\n\nAntigravity CLI requires permission to read, edit, and execute files here.\n\n> Yes, I trust this folder\n  No, exit\n\n  ↑/↓ Navigate · enter Confirm\n      auto · Gemini 4 Neon · medium"
	got := parseCursorList(trust)
	if len(got) != 2 || got[0].Label != "Yes, I trust this folder" || !got[0].Selected || got[0].N != 1 || got[1].Label != "No, exit" || got[1].Selected {
		t.Errorf("trust = %+v", got)
	}
	if got := parseCursorList(strings.Replace(strings.Replace(trust, "> Yes", "  Yes", 1), "  No, exit", "> No, exit", 1)); len(got) != 2 || !got[1].Selected {
		t.Errorf("cursor on the second row = %+v", got)
	}
	for _, screen := range []string{
		"some output\n> a prompt\n? for shortcuts",
		"  one\n  two\n\n  ↑/↓ Navigate", // no cursor
		"text\n\n> only\n\n  ↑/↓ Navigate",
	} {
		if got := parseCursorList(screen); got != nil {
			t.Errorf("parseCursorList(%q) = %+v", screen, got)
		}
	}
}

func TestSanitizeTermHTML(t *testing.T) {
	in := `<div style="font-family: 'x'"><div style="display: inline;color: rgb(1, 2, 3);">a &lt;b&gt;</div><script>alert(1)</script><img src=x onerror=1><div style="background:url(http://e)">u</div><a href="javascript:1">l</a> 1 < 2</div></div></div>`
	out := sanitizeTermHTML(in)
	for _, bad := range []string{"<script", "<img", "url(", "<a ", "javascript:1\">", "font-family"} {
		if strings.Contains(out, bad) {
			t.Errorf("output still contains %q: %s", bad, out)
		}
	}
	if !strings.Contains(out, `<span style="color: rgb(1, 2, 3);">a &lt;b&gt;</span>`) || !strings.Contains(out, "1 &lt; 2") {
		t.Errorf("styled span or text lost: %s", out)
	}
	if strings.Count(out, "<span") != strings.Count(out, "</span>") {
		t.Errorf("unbalanced spans: %s", out)
	}
}

func TestKeyAllowList(t *testing.T) {
	for _, ok := range []string{"enter", "escape", "ctrl+c", "shift+tab", "1", "a", "alt+left", "ctrl+shift+k"} {
		if !keyRe.MatchString(ok) {
			t.Errorf("%q should be allowed", ok)
		}
	}
	for _, bad := range []string{"", "-s", "--help", "ctrl+", "enter; rm", "[KeyQ]", "foo", "ctrl+enter x"} {
		if keyRe.MatchString(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestClipKeepsUTF8(t *testing.T) {
	s := clip(strings.Repeat("é", 10), 5)
	if !strings.HasSuffix(s, "…") || strings.ContainsRune(s, '�') || len(s) > 9 {
		t.Errorf("clip = %q", s)
	}
}

func TestPlist(t *testing.T) {
	t.Setenv("PATH", "/a b:/c&d")
	t.Setenv("ROI_HOME", "")
	out := plist("/Apps/My <roi>/roi", []string{"-rex", "/x/Rex Server.app/rex", "-awake"}, paths{log: "/l/roi.log"})
	for _, want := range []string{
		"<string>local.roi</string>",
		"<string>/Apps/My &lt;roi&gt;/roi</string>\n\t\t<string>serve</string>\n\t\t<string>-rex</string>\n\t\t<string>/x/Rex Server.app/rex</string>\n\t\t<string>-awake</string>",
		"<string>/a b:/c&amp;d</string>",
		"<key>KeepAlive</key>\n\t<true/>",
		"<string>/l/roi.log</string>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plist lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ROI_HOME") {
		t.Error("ROI_HOME written although unset")
	}
}

func TestServeArgs(t *testing.T) {
	if _, err := checkServeArgs([]string{"-awake", "-dev", "127.0.0.1:1"}); err != nil {
		t.Errorf("valid args refused: %v", err)
	}
	for _, bad := range [][]string{{"-nope"}, {"extra"}, {"-no-tailnet"}} {
		if _, err := checkServeArgs(bad); err == nil {
			t.Errorf("%v should be refused", bad)
		}
	}
}

func TestDevices(t *testing.T) {
	p, err := newPusher(t.TempDir(), "mailto:x@example.com")
	if err != nil {
		t.Fatal(err)
	}
	sub := func(ep string) (s webpush.Subscription) { s.Endpoint = ep; return }
	p.Add(sub("https://a.example/1"), DeviceMeta{Name: "Phone", UA: "Mozilla (iPhone; CPU)", Added: time.Unix(100, 0)})
	p.Add(sub("https://b.example/2"), DeviceMeta{Name: "laptop", UA: "Mozilla (Macintosh)", Added: time.Unix(50, 0)})
	p.Add(sub("https://a.example/1"), DeviceMeta{Name: "Phone", UA: "Mozilla (iPhone; CPU)", Added: time.Unix(999, 0)}) // re-subscribe keeps its date
	ds := p.Devices()
	if len(ds) != 2 || ds[0].Kind != "Mac" || ds[1].Kind != "iPhone" || ds[1].Service != "a.example" || ds[1].Added.Unix() != 100 {
		t.Fatalf("devices = %+v", ds)
	}
	if p.Remove("nope") != 0 || p.Remove("PHONE") != 1 || p.Remove(ds[0].ID) != 1 || p.Count() != 0 {
		t.Errorf("remove by name and id failed; %d left", p.Count())
	}
	// Saved state is read back.
	p.Add(sub("https://c.example/3"), DeviceMeta{Name: "tab"})
	q, _ := newPusher(filepath.Dir(p.path), "")
	if q.Count() != 1 || q.Public != p.Public || q.Devices()[0].Name != "tab" {
		t.Errorf("reload = %+v", q.Devices())
	}
}

func TestStatusWording(t *testing.T) {
	soon := time.Now().Add(72*time.Hour + time.Minute)
	cases := map[string]tsInfo{
		"not signed in — run `roi login`\n           https://x":                               {State: "needs-login", AuthURL: "https://x"},
		"signed in as me · key does not expire":                                               {State: "running", User: "me"},
		"signed in as me · key expires " + soon.Local().Format("2006-01-02") + " (in 3 days)": {State: "running", User: "me", KeyExpiry: &soon},
		"off (-no-tailnet)": {State: "off"},
	}
	for want, in := range cases {
		if got := tailscaleLine(in); got != want {
			t.Errorf("tailscaleLine(%+v) = %q, want %q", in, got, want)
		}
	}
	if m := sleepRe.FindStringSubmatch(" powernap 1\n sleep                10 (sleep prevented by coreaudiod)\n displaysleep 5"); m == nil || m[1] != "10" {
		t.Errorf("sleep setting not parsed: %v", m)
	}
	if got := strings.Join(quoteArgs([]string{"fish", "-c", "my-claude $argv"}), " "); got != `fish -c "my-claude $argv"` {
		t.Errorf("quoteArgs = %s", got)
	}
}

func TestConfig(t *testing.T) {
	dir := t.TempDir()
	if c, err := loadConfig(dir); err != nil || c.Hostname != "roi" || len(c.Launch["claude"]) != 1 {
		t.Errorf("defaults: %+v, %v", c, err)
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"launch":{"claude":["x","y"]},"hostname":"desk"}`), 0o600)
	if c, err := loadConfig(dir); err != nil || c.Hostname != "desk" || len(c.Launch["claude"]) != 2 || c.Launch["codex"][0] != "codex" || c.Launch["agy"][0] != "agy" {
		t.Errorf("file: %+v, %v", c, err)
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"launch":`), 0o600)
	if c, err := loadConfig(dir); err == nil || c.Launch["claude"][0] != "claude" {
		t.Errorf("a broken file should be reported and defaults used: %+v, %v", c, err)
	}
}

func TestScreenMode(t *testing.T) {
	for foot, want := range map[string]string{
		"  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← 1 agent":  "bypassPermissions",
		"  ⏵⏵ auto mode on (shift+tab to cycle)":                       "auto",
		"  ⏸ manual mode on · ← 1 agent":                               "default",
		"  ⏵⏵ accept edits on (shift+tab to cycle) · esc to interrupt": "acceptEdits",
		"  ⏸ plan mode on (shift+tab to cycle)":                        "plan",
		"  ❯ 1. Yes": "",
	} {
		screen := "turn plan mode on for this\n\n\n\n\n❯ \n────\n  📁 roi • ⚡ Fable\n" + foot
		if got := screenMode(screen); got != want {
			t.Errorf("screenMode(%q) = %q, want %q", foot, got, want)
		}
	}
}

const claudePicker = `▔▔▔▔▔▔▔▔
  Select model
  Your pick is the default for new sessions. For other models, use --model.
    1. Default (recommended)  Use the default model (currently Opus 5.5) ·
                              $4/$20 per Mtok
    2. Opus                   Opus 5.5 · Best for everyday, complex tasks ·
                              $4/$20 per Mtok
  ❯ 3. Fable ✔                Fable 5.2 · Most capable for your hardest and
                              longest-running tasks · $8/$40 per Mtok
    ↓ 2 more
  ◐ Medium effort (default) ←/→ to adjust
  s to use this session only · Enter to save · Esc to cancel`

const codexLevels = `• Model changed to gpt-6.1-sol low
  Select Reasoning Level for GPT-6-Astra
  1. Low               Fast responses with lighter reasoning
› 2. Medium (default)  Balances speed and reasoning depth for everyday tasks
  3. High              Greater reasoning depth for complex problems
  5. More reasoning…   Max and Ultra consume usage limits faster
  enter default · s session · esc back`

func TestParsePicker(t *testing.T) {
	v := parsePicker(claudePicker)
	if v == nil || v.reasoning || len(v.rows) != 3 || !v.scrolls || v.cursor() != 3 {
		t.Fatalf("claude picker: %+v", v)
	}
	if r := v.rows[2]; r.Label != "Fable" || !r.Current || r.Desc != "Fable 5.2 · Most capable for your hardest and longest-running tasks · $8/$40 per Mtok" {
		t.Errorf("row 3: %+v", r)
	}
	if r := v.rows[0]; r.Label != "Default" || !r.Default || rowName("claude", r) != "Default" {
		t.Errorf("row 1: %+v", r)
	}
	if rowName("claude", v.rows[1]) != "Opus 5.5" {
		t.Errorf("name of row 2: %q", rowName("claude", v.rows[1]))
	}
	if !v.hasEffort || v.effort != "Medium" || !v.effortDef {
		t.Errorf("effort: %q %v", v.effort, v.effortDef)
	}
	v = parsePicker(codexLevels)
	if v == nil || !v.reasoning || len(v.rows) != 4 || v.cursor() != 2 || !v.rows[1].Default || v.rows[1].Label != "Medium" || !v.rows[3].more {
		t.Fatalf("codex levels: %+v", v)
	}
	// A picker that has closed leaves no footer under its title.
	if parsePicker("  Select model\n    1. Opus  x\n❯ \n  ⏵⏵ auto mode on") != nil {
		t.Error("closed picker parsed as open")
	}
	if parsePicker("❯ hello\n  ⏵⏵ auto mode on") != nil {
		t.Error("plain screen parsed as a picker")
	}
}

func TestSwitchAsk(t *testing.T) {
	ask := `❯ /model
▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
  Switch model?
  This conversation is cached for the current model. Switching to Opus 5.5 means
  the full history gets re-read. Your next response will be slower and use more tokens.

  ❯ 1. Yes, switch to Opus 5.5
    2. No, go back`
	if a := parseSwitchAsk(ask); a == nil || a.yes != 1 || !a.cursor {
		t.Fatalf("switch question: %+v", a)
	}
	if a := parseSwitchAsk("  Change effort level?\n  ...\n    1. Yes, switch to high\n  ❯ 2. No, go back"); a == nil || a.yes != 1 || a.cursor {
		t.Fatalf("effort question, cursor on no: %+v", a)
	}
	if parseSwitchAsk(claudePicker) != nil || parseSwitchAsk("❯ hello") != nil {
		t.Error("question found where there is none")
	}
	// Only what follows the last /model counts as this switch's result.
	scr := "❯ /model\n  ⎿  Set model to Fable 5.2 for this session only\n❯ /model\n  ⎿  Kept model as Opus 5.5\n❯ "
	if claudeSetRe.MatchString(sinceCommand(scr)) {
		t.Error("an earlier switch's result was read as this one's")
	}
}

func TestModelName(t *testing.T) {
	for id, want := range map[string]string{
		"lamppc/claude/claude-fable-5-2": "Fable 5.2", "claude-sonnet-4-5-20250929": "Sonnet 4.5",
		"lamppc/codex/gpt-6.1-sol": "GPT-6.1-Sol", "<synthetic>": "", "": "",
	} {
		if got := modelName(id); got != want {
			t.Errorf("modelName(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestModelSwitchInTranscript(t *testing.T) {
	if text, kind := cleanUserText("<command-name>/model</command-name>\n<command-message>model</command-message>\n<command-args></command-args>"); text != "" || kind != "" {
		t.Errorf("/model echo: %q %q", text, kind)
	}
	text, kind := cleanUserText("<local-command-stdout>Set model to `Opus 5.5` for this session only with `xhigh` effort</local-command-stdout>")
	if text != "Set model to Opus 5.5 for this session only with xhigh effort" || kind != "note" {
		t.Errorf("switch line: %q %q", text, kind)
	}
}

func TestTranscriptView(t *testing.T) {
	tr := newTranscript("claude", "/x/session.jsonl")
	tr.add(Item{Kind: "user", Text: "go"})
	tr.add(Item{Kind: "tool", ID: "t1", Name: "Bash", Summary: "ls", Input: "ls -la", Pending: true})
	for i := 0; i < 5; i++ {
		tr.add(Item{Kind: "assistant", Text: "step"})
	}

	// With nothing in hand, the phone gets the last n items, without the
	// parts that stay hidden until a step is opened.
	v := tr.View("", -1, 0, 3)
	if v.Delta || v.From != 4 || len(v.Items) != 3 || v.Items[0].Seq != 4 || v.Total != 7 {
		t.Fatalf("first page: %+v", v)
	}
	all := tr.View("", -1, 0, 100)
	if tool := all.Items[1]; tool.Input != "" || !tool.Lazy || tool.Seq != 1 {
		t.Errorf("tool item was not slimmed: %+v", tool)
	}

	// Nothing changed: an empty delta.
	if d := tr.View(v.ID, v.Rev, v.From, 3); !d.Delta || len(d.Items) != 0 {
		t.Errorf("unchanged: %+v", d)
	}
	// A result arrives for the old tool call and a message is added. A phone
	// holding everything gets both; one holding only the tail gets the message.
	tr.items[1].Pending, tr.items[1].Output = false, "total 0"
	tr.touch(1)
	tr.add(Item{Kind: "assistant", Text: "done"})
	if d := tr.View(v.ID, v.Rev, 0, 3); !d.Delta || len(d.Items) != 2 || d.Items[0].Seq != 1 || d.Items[0].Pending || d.Items[1].Seq != 7 {
		t.Errorf("delta from 0: %+v", d.Items)
	}
	if d := tr.View(v.ID, v.Rev, 4, 3); len(d.Items) != 1 || d.Items[0].Text != "done" {
		t.Errorf("delta from 4: %+v", d.Items)
	}
	// A phone holding another reading starts again.
	if d := tr.View("other.0", v.Rev, 4, 3); d.Delta || len(d.Items) != 3 {
		t.Errorf("stale reading: %+v", d)
	}

	older, from, ok := tr.Before(v.ID, 4, 3)
	if !ok || from != 1 || len(older) != 3 || older[0].Seq != 1 {
		t.Errorf("older page: %v %d %+v", ok, from, older)
	}
	if it, ok := tr.Full(v.ID, 1); !ok || it.Input != "ls -la" || it.Output != "total 0" {
		t.Errorf("full item: %v %+v", ok, it)
	}
	if _, ok := tr.Full("other.0", 1); ok {
		t.Error("full item served for another reading")
	}
}

func TestCompress(t *testing.T) {
	h := compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/img" {
			w.Header().Set("Content-Type", "image/png")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.Write([]byte(strings.Repeat(`{"a":1}`, 200)))
	}))
	get := func(path, accept string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		if accept != "" {
			r.Header.Set("Accept-Encoding", accept)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := get("/api/agents", "gzip, br")
	if w.Header().Get("Content-Encoding") != "gzip" || w.Body.Len() >= 1400 {
		t.Fatalf("json was not compressed: %v, %d bytes", w.Header(), w.Body.Len())
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); len(b) != 1400 {
		t.Errorf("round trip gave %d bytes", len(b))
	}
	if w := get("/api/agents", ""); w.Header().Get("Content-Encoding") != "" || w.Body.Len() != 1400 {
		t.Error("compressed for a client that did not ask")
	}
	if w := get("/img", "gzip"); w.Header().Get("Content-Encoding") != "" {
		t.Error("compressed an image")
	}
	if w := get("/api/events", "gzip"); w.Header().Get("Content-Encoding") != "" {
		t.Error("compressed the event stream")
	}
}
