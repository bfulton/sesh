package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const sample = `{"type":"queue-operation","operation":"enqueue"}
{"type":"user","message":{"role":"user","content":"Please fix the bug"},"uuid":"u1"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"secret reasoning","signature":"abc"}]}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Looking now."},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls -la"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"file1\nfile2"}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":[{"type":"text","text":"denied"},{"type":"image","source":{}}]}]}}
{"type":"user","isMeta":true,"message":{"role":"user","content":"harness note"}}
{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"subagent chatter"}]}}
{"type":"attachment","attachment":{"type":"date"}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Fixed it."}]}}
`

func TestParse(t *testing.T) {
	got, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{"user", "Please fix the bug"},
		{"assistant", "Looking now."},
		{"tool_call", `Bash {"command":"ls -la"}`},
		{"tool_result", "file1\nfile2"},
		{"tool_result", "[error] denied\n[image]"},
		{"assistant", "Fixed it."},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %#v, want %#v", i, got[i], want[i])
		}
	}
}

func TestRenderFitsBudget(t *testing.T) {
	var entries []Entry
	for i := 0; i < 200; i++ {
		entries = append(entries,
			Entry{"user", "question " + strings.Repeat("q", 50)},
			Entry{"tool_call", "Bash " + strings.Repeat("c", 3000)},
			Entry{"tool_result", "START" + strings.Repeat("é", 5000) + "END"},
			Entry{"assistant", "answer " + strings.Repeat("a", 50)})
	}
	for _, budget := range []int{1 << 20, 200_000, 50_000, 5_000} {
		s := Render(entries, "2026-10-10", "claude-code", budget)
		if len(s) > budget {
			t.Errorf("budget %d: rendered %d bytes", budget, len(s))
		}
		if !utf8.ValidString(s) {
			t.Errorf("budget %d: invalid UTF-8", budget)
		}
		if !strings.Contains(s, "answer "+strings.Repeat("a", 50)) {
			t.Errorf("budget %d: newest assistant text missing", budget)
		}
	}
	// A generous budget keeps tool output start and end and all user text.
	s := Render(entries, "d", "src", 1<<22)
	if strings.Count(s, "--- user\n") != 200 || !strings.Contains(s, "START") || !strings.Contains(s, "END") {
		t.Error("generous budget dropped content")
	}
	// A tight budget omits the oldest entries and says so.
	if s := Render(entries, "d", "src", 5_000); !strings.Contains(s[:600], "earlier entries omitted to fit]") {
		t.Error("tight budget did not mark omitted entries")
	}
}

// The conversation outlasts tool output: tool calls and results shrink to
// stubs before any user or assistant message is left out.
func TestRenderKeepsConversationOverTools(t *testing.T) {
	var entries []Entry
	for i := 0; i < 200; i++ {
		entries = append(entries,
			Entry{"user", fmt.Sprintf("question %d %s", i, strings.Repeat("q", 50))},
			Entry{"tool_call", "Bash {\"command\":\"go test ./...\"}\n" + strings.Repeat("c", 3000)},
			Entry{"tool_result", strings.Repeat("r", 5000)},
			Entry{"assistant", "answer " + strings.Repeat("a", 50)})
	}
	s := Render(entries, "d", "src", 60_000)
	if len(s) > 60_000 {
		t.Fatalf("rendered %d bytes", len(s))
	}
	if n := strings.Count(s, "--- user\n"); n != 200 || strings.Contains(s, "omitted to fit") {
		t.Errorf("kept %d of 200 user messages; want all, with tool output cut instead", n)
	}
	if !strings.Contains(s, "--- tool call: Bash {\"command\":\"go test ./...\"} …\n") || !strings.Contains(s, "--- tool result\n[… 5000 chars …]\n") {
		t.Errorf("tool stubs missing:\n%s", s[:800])
	}
}

// When not even the newest message fits whole, it is trimmed, keeping its
// start and end, rather than left out with everything else.
func TestRenderTrimsAnOversizedLastMessage(t *testing.T) {
	entries := []Entry{
		{"user", "first question"},
		{"assistant", "LAST-START " + strings.Repeat("é", 10_000) + " LAST-END"},
	}
	for _, budget := range []int{8_000, 2_000, 300} {
		s := Render(entries, "d", "src", budget)
		// A budget smaller than the header itself can't be met.
		if budget >= 2_000 && len(s) > budget || !utf8.ValidString(s) {
			t.Errorf("budget %d: rendered %d bytes, valid UTF-8 %v", budget, len(s), utf8.ValidString(s))
		}
		if budget >= 2_000 && (!strings.Contains(s, "LAST-START") || !strings.Contains(s, "LAST-END") || !strings.Contains(s, "1 earlier entries omitted")) {
			t.Errorf("budget %d: the newest message's start and end are missing:\n%s", budget, s)
		}
	}
}

// A transcript with no messages renders as its header, whatever the budget.
func TestRenderEmpty(t *testing.T) {
	if s := Render(nil, "d", "src", 10); !strings.HasPrefix(s, "[sesh] Restored record") {
		t.Errorf("Render(nil) = %q", s)
	}
}

func TestTrim(t *testing.T) {
	if got := trim("short", 100); got != "short" {
		t.Errorf("trim short = %q", got)
	}
	got := trim(strings.Repeat("x", 100)+strings.Repeat("y", 100), 20)
	if !strings.HasPrefix(got, "xxxxxxxxxx[… 180 chars …]") || !strings.HasSuffix(got, "yyyyyyyyyy") {
		t.Errorf("trim = %q", got)
	}
}

// The names that Claude Code 2.1.358 gives such folders.
func TestProjectDir(t *testing.T) {
	for cwd, name := range map[string]string{
		"/tmp/claude-0/-home-user-sesh/a.b_c d": "-tmp-claude-0--home-user-sesh-a-b-c-d",
		"/home/me/café 日本 🙂":                    "-home-me-caf-------",
		"/home/me/" + strings.Repeat("x", 191):  "-home-me-" + strings.Repeat("x", 191),
		"/home/me/" + strings.Repeat("x", 192):  "-home-me-" + strings.Repeat("x", 191) + "-9aaahi",
		"/home/me/" + strings.Repeat("y", 192):  "-home-me-" + strings.Repeat("y", 191) + "-eyqane",
	} {
		if got, want := ProjectDir("/root", cwd), filepath.Join("/root", ".claude", "projects", name); got != want {
			t.Errorf("ProjectDir(%q) = %q, want %q", cwd, got, want)
		}
	}
}

func TestFolder(t *testing.T) {
	in := "not JSON\n" + `{"type":"summary"}` + "\n" + `{"type":"user","cwd":"/elsewhere"}` + "\n" +
		`{"type":"user","cwd":"/home/u/my.app"}` + "\n" + `{"type":"user","cwd":"/home/u/my-app"}` + "\n"
	for dir, want := range map[string]string{"-home-u-my-app": "/home/u/my.app", "-elsewhere": "/elsewhere", "-moved-away": ""} {
		if got := Folder(filepath.Join("/h/.claude/projects", dir, "s.jsonl"), []byte(in)); got != want {
			t.Errorf("in %s: %q, want %q", dir, got, want)
		}
	}
}

func TestWriteNative(t *testing.T) {
	home := t.TempDir()
	in := `{"type":"user","sessionId":"old","cwd":"/src","uuid":"u1","parentUuid":null,"message":{"role":"user","content":"hi"}}
{"type":"assistant","sessionId":"old","cwd":"/src","uuid":"a1","parentUuid":"u1","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}
{"type":"last-prompt","sessionId":"old","lastPrompt":"hi","leafUuid":"a1"}
`
	path, err := WriteNative([]byte(in), Native{Home: home, Cwd: "/dst/repo", SessionID: "new-id"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(ProjectDir(home, "/dst/repo"), "new-id.jsonl"); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	data, _ := os.ReadFile(path)
	out := string(data)
	if strings.Contains(out, `"old"`) || strings.Contains(out, `"/src"`) {
		t.Errorf("old session id or cwd survived:\n%s", out)
	}
	if strings.Count(out, `"sessionId":"new-id"`) != 3 || strings.Count(out, `"cwd":"/dst/repo"`) != 2 {
		t.Errorf("rewrite incomplete:\n%s", out)
	}
	for _, keep := range []string{`"parentUuid":"u1"`, `"leafUuid":"a1"`, `"text":"hello"`} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %s:\n%s", keep, out)
		}
	}
	if _, err := WriteNative([]byte(in), Native{Home: home, Cwd: "/dst/repo", SessionID: "new-id"}); err == nil {
		t.Error("overwrote an existing session file")
	}
}

// TestRealTranscript parses and renders a real transcript when one is given.
func TestRealTranscript(t *testing.T) {
	path := os.Getenv("SESH_TEST_TRANSCRIPT")
	if path == "" {
		t.Skip("set SESH_TEST_TRANSCRIPT to a transcript path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range entries {
		kinds[e.Kind]++
	}
	t.Logf("%d bytes -> %d entries %v", len(data), len(entries), kinds)
	for _, budget := range []int{1 << 30, 300_000, 100_000} {
		s := Render(entries, "now", "claude-code", budget)
		t.Logf("budget %d -> %d bytes, omitted marker: %v", budget, len(s), strings.Contains(s[:min(len(s), 600)], "earlier entries omitted to fit]"))
		if len(s) > budget {
			t.Errorf("over budget")
		}
	}
}

func TestReadMeta(t *testing.T) {
	in := `{"type":"user","timestamp":"2026-10-10T10:00:00Z","cwd":"/w","gitBranch":"main","message":{"role":"user","content":"<command-name>x</command-name>"}}
{"type":"user","timestamp":"2026-10-10T10:00:01Z","cwd":"/w","message":{"role":"user","content":"Fix the login bug\nmore detail"}}
{"type":"assistant","timestamp":"2026-10-10T10:05:00Z","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}
{"type":"ai-title","aiTitle":"Login bug fix"}
`
	m := ReadMeta([]byte(in))
	if m.Title != "Login bug fix" || m.Cwd != "/w" || m.Branch != "main" || m.Messages != 3 {
		t.Errorf("meta = %+v", m)
	}
	if m.Started.Format(time.RFC3339) != "2026-10-10T10:00:00Z" || m.Updated.Format(time.RFC3339) != "2026-10-10T10:05:00Z" {
		t.Errorf("times = %v %v", m.Started, m.Updated)
	}
	m = ReadMeta([]byte(in + `{"type":"custom-title","customTitle":"Mine"}` + "\n"))
	if m.Title != "Mine" {
		t.Errorf("custom title not preferred: %q", m.Title)
	}
	m = ReadMeta([]byte(strings.Split(in, "\n{\"type\":\"ai-title\"")[0]))
	if m.Title != "Fix the login bug" {
		t.Errorf("fallback title = %q", m.Title)
	}
	// A prompt with a picture, after a note that another was interrupted.
	m = ReadMeta([]byte(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<ide_opened_file>a.go</ide_opened_file>"},{"type":"image"},{"type":"text","text":"What is this?"}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"ok"}]}}
`))
	if m.Title != "What is this?" || m.Messages != 2 {
		t.Errorf("with a picture: %+v", m)
	}
}

// Claude Code moves a session by moving its transcript and appending a
// relocated record; the session's folder and branch are its latest.
func TestReadMetaFollowsMoves(t *testing.T) {
	in := `{"type":"user","cwd":"/repo","gitBranch":"main","message":{"role":"user","content":"start"}}
{"type":"relocated","relocatedCwd":"/repo/.claude/worktrees/w1"}
`
	if m := ReadMeta([]byte(in)); m.Cwd != "/repo/.claude/worktrees/w1" || m.Branch != "main" {
		t.Errorf("after the move: %+v", m)
	}
	in += `{"type":"user","cwd":"/repo/.claude/worktrees/w1","gitBranch":"w1","message":{"role":"user","content":"go on"}}
{"type":"assistant","isSidechain":true,"cwd":"/elsewhere","gitBranch":"x","message":{"role":"assistant","content":[{"type":"text","text":"subagent"}]}}
`
	if m := ReadMeta([]byte(in)); m.Cwd != "/repo/.claude/worktrees/w1" || m.Branch != "w1" {
		t.Errorf("after more messages: %+v", m)
	}
}

// A compacted session: claude --resume follows parents from the last message
// back to the compaction boundary, so it loads the prompt after it, plus the
// prompt of the turn the compaction interrupted, which the summary names.
func TestReadResumable(t *testing.T) {
	in := `{"type":"user","uuid":"p1","parentUuid":null,"message":{"role":"user","content":"first prompt"}}
{"type":"assistant","uuid":"a1","parentUuid":"p1","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{}}]}}
{"type":"user","uuid":"r1","parentUuid":"a1","message":{"role":"user","content":[{"type":"tool_result","content":"ok"}]}}
{"type":"user","uuid":"p2","parentUuid":"r1","message":{"role":"user","content":[{"type":"text","text":"second prompt"}]}}
{"type":"user","uuid":"s1","parentUuid":"p2","isSidechain":true,"message":{"role":"user","content":"subagent task"}}
{"type":"system","subtype":"compact_boundary","uuid":"b1","parentUuid":null,"logicalParentUuid":"p2"}
{"type":"user","uuid":"c1","parentUuid":"b1","isCompactSummary":true,"summarizedTurnPromptUuids":["p2"],"message":{"role":"user","content":"This session is being continued…"}}
{"type":"user","uuid":"m1","parentUuid":"c1","isMeta":true,"message":{"role":"user","content":"harness note"}}
{"type":"user","uuid":"p3","parentUuid":"m1","message":{"role":"user","content":"third prompt"}}
{"type":"assistant","uuid":"a3","parentUuid":"p3","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
{"type":"last-prompt","lastPrompt":"third prompt","leafUuid":"a3"}
`
	got := ReadResumable([]byte(in))
	if want := (Resumable{Compactions: 1, Prompts: 3, Loaded: 2}); got != want {
		t.Errorf("ReadResumable = %+v, want %+v", got, want)
	}
	entries, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Text, "continued") {
			t.Errorf("compaction summary parsed as a message: %+v", e)
		}
	}
	if got := ReadResumable([]byte(in[:strings.Index(in, `{"type":"system"`)])); got != (Resumable{Prompts: 2, Loaded: 2}) {
		t.Errorf("uncompacted: %+v", got)
	}
}

// A compaction's summary stands for the turns before it where they are missing,
// as in the transcript that Claude Code rebuilds in a new container.
func TestSummaryOfMissingTurns(t *testing.T) {
	said := func(uuid, parent, text string) string {
		return `{"type":"user","uuid":"` + uuid + `","parentUuid":"` + parent + `","message":{"role":"user","content":"` + text + `"}}` + "\n"
	}
	compacted := func(n, last string) string {
		return `{"type":"system","subtype":"compact_boundary","uuid":"b` + n + `","parentUuid":null,"logicalParentUuid":"` + last + `"}
{"type":"user","uuid":"s` + n + `","parentUuid":"b` + n + `","isCompactSummary":true,"message":{"role":"user","content":"Summary ` + n + `"}}
`
	}
	first := `{"type":"mode","mode":"default"}` + "\n" + said("u1", "", "one") + said("u2", "u1", "two")
	second := compacted("1", "u2") + said("u3", "s1", "three") + said("u4", "u3", "four")
	third := compacted("2", "u4") + said("u5", "s2", "five")
	for _, c := range []struct{ name, in, want, title string }{
		{"whole", first + second + third, "one two three four five", "one"},
		{"from the first compaction on", second + third, "summary: Summary 1, three four five", "three"},
		{"from the last one on", third, "summary: Summary 2, five", "five"},
		{"with the end of the turn before it", said("u4", "u3", "four") + third, "four, summary: Summary 2, five", "four"},
		{"without the turns between two saves", first + third, "one two, summary: Summary 2, five", "one"},
		{"with a turn missing", first + strings.Replace(second, `"uuid":"u3"`, `"uuid":"x"`, 1) + third, "one two three four, summary: Summary 2, five", "one"},
	} {
		entries, err := Parse([]byte(c.in))
		if err != nil {
			t.Fatal(err)
		}
		var got strings.Builder
		for _, e := range entries {
			if e.Kind == "summary" {
				got.WriteString(", summary: " + e.Text + ",")
			} else {
				got.WriteString(" " + e.Text)
			}
		}
		if g := strings.Trim(got.String(), ", "); g != c.want {
			t.Errorf("%s: %s, want %s", c.name, g, c.want)
		}
		m := ReadMeta([]byte(c.in))
		if n := strings.Count(c.in, `"type":"user"`) - strings.Count(c.in, "isCompactSummary"); m.Title != c.title || m.Messages != n {
			t.Errorf("%s: title %q and %d messages, want %q and %d", c.name, m.Title, m.Messages, c.title, n)
		}
	}
	entries, _ := Parse([]byte(third))
	if r := Render(entries, "", "", 10000); !strings.Contains(r, "\n--- summary of turns that this record doesn't have\nSummary 2\n\n--- user\nfive\n") {
		t.Errorf("rendered as:\n%s", r)
	}
}

// Issue #2: a copy must not carry the original's live bindings, and leaving
// out a message must not break the chain claude --resume follows.
func TestWriteNativeDropsBindings(t *testing.T) {
	home := t.TempDir()
	in := `{"type":"user","sessionId":"old","uuid":"u1","parentUuid":null,"message":{"role":"user","content":"hi"}}
{"type":"system","subtype":"bridge_status","sessionId":"old","uuid":"b1","parentUuid":"u1","url":"https://claude.ai/code/session_X"}
{"type":"system","subtype":"bridge_status","sessionId":"old","uuid":"b2","parentUuid":"b1","url":"https://claude.ai/code/session_X"}
{"type":"attachment","sessionId":"old","uuid":"p1","parentUuid":"b2","attachment":{"type":"prompt_snapshot","prompt":"memory at /orig/memory"}}
{"type":"attachment","sessionId":"old","uuid":"p2","parentUuid":"p1","attachment":{"type":"file","path":"/orig/file"}}
{"type":"assistant","sessionId":"old","uuid":"a1","parentUuid":"p1","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}
{"type":"system","subtype":"compact_boundary","sessionId":"old","uuid":"c1","parentUuid":null,"logicalParentUuid":"b2"}
{"type":"bridge-session","sessionId":"old","bridgeSessionId":"cse_X","lastSequenceNum":14500}
{"type":"worktree-state","sessionId":"old","worktreeSession":{"worktreePath":"/orig/wt"}}
{"type":"relocated","sessionId":"old","relocatedCwd":"/orig"}
{"type":"dev-mods","sessionId":"old"}
{"type":"artifact-comment-monitor","sessionId":"old"}
{"type":"artifact-autoreact-ledger","sessionId":"old"}
{"type":"custom-title","sessionId":"old","customTitle":"kept"}
`
	path, err := WriteNative([]byte(in), Native{Home: home, Cwd: "/dst", SessionID: "new"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	out := string(data)
	for _, gone := range []string{"cse_X", "session_X", "bridge-session", "worktree-state", "relocated", "dev-mods", "artifact-", "prompt_snapshot", `"b1"`, `"b2"`, `"p1"`} {
		if strings.Contains(out, gone) {
			t.Errorf("%s survived:\n%s", gone, out)
		}
	}
	for _, keep := range []string{`"parentUuid":"u1"`, `"logicalParentUuid":"u1"`, `"customTitle":"kept"`, `"text":"hello"`, `"path":"/orig/file"`} {
		if !strings.Contains(out, keep) {
			t.Errorf("missing %s:\n%s", keep, out)
		}
	}
	if n := strings.Count(out, `"parentUuid":"u1"`); n != 2 {
		t.Errorf("%d messages follow u1, want 2:\n%s", n, out)
	}
	if n := strings.Count(out, "\n"); n != 5 {
		t.Errorf("wrote %d records, want 5:\n%s", n, out)
	}
}

func TestWriteNativeRefusesUnsafeFiles(t *testing.T) {
	for _, p := range []string{"../escape", "tool-results/../../escape", "/etc/x", "tool-results", "tool-results/", "other/x", `tool-results\..\x`} {
		home := t.TempDir()
		_, err := WriteNative([]byte(`{"type":"user"}`+"\n"), Native{Home: home, Cwd: "/dst", SessionID: "new", Files: map[string][]byte{p: []byte("x")}})
		if err == nil {
			t.Errorf("accepted session file %q", p)
		}
	}
	home := t.TempDir()
	if _, err := WriteNative([]byte(`{"type":"user"}`+"\n"), Native{Home: home, Cwd: "/dst", SessionID: "new", Files: map[string][]byte{"tool-results/a/b.txt": []byte("x")}}); err != nil {
		t.Errorf("refused a nested tool output: %v", err)
	}
}
