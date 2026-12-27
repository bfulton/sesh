package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bfulton/sesh/internal/sesh"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
	"github.com/bfulton/sesh/internal/vault"
)

// skill runs a /sesh command through the hook and returns the output it
// hands Claude, or "" if the hook stayed silent.
func skill(t *testing.T, ev hookInput) string {
	t.Helper()
	ev.Event = "UserPromptExpansion"
	data, _ := json.Marshal(ev)
	var out strings.Builder
	if err := cmdHook(strings.NewReader(string(data)), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() == 0 {
		return ""
	}
	var resp struct {
		HookSpecificOutput struct{ HookEventName, AdditionalContext string }
	}
	if err := json.Unmarshal([]byte(out.String()), &resp); err != nil || resp.HookSpecificOutput.HookEventName != "UserPromptExpansion" {
		t.Fatalf("bad hook output %q: %v", out.String(), err)
	}
	return resp.HookSpecificOutput.AdditionalContext
}

// stop sends a Stop event and returns the stopReason it hands Claude, if any.
func stop(t *testing.T, sessionID string) string {
	t.Helper()
	t.Setenv("SESH_HOOK_DETACHED", "1") // save in this process, not a detached copy
	data, _ := json.Marshal(hookInput{Event: "Stop", SessionID: sessionID})
	var out strings.Builder
	if err := cmdHook(strings.NewReader(string(data)), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() == 0 {
		return ""
	}
	var resp struct {
		Continue   *bool
		StopReason string
	}
	if err := json.Unmarshal([]byte(out.String()), &resp); err != nil || resp.Continue == nil || *resp.Continue {
		t.Fatalf("bad Stop output %q: %v", out.String(), err)
	}
	return resp.StopReason
}

// /sesh's arguments are data: shell syntax in them runs nothing, and text
// shaped like a flag is an argument, not a flag. Only its five commands run.
func TestHookSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SESH_HOME", filepath.Join(home, ".sesh"))
	key, _ := token.New()
	t.Setenv("SESH_KEY", key.String())
	t.Setenv("SESH_STORE", "file://"+filepath.Join(home, "store"))
	claudeEnv(t, true, true)
	tp := filepath.Join(home, "s.jsonl")
	os.WriteFile(tp, []byte(`{"type":"ai-title","aiTitle":"Token format"}
{"type":"user","message":{"role":"user","content":"Which alphabet for share tokens?"}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Crockford base32."}]}}
`), 0o600)
	if _, err := sesh.Save(context.Background(), sesh.SaveOptions{
		Store: &store.Dir{Root: filepath.Join(home, "store")}, SessionID: "abcdef12-0000", TranscriptPath: tp,
		SkipWorktree: true, Vault: &vault.Vault{Key: key},
	}); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	marker := filepath.Join(home, "INJECTED")
	sesh := func(args string) string {
		return skill(t, hookInput{CommandName: "sesh:sesh", CommandArgs: args, Cwd: cwd, SessionID: "live",
			TranscriptPath: filepath.Join(home, "live.jsonl")})
	}

	if out := sesh(""); !strings.Contains(out, "vault: ") || !strings.Contains(out, "store: file://") {
		t.Errorf("bare /sesh: %q, want status", out)
	}
	if out := sesh("search crockford"); !strings.Contains(out, "Token format") {
		t.Errorf("search: %q", out)
	}
	// Searched as text: the session still matches on "crockford".
	if out := sesh("search crockford; touch " + marker + " $(touch " + marker + ") `touch " + marker + "`"); !strings.Contains(out, "Token format") {
		t.Errorf("search with shell syntax: %q, want a search for its words", out)
	}
	written := filepath.Join(home, "history.txt")
	if out := sesh("restore -o " + written + " abcdef"); !strings.Contains(out, "no saved session matches") {
		t.Errorf("restore with a flag-shaped argument: %q, want it taken as the target", out)
	}
	for _, p := range []string{marker, written} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s exists: /sesh arguments had an effect", p)
		}
	}
	// In a cloud session the restore turn gets the end of the history, and
	// the Stop hook that ends it appends the whole history, once.
	if out := sesh("restore abcdef"); !strings.Contains(out, "[sesh] Restored record") || !strings.Contains(out, "Crockford base32.") ||
		!strings.Contains(out, "When this turn ends") {
		t.Errorf("restore in a cloud session: %q, want the history's end and what follows", out)
	}
	if full := stop(t, "live"); !strings.Contains(full, "[sesh] Restored record") || !strings.Contains(full, "Crockford base32.") ||
		!strings.Contains(full, "search_messages and read_messages") {
		t.Errorf("Stop after a restore handed Claude %q, want the whole history", full)
	}
	if again := stop(t, "live"); again != "" {
		t.Errorf("a later Stop handed Claude %q, want nothing", again)
	}
	// Restored into itself, as in a new container, a session gets no second
	// copy of its history.
	os.WriteFile(filepath.Join(home, "live.jsonl"), []byte(`{"type":"user","message":{"role":"user","content":"Going on."}}`+"\n"), 0o600)
	if out := sesh("save"); !strings.Contains(out, "sesh saved 1 messages") {
		t.Errorf("save: %q", out)
	}
	if out := sesh("restore going on"); !strings.Contains(out, "This is the session itself") || !strings.Contains(out, "working copy not restored: the save has no working copy.") {
		t.Errorf("restore of the session itself: %q", out)
	}
	if full := stop(t, "live"); full != "" {
		t.Errorf("Stop after it handed Claude %q, want nothing", full)
	}
	os.Remove(filepath.Join(home, "live.jsonl"))
	if out := sesh("key"); !strings.Contains(out, "isn't one of them") || strings.Contains(out, key.String()) {
		t.Errorf("key: %q, want a refusal", out)
	}
	// The share token that /sesh save shows would be of another session than
	// the one it names.
	for _, args := range []string{"save abcdef12", "save -session abcdef12", "status work", "list 5"} {
		if out := sesh(args); !strings.Contains(out, "takes no argument") || strings.Contains(out, "saved ") || strings.Count(out, "\n") > 3 {
			t.Errorf("%s: %q, want a refusal", args, out)
		}
	}
	if out := sesh("save"); !strings.Contains(out, "nothing to save yet") {
		t.Errorf("save before the transcript exists: %q", out)
	}
	if out := skill(t, hookInput{CommandName: "other:skill", CommandArgs: "status"}); out != "" {
		t.Errorf("another command's expansion got %q, want nothing", out)
	}
}

// Claude Code hands the model at most about 10,000 characters of hook
// context as is. A large session's restore fits, keeping where it stopped.
func TestHookSkillFitsHookContext(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SESH_HOME", filepath.Join(home, ".sesh"))
	key, _ := token.New()
	t.Setenv("SESH_KEY", key.String())
	t.Setenv("SESH_STORE", "file://"+filepath.Join(home, "store"))
	claudeEnv(t, true, true)
	var b strings.Builder
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":"question %d %s"}}`+"\n", i, strings.Repeat("q", 100))
		fmt.Fprintf(&b, `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"answer %d %s"}]}}`+"\n", i, strings.Repeat("a", 100))
	}
	b.WriteString(`{"type":"user","message":{"role":"user","content":"FINAL-STEP: wire the prefix into token.Parse"}}` + "\n")
	tp := filepath.Join(home, "big.jsonl")
	os.WriteFile(tp, []byte(b.String()), 0o600)
	if _, err := sesh.Save(context.Background(), sesh.SaveOptions{
		Store: &store.Dir{Root: filepath.Join(home, "store")}, SessionID: "bigbig00-0000", TranscriptPath: tp,
		SkipWorktree: true, Vault: &vault.Vault{Key: key},
	}); err != nil {
		t.Fatal(err)
	}
	out := skill(t, hookInput{CommandName: "sesh:sesh", CommandArgs: "restore bigbig", Cwd: t.TempDir(), SessionID: "live"})
	if n := utf8.RuneCountInString(out); n > hookContextLimit {
		t.Errorf("hook context is %d characters, over %d", n, hookContextLimit)
	}
	for _, want := range []string{"[sesh] Restored record", "FINAL-STEP"} {
		if !strings.Contains(out, want) {
			t.Errorf("hook context lacks %q", want)
		}
	}
	// The Stop hook's stopReason, which has no such limit, carries it all.
	full := stop(t, "live")
	for _, want := range []string{"question 0 ", "FINAL-STEP", "search_messages and read_messages"} {
		if !strings.Contains(full, want) {
			t.Errorf("appended history lacks %q", want)
		}
	}
}

// /sesh save replaces secrets, says how many, and remembers what it scanned.
func TestHookSaveRedacts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SESH_HOME", filepath.Join(home, ".sesh"))
	t.Setenv("SESH_REDACT", "")
	key, _ := token.New()
	t.Setenv("SESH_KEY", key.String())
	t.Setenv("SESH_STORE", "file://"+filepath.Join(home, "store"))
	// A GitHub-token-shaped string made at run time, so none sits in the source.
	fake := "ghp_" + strings.Repeat("aB3dE5gH7j", 4)[:36]
	tp := filepath.Join(home, "s.jsonl")
	line, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "token " + fake}})
	os.WriteFile(tp, append(line, '\n'), 0o600)

	out := skill(t, hookInput{SessionID: "redact-1", TranscriptPath: tp, Cwd: home, CommandName: skillName, CommandArgs: "save"})
	if !strings.Contains(out, "1 secret replaced by a placeholder") {
		t.Errorf("/sesh save printed:\n%s", out)
	}
	if strings.Contains(out, fake) {
		t.Error("the output repeats the secret")
	}
	if _, err := os.Stat(scanCache("redact-1")); err != nil {
		t.Errorf("no scan cache: %v", err)
	}
}

// With a SESH_VAULT that can't name a vault, /sesh says so to Claude. The
// other hooks have no one to tell, and fail.
func TestHookInvalidVault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SESH_HOME", home)
	t.Setenv("SESH_VAULT", "My Vault")
	claudeEnv(t, true, true)
	want := `SESH_VAULT: vault name "My Vault"`
	for _, args := range []string{"", "list", "save"} {
		if out := skill(t, hookInput{CommandName: skillName, CommandArgs: args}); !strings.Contains(out, want) {
			t.Errorf("/sesh %s: %q, want %q", args, out, want)
		}
	}
	var out strings.Builder
	if err := cmdHook(strings.NewReader(`{"hook_event_name":"Stop","session_id":"live"}`), &out); err == nil || !strings.Contains(err.Error(), want) || out.Len() > 0 {
		t.Errorf("Stop: %v, output %q; want an error", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(home, "My Vault")); err == nil {
		t.Error("a hook made the folder of an invalid vault")
	}
}

// gitIn makes a repository in dir, with one commit and an uncommitted file.
func gitIn(t *testing.T, dir string) string {
	t.Helper()
	os.MkdirAll(dir, 0o700)
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "start"}} {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.WriteFile(filepath.Join(dir, "notes.md"), []byte("notes\n"), 0o600)
	return dir
}

// As Claude Code runs it, a hook hands the save to a process of its own and
// returns at once. That process takes its turn like every other save.
func TestHookDetaches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no detached saves")
	}
	home, write := syncHome(t)
	repo := gitIn(t, filepath.Join(home, "repo"))
	ev, _ := json.Marshal(hookInput{Event: "Stop", SessionID: "aaaaaaaa-1", TranscriptPath: write("aaaaaaaa-1", "Write the notes"), Cwd: repo})
	_, unlock := lockSaves(t.Context()) // another save is running
	done := make(chan error, 1)
	go func() { done <- cmdHook(strings.NewReader(string(ev)), &strings.Builder{}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the turn waits for the save")
	}
	status := filepath.Join(seshHome(), "hook-status.json")
	time.Sleep(300 * time.Millisecond)
	if b, err := os.ReadFile(status); err == nil {
		t.Errorf("the hook's save didn't wait its turn: %s", b)
	}
	unlock()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(status); err == nil && len(b) > 0 {
			if !strings.Contains(string(b), "sesh saved 1 messages, 1 changed") {
				t.Errorf("the detached save: %s", b)
			}
			return
		}
	}
	t.Error("the hook saved nothing")
}

// /sesh save saves the session it runs in with its folder's uncommitted work.
func TestSkillSaveTakesWorkingCopy(t *testing.T) {
	home, write := syncHome(t)
	repo := gitIn(t, filepath.Join(home, "repo"))
	out := skill(t, hookInput{SessionID: "aaaaaaaa-1", TranscriptPath: write("aaaaaaaa-1", "Write the notes"), Cwd: repo,
		CommandName: skillName, CommandArgs: "save"})
	if !strings.Contains(out, ", 1 changed") {
		t.Errorf("/sesh save: %s", out)
	}
}

// Of a /sesh command that takes longer than its hook may, Claude Code would
// pass on nothing.
func TestSkillTakesTooLong(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file locks")
	}
	_, write := syncHome(t)
	ev := hookInput{SessionID: "aaaaaaaa-1", TranscriptPath: write("aaaaaaaa-1", "Question"), Cwd: t.TempDir(), CommandName: skillName, CommandArgs: "save"}
	defer func(d time.Duration) { skillTime = d }(skillTime)
	skillTime = 100 * time.Millisecond
	_, unlock := lockSaves(t.Context())
	out := skill(t, ev)
	unlock()
	if !strings.Contains(out, "/sesh save isn't done after 100ms") || !strings.Contains(out, "in the background") {
		t.Errorf("/sesh save during another save: %q", out)
	}
	// Here, unlike in the hook's process, the save goes on.
	for s := loadState(statePath())["aaaaaaaa-1"]; s.Last == nil && s.Failed == ""; s = loadState(statePath())["aaaaaaaa-1"] {
		time.Sleep(10 * time.Millisecond)
	}
	_, unlock = lockSaves(t.Context())
	unlock()
}

// Only redact=off saves secrets as they are.
func TestRedactSetting(t *testing.T) {
	fake := "ghp_" + strings.Repeat("aB3dE5gH7j", 4)[:36] // made at run time
	for value, kept := range map[string]bool{"": false, "on": false, "off": true} {
		home, write := syncHome(t)
		t.Setenv("SESH_REDACT", value)
		_, stderr, err := runCmd(t, "save", "-transcript", write("aaaaaaaa-1", "token "+fake))
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(home, "history.txt")
		if _, _, err := runCmd(t, "restore", "-dir", home, "-o", file, "aaaaaaaa"); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(file)
		if !strings.Contains(string(b), "token ") || strings.Contains(string(b), fake) != kept || strings.Contains(stderr, "replaced by a placeholder") == kept {
			t.Errorf("SESH_REDACT=%q: secret saved %v, want %v; save says %q", value, !kept, kept, stderr)
		}
	}
}
