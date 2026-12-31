package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A transcript is the structured conversation read from an agent's own
// session file: Claude Code's JSONL under ~/.claude/projects, a Codex
// rollout under ~/.codex/sessions, or Antigravity's step log under
// ~/.gemini/antigravity-cli/brain. It is read incrementally.

type Diff struct {
	File    string   `json:"file"`
	Added   int      `json:"added"`
	Removed int      `json:"removed"`
	Lines   []string `json:"lines"`
	More    int      `json:"more,omitempty"`
}

type Todo struct {
	Text   string `json:"text"`
	Status string `json:"status"` // pending | in_progress | completed
}

type QOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type Question struct {
	Header   string    `json:"header,omitempty"`
	Question string    `json:"question"`
	Options  []QOption `json:"options"`
	Multi    bool      `json:"multiSelect,omitempty"`
}

type Item struct {
	Kind      string     `json:"kind"` // user | assistant | tool | note
	Text      string     `json:"text,omitempty"`
	TS        string     `json:"ts,omitempty"`
	ID        string     `json:"id,omitempty"`
	Name      string     `json:"name,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	Input     string     `json:"input,omitempty"`
	Output    string     `json:"output,omitempty"`
	Error     bool       `json:"error,omitempty"`
	Pending   bool       `json:"pending,omitempty"`
	Diff      *Diff      `json:"diff,omitempty"`
	Questions []Question `json:"questions,omitempty"`
	// Seq is the item's position in the transcript, which is how the phone
	// names it. Lazy marks an item sent without its input, output and diff
	// lines; the phone asks for those when the step is opened.
	Seq  int  `json:"seq"`
	Lazy bool `json:"lazy,omitempty"`

	rev int // the transcript revision that last changed this item
}

type Transcript struct {
	mu        sync.Mutex
	Path      string
	Kind      string // claude | codex | agy
	offset    int64
	items     []Item
	byID      map[string]int
	plan      []Todo
	mode      string
	model     string // model id of the latest turn
	effort    string // its reasoning effort, where the file records one
	truncated bool
	rev       int
	epoch     int   // counts the times the file was replaced and read afresh
	waiting   []int // agy: tool calls with no result yet, oldest first
}

const (
	tailWindow = 24 << 20 // on first read, only the last 24 MiB of a file is parsed
	maxOutput  = 6000
	maxInput   = 4000
	maxDiff    = 240
)

func newTranscript(kind, path string) *Transcript {
	return &Transcript{Kind: kind, Path: path, byID: map[string]int{}}
}

// Update reads whatever was appended since the last call.
func (t *Transcript) Update() {
	t.mu.Lock()
	defer t.mu.Unlock()
	f, err := os.Open(t.Path)
	if err != nil {
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return
	}
	if st.Size() < t.offset { // file was replaced
		t.offset, t.items, t.byID, t.plan, t.truncated = 0, nil, map[string]int{}, nil, false
		t.waiting = nil
		t.epoch++
	}
	if st.Size() == t.offset {
		return
	}
	skipPartial := false
	if t.offset == 0 && st.Size() > tailWindow {
		t.offset = st.Size() - tailWindow
		t.truncated = true
		skipPartial = true
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReaderSize(f, 1<<20)
	before := len(t.items)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // incomplete last line: leave it for next time
			break
		}
		t.offset += int64(len(line))
		if skipPartial {
			skipPartial = false
			continue
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		switch t.Kind {
		case "codex":
			t.codexLine(line)
		case "agy":
			t.agyLine(line)
		default:
			t.claudeLine(line)
		}
	}
	if len(t.items) != before {
		t.rev++
	}
}

func (t *Transcript) add(it Item) {
	t.rev++
	it.rev = t.rev
	t.items = append(t.items, it)
	if it.ID != "" {
		t.byID[it.ID] = len(t.items) - 1
	}
}

// touch records that item i changed in place.
func (t *Transcript) touch(i int) {
	t.rev++
	t.items[i].rev = t.rev
}

// View is one reading of a transcript for the phone: either its last few
// items, or only the items that changed since a revision the phone has.
type View struct {
	ID        string // names this file and this reading of it
	Items     []Item
	From      int // position of the oldest item the phone holds after this
	Total     int
	Rev       int
	Delta     bool
	Plan      []Todo
	Mode      string
	Truncated bool
}

func (t *Transcript) id() string { return fnv(t.Path) + "." + itoa(t.epoch) }

// slim copies item i for sending, without the parts that stay hidden until
// a step is opened. Those are most of a session's bytes.
func (t *Transcript) slim(i int) Item {
	it := t.items[i]
	it.Seq = i
	if it.Kind == "tool" {
		it.Lazy = it.Input != "" || it.Output != "" || (it.Diff != nil && len(it.Diff.Lines) > 0)
		it.Input, it.Output = "", ""
		if it.Diff != nil {
			d := *it.Diff
			d.Lines = nil
			it.Diff = &d
		}
	}
	return it
}

// View returns the items changed after revision since, from position from
// on, when have names this same reading; otherwise the last n items.
func (t *Transcript) View(have string, since, from, n int) View {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := View{ID: t.id(), Total: len(t.items), Rev: t.rev, Plan: append([]Todo(nil), t.plan...), Mode: t.mode, Truncated: t.truncated, Items: []Item{}}
	if have == v.ID && since >= 0 && since <= t.rev && from >= 0 && from <= len(t.items) {
		v.Delta, v.From = true, from
		for i := from; i < len(t.items); i++ {
			if t.items[i].rev > since {
				v.Items = append(v.Items, t.slim(i))
			}
		}
		return v
	}
	v.From = max(0, len(t.items)-n)
	for i := v.From; i < len(t.items); i++ {
		v.Items = append(v.Items, t.slim(i))
	}
	return v
}

// Before returns up to n items that come before position before.
func (t *Transcript) Before(have string, before, n int) (items []Item, from int, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if have != t.id() || before < 0 || before > len(t.items) {
		return nil, 0, false
	}
	from = max(0, before-n)
	items = []Item{}
	for i := from; i < before; i++ {
		items = append(items, t.slim(i))
	}
	return items, from, true
}

// Full returns item seq whole, with its input, output and diff.
func (t *Transcript) Full(have string, seq int) (Item, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if have != t.id() || seq < 0 || seq >= len(t.items) {
		return Item{}, false
	}
	it := t.items[seq]
	it.Seq = seq
	return it, true
}

// Snapshot returns the last max items and the derived state.
func (t *Transcript) Snapshot(max int) (items []Item, plan []Todo, mode string, truncated bool, rev int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	from := 0
	if len(t.items) > max {
		from = len(t.items) - max
		truncated = true
	}
	items = append([]Item(nil), t.items[from:]...)
	return items, append([]Todo(nil), t.plan...), t.mode, truncated || t.truncated, t.rev
}

// Model returns the model id and reasoning effort of the latest turn.
func (t *Transcript) Model() (id, effort string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.model, t.effort
}

// LastAssistant returns the text of the most recent assistant message.
func (t *Transcript) LastAssistant() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.items) - 1; i >= 0; i-- {
		if t.items[i].Kind == "assistant" {
			return t.items[i].Text
		}
		if t.items[i].Kind == "user" {
			break
		}
	}
	return ""
}

// PendingTool returns the tool call a blocked agent is asking about: the
// most recent one that has no result yet. Antigravity runs a step's calls
// side by side and may be asking about any of them, so there hint, the
// agent's own word on what it wants approved, picks the call it names.
func (t *Transcript) PendingTool(hint string) *Item {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.waiting) > 0 {
		for _, i := range t.waiting {
			if s := t.items[i].Summary; s != "" && strings.Contains(hint, s) {
				it := t.items[i]
				return &it
			}
		}
		it := t.items[t.waiting[0]]
		return &it
	}
	for i := len(t.items) - 1; i >= 0 && i >= len(t.items)-12; i-- {
		if t.items[i].Kind == "tool" && t.items[i].Pending {
			it := t.items[i]
			return &it
		}
		if t.items[i].Kind == "user" {
			break
		}
	}
	return nil
}

// ---- Claude Code ----

type claudeLine struct {
	Type           string          `json:"type"`
	IsSidechain    bool            `json:"isSidechain"`
	IsMeta         bool            `json:"isMeta"`
	Timestamp      string          `json:"timestamp"`
	PermissionMode string          `json:"permissionMode"`
	Message        json.RawMessage `json:"message"`
	ToolUseResult  json.RawMessage `json:"toolUseResult"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

func (t *Transcript) claudeLine(line []byte) {
	// Cheap reject for the bulky bookkeeping records.
	if bytes.Contains(line[:min(len(line), 64)], []byte(`"type":"api-request`)) {
		return
	}
	var l claudeLine
	if json.Unmarshal(line, &l) != nil {
		return
	}
	switch l.Type {
	case "permission-mode":
		if l.PermissionMode != "" && l.PermissionMode != t.mode {
			t.mode = l.PermissionMode
			t.rev++
		}
		return
	case "user", "assistant":
	default:
		return
	}
	if l.IsSidechain || len(l.Message) == 0 {
		return
	}
	var m struct {
		Content json.RawMessage `json:"content"`
		Model   string          `json:"model"`
	}
	if json.Unmarshal(l.Message, &m) != nil {
		return
	}
	if l.Type == "assistant" && m.Model != "" && !strings.HasPrefix(m.Model, "<") && m.Model != t.model {
		t.model = m.Model
		t.rev++
	}
	if l.Type == "user" && l.PermissionMode != "" {
		t.mode = l.PermissionMode
	}
	var blocks []claudeBlock
	if len(m.Content) > 0 && m.Content[0] == '"' {
		var s string
		json.Unmarshal(m.Content, &s)
		blocks = []claudeBlock{{Type: "text", Text: s}}
	} else if json.Unmarshal(m.Content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		switch {
		case l.Type == "user" && b.Type == "text":
			if l.IsMeta {
				continue
			}
			if text, kind := cleanUserText(b.Text); text != "" {
				t.add(Item{Kind: kind, Text: text, TS: l.Timestamp})
			}
		case l.Type == "user" && b.Type == "tool_result":
			i, ok := t.byID[b.ToolUseID]
			if !ok {
				continue
			}
			it := &t.items[i]
			it.Pending = false
			it.Error = b.IsError
			it.Output = clip(blockText(b.Content), maxOutput)
			if d := patchDiff(l.ToolUseResult); d != nil {
				it.Diff = d
			}
			t.touch(i)
		case l.Type == "assistant" && b.Type == "text":
			if s := strings.TrimSpace(b.Text); s != "" {
				t.add(Item{Kind: "assistant", Text: s, TS: l.Timestamp})
			}
		case l.Type == "assistant" && b.Type == "tool_use":
			it := Item{Kind: "tool", ID: b.ID, Name: b.Name, TS: l.Timestamp, Pending: true}
			var in map[string]any
			json.Unmarshal(b.Input, &in)
			it.Summary = toolSummary(b.Name, in)
			it.Input = clip(prettyInput(in), maxInput)
			switch b.Name {
			case "TodoWrite":
				var v struct {
					Todos []struct {
						Content string `json:"content"`
						Status  string `json:"status"`
					} `json:"todos"`
				}
				if json.Unmarshal(b.Input, &v) == nil {
					t.plan = t.plan[:0]
					for _, td := range v.Todos {
						t.plan = append(t.plan, Todo{td.Content, td.Status})
					}
				}
			case "AskUserQuestion":
				var v struct {
					Questions []Question `json:"questions"`
				}
				if json.Unmarshal(b.Input, &v) == nil {
					it.Questions = v.Questions
				}
			}
			t.add(it)
		}
	}
}

var (
	reminderRe = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	cmdNameRe  = regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>`)
	cmdArgsRe  = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
	tagStartRe = regexp.MustCompile(`^<[a-zA-Z][a-zA-Z0-9_-]*>`)
)

// cleanUserText turns a raw user turn into what the person actually typed.
// It returns "" for harness-generated turns.
var modelSetRe = regexp.MustCompile(`<local-command-stdout>(Set model to [^<]+)</local-command-stdout>`)

func cleanUserText(s string) (text, kind string) {
	s = strings.TrimSpace(reminderRe.ReplaceAllString(s, ""))
	if s == "" {
		return "", ""
	}
	// A model switch shows as one line saying what was set, not as a message.
	if m := modelSetRe.FindStringSubmatch(s); m != nil {
		return strings.ReplaceAll(m[1], "`", ""), "note"
	}
	if m := cmdNameRe.FindStringSubmatch(s); m != nil {
		out := strings.TrimSpace(m[1])
		if out == "/model" {
			return "", ""
		}
		if a := cmdArgsRe.FindStringSubmatch(s); a != nil && strings.TrimSpace(a[1]) != "" {
			out += " " + strings.TrimSpace(a[1])
		}
		return out, "user"
	}
	if strings.HasPrefix(s, "[Request interrupted") {
		return "Interrupted", "note"
	}
	if tagStartRe.MatchString(s) || strings.HasPrefix(s, "Caveat:") {
		return "", ""
	}
	return s, "user"
}

func blockText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		json.Unmarshal(raw, &s)
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		if p.Type == "text" || p.Type == "input_text" || p.Type == "output_text" {
			sb.WriteString(p.Text)
		} else if p.Type == "image" {
			sb.WriteString("[image]")
		}
	}
	return sb.String()
}

func patchDiff(raw json.RawMessage) *Diff {
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var v struct {
		FilePath        string `json:"filePath"`
		Type            string `json:"type"`
		Content         string `json:"content"`
		StructuredPatch []struct {
			Lines []string `json:"lines"`
		} `json:"structuredPatch"`
	}
	if json.Unmarshal(raw, &v) != nil || v.FilePath == "" {
		return nil
	}
	var all []string
	for i, h := range v.StructuredPatch {
		if i > 0 {
			all = append(all, "@@")
		}
		all = append(all, h.Lines...)
	}
	if len(all) == 0 && v.Type == "create" {
		for _, ln := range strings.Split(strings.TrimRight(v.Content, "\n"), "\n") {
			all = append(all, "+"+ln)
		}
	}
	return newDiff(v.FilePath, all)
}

// newDiff makes a Diff of unified-diff lines, counted and cut to size.
func newDiff(file string, all []string) *Diff {
	if len(all) == 0 {
		return nil
	}
	d := &Diff{File: file}
	for _, ln := range all {
		if strings.HasPrefix(ln, "+") {
			d.Added++
		} else if strings.HasPrefix(ln, "-") {
			d.Removed++
		}
	}
	if len(all) > maxDiff {
		d.More = len(all) - maxDiff
		all = all[:maxDiff]
	}
	for i, ln := range all {
		all[i] = clip(ln, 400)
	}
	d.Lines = all
	return d
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func toolSummary(name string, in map[string]any) string {
	var s string
	switch name {
	case "Bash":
		s = str(in, "command")
	case "Read", "Edit", "Write", "MultiEdit", "NotebookEdit":
		s = str(in, "file_path", "notebook_path")
	case "Grep", "Glob":
		s = str(in, "pattern")
	case "Agent", "Task":
		s = str(in, "description", "prompt")
	case "WebFetch":
		s = str(in, "url")
	case "WebSearch":
		s = str(in, "query")
	case "Skill":
		s = str(in, "skill")
	case "AskUserQuestion":
		if qs, ok := in["questions"].([]any); ok && len(qs) > 0 {
			if q, ok := qs[0].(map[string]any); ok {
				s = str(q, "question")
			}
		}
	default:
		s = str(in, "description", "command", "file_path", "path", "query", "prompt", "url")
	}
	return clip(strings.Join(strings.Fields(s), " "), 300)
}

func prettyInput(in map[string]any) string {
	if in == nil {
		return ""
	}
	if c := str(in, "command"); c != "" && len(in) <= 4 {
		return c
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		switch v := in[k].(type) {
		case string:
			sb.WriteString(k + ": " + v + "\n")
		default:
			b, _ := json.Marshal(v)
			sb.WriteString(k + ": " + string(b) + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && cut > n-4 && s[cut]&0xC0 == 0x80 { // do not split a UTF-8 sequence
		cut--
	}
	return s[:cut] + "…"
}

// ---- Codex ----

var codexCmdRe = regexp.MustCompile(`cmd:\s*"((?:[^"\\]|\\.)*)"`)

func (t *Transcript) codexLine(line []byte) {
	var l struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		Payload   struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Name      string          `json:"name"`
			CallID    string          `json:"call_id"`
			Input     string          `json:"input"`
			Arguments string          `json:"arguments"`
			Output    json.RawMessage `json:"output"`
			Model     string          `json:"model"`
			Effort    string          `json:"effort"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &l) != nil {
		return
	}
	p := l.Payload
	switch {
	case l.Type == "event_msg" && p.Type == "turn_aborted":
		t.add(Item{Kind: "note", Text: "Interrupted", TS: l.Timestamp})
	case l.Type == "turn_context":
		if p.Model != "" && (p.Model != t.model || p.Effort != t.effort) {
			t.model, t.effort = p.Model, p.Effort
			t.rev++
		}
	case l.Type != "response_item":
		return
	case p.Type == "message" && p.Role == "user":
		s := strings.TrimSpace(blockText(p.Content))
		if s != "" && !tagStartRe.MatchString(s) {
			t.add(Item{Kind: "user", Text: s, TS: l.Timestamp})
		}
	case p.Type == "message" && p.Role == "assistant":
		if s := strings.TrimSpace(blockText(p.Content)); s != "" {
			t.add(Item{Kind: "assistant", Text: s, TS: l.Timestamp})
		}
	case p.Type == "custom_tool_call" || p.Type == "function_call":
		in := p.Input
		if in == "" {
			in = p.Arguments
		}
		sum := in
		if m := codexCmdRe.FindStringSubmatch(in); m != nil {
			var s string
			if json.Unmarshal([]byte(`"`+m[1]+`"`), &s) == nil {
				sum = s
			}
		} else {
			var a map[string]any
			if json.Unmarshal([]byte(in), &a) == nil {
				switch c := a["command"].(type) {
				case string:
					sum = c
				case []any:
					parts := make([]string, 0, len(c))
					for _, x := range c {
						if s, ok := x.(string); ok {
							parts = append(parts, s)
						}
					}
					sum = strings.Join(parts, " ")
				default:
					sum = toolSummary("", a)
				}
			}
		}
		name := p.Name
		if name == "exec" || name == "shell" || name == "exec_command" {
			name = "Bash"
		}
		t.add(Item{Kind: "tool", ID: p.CallID, Name: name, TS: l.Timestamp, Pending: true,
			Summary: clip(strings.Join(strings.Fields(sum), " "), 300), Input: clip(in, maxInput)})
	case p.Type == "custom_tool_call_output" || p.Type == "function_call_output":
		i, ok := t.byID[p.CallID]
		if !ok {
			return
		}
		out := ""
		if len(p.Output) > 0 && p.Output[0] == '"' {
			json.Unmarshal(p.Output, &out)
			if strings.HasPrefix(out, "[") { // a JSON-encoded block list
				if s := blockText(json.RawMessage(out)); s != "" {
					out = s
				}
			}
		} else {
			out = blockText(p.Output)
		}
		t.items[i].Pending = false
		t.items[i].Output = clip(out, maxOutput)
		t.touch(i)
	}
}

// ---- Antigravity ----

// Antigravity's log has one line per finished step. A model step lists its
// tool calls, and each call's result follows as a step of its own, in the
// same order; nothing but that order ties a result to its call.

var (
	agyRequestRe = regexp.MustCompile(`(?s)<USER_REQUEST>\n?(.*?)\n?</USER_REQUEST>`)
	agyStampRe   = regexp.MustCompile(`^(?:(?:Created|Completed) At: [^\n]*\n?)+`)
	agyEffortRe  = regexp.MustCompile(`^(.+)-(minimal|low|medium|high|xhigh|max)$`)
)

func (t *Transcript) agyLine(line []byte) {
	var l struct {
		Type      string          `json:"type"`
		Source    string          `json:"source"`
		Status    string          `json:"status"`
		CreatedAt string          `json:"created_at"`
		Content   json.RawMessage `json:"content"`
		Model     string          `json:"model"`
		ToolCalls []struct {
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"tool_calls"`
	}
	if json.Unmarshal(line, &l) != nil {
		return
	}
	content := blockText(l.Content)
	// A call still waiting when the turn moves on was cancelled.
	settle := func() {
		for _, i := range t.waiting {
			t.items[i].Pending = false
			t.touch(i)
		}
		t.waiting = nil
	}
	switch {
	case l.Type == "USER_INPUT":
		settle()
		s := strings.TrimSpace(content)
		if m := agyRequestRe.FindStringSubmatch(content); m != nil {
			s = strings.TrimSpace(m[1])
		} else if tagStartRe.MatchString(s) {
			return
		}
		if s != "" {
			t.add(Item{Kind: "user", Text: s, TS: l.CreatedAt})
		}
	case l.Type == "PLANNER_RESPONSE":
		settle()
		if l.Model != "" {
			id, effort := l.Model, ""
			if m := agyEffortRe.FindStringSubmatch(id); m != nil {
				id, effort = m[1], m[2]
			}
			if id != t.model || effort != t.effort {
				t.model, t.effort = id, effort
				t.rev++
			}
		}
		if s := strings.TrimSpace(content); s != "" {
			t.add(Item{Kind: "assistant", Text: s, TS: l.CreatedAt})
		}
		for _, c := range l.ToolCalls {
			it := Item{Kind: "tool", TS: l.CreatedAt, Pending: true}
			it.Name, it.Summary, it.Input, it.Diff = agyTool(c.Name, c.Args)
			if c.Name == "update_steps" {
				steps, _ := c.Args["steps"].([]any)
				t.plan = t.plan[:0]
				for _, x := range steps {
					if m, ok := x.(map[string]any); ok {
						status := str(m, "status")
						if status == "done" {
							status = "completed"
						}
						t.plan = append(t.plan, Todo{str(m, "title"), status})
					}
				}
			}
			t.add(it)
			t.waiting = append(t.waiting, len(t.items)-1)
		}
	case l.Type == "CHECKPOINT":
		t.add(Item{Kind: "note", Text: "Conversation compacted", TS: l.CreatedAt})
	case l.Source == "MODEL" && len(t.waiting) > 0:
		i := t.waiting[0]
		t.waiting = t.waiting[1:]
		it := &t.items[i]
		it.Pending = false
		it.Error = l.Status == "ERROR" || l.Status == "INVALID"
		it.Output = clip(strings.TrimSpace(agyStampRe.ReplaceAllString(content, "")), maxOutput)
		t.touch(i)
	}
}

// agyTool describes one Antigravity tool call under the name the phone
// knows that kind of step by.
func agyTool(name string, in map[string]any) (display, summary, input string, diff *Diff) {
	path := str(in, "Path", "AbsolutePath", "TargetFile", "DirectoryPath", "SearchPath")
	display, summary = name, path
	switch name {
	case "run_command":
		display, summary = "Bash", str(in, "CommandLine")
		input = summary
	case "read_file", "view_file":
		display = "Read"
	case "edit_file":
		display = "Edit"
		diff = textDiff(path, str(in, "Target"), str(in, "Replacement"))
	case "replace_file_content", "multi_replace_file_content":
		display = "Edit"
	case "write_file", "write_to_file":
		display = "Write"
		diff = textDiff(path, "", str(in, "Content", "CodeContent"))
	case "list_dir":
		display = "List"
	case "grep_search":
		display, summary = "Grep", str(in, "Query")
	case "search_web":
		display, summary = "WebSearch", str(in, "query")
	case "update_steps":
		display, summary = "Steps", ""
		if steps, ok := in["steps"].([]any); ok {
			for _, x := range steps {
				if m, ok := x.(map[string]any); ok && (summary == "" || str(m, "status") == "in_progress") {
					summary = str(m, "title")
				}
			}
		}
	default:
		summary = firstNonEmpty(str(in, "toolSummary", "CommandLine", "Description", "Reason", "query", "Query", "Url"), path)
	}
	summary = clip(strings.Join(strings.Fields(summary), " "), 300)
	if input == "" {
		shown := map[string]any{}
		for k, v := range in {
			if k != "toolSummary" && k != "toolAction" {
				shown[k] = v
			}
		}
		input = prettyInput(shown)
	}
	return display, summary, clip(input, maxInput), diff
}

// textDiff shows old text giving way to new, without the lines that open
// and close both.
func textDiff(file, old, new string) *Diff {
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(strings.TrimRight(s, "\n"), "\n")
	}
	a, b := split(old), split(new)
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	var all []string
	for _, ln := range a {
		all = append(all, "-"+ln)
	}
	for _, ln := range b {
		all = append(all, "+"+ln)
	}
	return newDiff(file, all)
}

// ---- locating transcripts ----

// claudeTranscriptPath maps a Claude Code process to its session file.
func claudeTranscriptPath(home string, pid int) string {
	b, err := os.ReadFile(filepath.Join(home, ".claude", "sessions", itoa(pid)+".json"))
	if err != nil {
		return ""
	}
	var v struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(b, &v) != nil || v.SessionID == "" || strings.ContainsAny(v.SessionID, "/*?[") {
		return ""
	}
	m, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", v.SessionID+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// Codex keeps its rollout open for writing. The session picker can also
// have other conversations open for reading.
func codexOpenFiles() map[int][]string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-c", "codex", "-Fpfan0").Output()
	if err != nil {
		return nil
	}
	return codexWriters(out)
}

// lsof -F0 separates fields with NUL and records with NUL followed by LF.
// A p record identifies the process that owns the following file records.
func codexWriters(out []byte) map[int][]string {
	files := map[int][]string{}
	pid := 0
	for record := range strings.SplitSeq(string(out), "\x00\n") {
		if p, ok := strings.CutPrefix(record, "p"); ok {
			pid = atoi(p, 0)
			continue
		}
		var path string
		writable := false
		for field := range strings.SplitSeq(record, "\x00") {
			switch {
			case field == "aw" || field == "au": // write-only or read/write
				writable = true
			case strings.HasPrefix(field, "n"):
				path = field[1:]
			}
		}
		if pid > 0 && writable && strings.HasSuffix(path, ".jsonl") {
			files[pid] = append(files[pid], path)
		}
	}
	return files
}

// Rex may report a launcher (bun, node or a shell) as the foreground
// process. Only consider rollouts owned by that pane's process tree.
func (s processSnapshot) codexTranscriptPath(home string, pid int) string {
	sessions, err := filepath.EvalSymlinks(filepath.Join(home, ".codex", "sessions"))
	if err != nil || pid <= 0 {
		return ""
	}
	files := s.codexFiles()
	if len(files) == 0 {
		return ""
	}
	var found string
	for _, owner := range append([]int{pid}, s.descendants(pid)...) {
		for _, path := range files[owner] {
			rel, ok := strings.CutPrefix(path, sessions+"/")
			if !ok || path == found {
				continue
			}
			if match, _ := filepath.Match("*/*/*/rollout-*.jsonl", rel); !match || !codexMainThread(path) {
				continue
			}
			if found != "" {
				return "" // multiple main threads: no safe way to choose
			}
			found = path
		}
	}
	return found
}

// One Codex process can also be writing several subagent rollouts.
func codexMainThread(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	// As in older rollouts, allow a few records before session_meta.
	r := bufio.NewReaderSize(io.LimitReader(f, 1<<20), 32<<10)
	for range 5 {
		line, err := r.ReadBytes('\n')
		var header struct {
			Type    string `json:"type"`
			Payload *struct {
				Source         any    `json:"source"`
				ThreadSource   string `json:"thread_source"`
				ParentThreadID string `json:"parent_thread_id"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &header) == nil && header.Type == "session_meta" {
			m := header.Payload
			if m == nil || m.ParentThreadID != "" || m.ThreadSource == "subagent" {
				return false
			}
			// A subagent source can be {"subagent":{"thread_spawn":...}}.
			source, _ := m.Source.(map[string]any)
			_, subagent := source["subagent"]
			return !subagent && m.Source != "subagent"
		}
		if err != nil {
			break
		}
	}
	return false
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Antigravity keeps no record of which process holds which conversation,
// but each process writes a log of its own that starts with its pid and
// names every conversation it opens.
var (
	agyPidRe  = regexp.MustCompile(`process with pid (\d+)`)
	agyConvRe = regexp.MustCompile(`(?:Streaming|Created) conversation ([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})`)
	agyMu     sync.Mutex
	agyLogs   = map[string]*agyLog{} // log path -> what has been read of it
)

type agyLog struct {
	pid    int
	offset int64
	conv   string // the conversation opened last
}

func agyDir(home string) string { return filepath.Join(home, ".gemini", "antigravity-cli") }

// agyConversation returns the id of the conversation process pid has open.
func agyConversation(home string, pid int) string {
	names, _ := filepath.Glob(filepath.Join(agyDir(home), "log", "cli-*.log"))
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // named by start time: newest first
	agyMu.Lock()
	defer agyMu.Unlock()
	for p := range agyLogs {
		if _, found := slices.BinarySearchFunc(names, p, func(a, b string) int { return strings.Compare(b, a) }); !found {
			delete(agyLogs, p)
		}
	}
	for _, p := range names {
		lg := agyLogs[p]
		if lg == nil {
			lg = &agyLog{}
			agyLogs[p] = lg
		}
		lg.read(p)
		if lg.pid == pid { // a pid used twice belongs to the newer log
			return lg.conv
		}
	}
	return ""
}

// read takes in the whole lines added to the log since the last call.
func (lg *agyLog) read(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.Size() <= lg.offset {
		return
	}
	if _, err := f.Seek(lg.offset, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		if lg.offset == 0 {
			if m := agyPidRe.FindSubmatch(line); m != nil {
				lg.pid, _ = strconv.Atoi(string(m[1]))
			}
		}
		lg.offset += int64(len(line))
		if m := agyConvRe.FindSubmatch(line); m != nil {
			lg.conv = string(m[1])
		}
	}
}

// agyTranscriptPath maps an Antigravity process to its conversation's log.
func agyTranscriptPath(home string, pid int) string {
	conv := agyConversation(home, pid)
	if conv == "" {
		return ""
	}
	p := filepath.Join(agyDir(home), "brain", conv, ".system_generated", "logs", "transcript_full.jsonl")
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

var agyTitleRe = regexp.MustCompile(`(?m)^title:\s*"((?:[^"\\]|\\.)*)"`)

// agyTitle is the name Antigravity gave the conversation behind a transcript.
func agyTitle(home, transcript string) string {
	rel, err := filepath.Rel(filepath.Join(agyDir(home), "brain"), transcript)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	conv, _, _ := strings.Cut(rel, string(filepath.Separator))
	b, err := os.ReadFile(filepath.Join(agyDir(home), "annotations", conv+".pbtxt"))
	if err != nil {
		return ""
	}
	m := agyTitleRe.FindSubmatch(b)
	if m == nil {
		return ""
	}
	if s, err := strconv.Unquote(`"` + string(m[1]) + `"`); err == nil {
		return s
	}
	return string(m[1])
}
