package sesh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
	"github.com/bfulton/sesh/internal/transcript"
	"github.com/bfulton/sesh/internal/vault"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

const transcriptJSONL = `{"type":"user","message":{"role":"user","content":"Remember the codeword garnet4242."}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Noted: garnet4242."},{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"app.txt"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}
`

func TestSaveRestoreEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	src := filepath.Join(tmp, "src")
	run(t, tmp, "git", "init", "-q", "--bare", "-b", "main", remote)
	run(t, tmp, "git", "clone", "-q", remote, src)
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v1\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "v1")
	run(t, src, "git", "push", "-q", "origin", "main")
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2, uncommitted\n"), 0o644)
	os.WriteFile(filepath.Join(src, "notes.md"), []byte("untracked notes\n"), 0o644)

	tpath := filepath.Join(tmp, "session.jsonl")
	os.WriteFile(tpath, []byte(transcriptJSONL), 0o600)
	os.MkdirAll(filepath.Join(tmp, "memory", "topics"), 0o700)
	os.WriteFile(filepath.Join(tmp, "memory", "MEMORY.md"), []byte("- prefers Go\n"), 0o600)
	os.WriteFile(filepath.Join(tmp, "memory", "topics", "build.md"), []byte("use make\n"), 0o600)
	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	tokDir := filepath.Join(tmp, "tokens")
	ctx := context.Background()

	saved, err := Save(ctx, SaveOptions{Store: st, SessionID: "sess-1", TranscriptPath: tpath, Dir: src, TokenDir: tokDir})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Turns != 2 || saved.Worktree != "" || !saved.Pushed || len(saved.Manifest.Patches) != 2 {
		t.Fatalf("save result: %+v", saved)
	}

	// Saving again keeps the same token.
	again, err := Save(ctx, SaveOptions{Store: st, SessionID: "sess-1", TranscriptPath: tpath, Dir: src, TokenDir: tokDir})
	if err != nil {
		t.Fatal(err)
	}
	if again.Token != saved.Token {
		t.Error("second save of the same session changed its token")
	}

	// Restore from the token's text form into a fresh clone.
	tok, err := token.Parse(strings.ToUpper(saved.Token.String()))
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(tmp, "dst")
	run(t, tmp, "git", "clone", "-q", remote, dst)
	res, err := Restore(ctx, RestoreOptions{Store: st, Token: tok, Dir: dst})
	if err != nil {
		t.Fatal(err)
	}
	if res.Worktree != "" || res.Branch == "" {
		t.Fatalf("working copy not restored: %q", res.Worktree)
	}
	for f, want := range map[string]string{"app.txt": "v2, uncommitted\n", "notes.md": "untracked notes\n"} {
		got, _ := os.ReadFile(filepath.Join(dst, f))
		if string(got) != want {
			t.Errorf("%s = %q, want %q", f, got, want)
		}
	}
	if !strings.Contains(res.Rendered, "garnet4242") || !strings.Contains(res.Rendered, "--- tool call: Edit") {
		t.Errorf("rendered history incomplete:\n%s", res.Rendered)
	}
	if got := run(t, dst, "git", "rev-parse", "--abbrev-ref", "HEAD"); got != res.Branch {
		t.Errorf("on branch %s, want %s", got, res.Branch)
	}

	// Native restore also writes a resumable session for the target directory.
	home := filepath.Join(tmp, "home")
	dst2 := filepath.Join(tmp, "dst2")
	run(t, tmp, "git", "clone", "-q", remote, dst2)
	nres, err := Restore(ctx, RestoreOptions{Store: st, Token: tok, Dir: dst2, Native: true, Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if nres.NativeErr != "" || nres.NativeSession == "" {
		t.Fatalf("native session not written: %q", nres.NativeErr)
	}
	native, err := os.ReadFile(nres.NativePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(native), "garnet4242") || !strings.HasPrefix(nres.NativePath, home) {
		t.Errorf("native session at %s is wrong:\n%s", nres.NativePath, native)
	}
	memDir := filepath.Join(filepath.Dir(nres.NativePath), "memory")
	for f, want := range map[string]string{"MEMORY.md": "- prefers Go\n", "topics/build.md": "use make\n"} {
		got, _ := os.ReadFile(filepath.Join(memDir, f))
		if string(got) != want {
			t.Errorf("memory %s = %q, want %q", f, got, want)
		}
	}

	// A second native restore into the same project keeps edited memory.
	os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte("edited locally\n"), 0o600)
	if _, err := Restore(ctx, RestoreOptions{Store: st, Token: tok, Dir: dst2, Native: true, Home: home}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(memDir, "MEMORY.md")); string(got) != "edited locally\n" {
		t.Errorf("restore overwrote existing memory: %q", got)
	}

	// A wrong token finds nothing.
	other, _ := token.New()
	if _, err := Restore(ctx, RestoreOptions{Store: st, Token: other, Dir: dst}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("wrong token: err = %v, want ErrNotFound", err)
	}
}

func TestRestoreHistoryWithoutRepo(t *testing.T) {
	tmp := t.TempDir()
	tpath := filepath.Join(tmp, "session.jsonl")
	os.WriteFile(tpath, []byte(transcriptJSONL), 0o600)
	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	ctx := context.Background()
	saved, err := Save(ctx, SaveOptions{Store: st, SessionID: "s", TranscriptPath: tpath, Dir: tmp, TokenDir: filepath.Join(tmp, "tok")})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Worktree == "" {
		t.Error("expected a note that no working copy was captured")
	}
	res, err := Restore(ctx, RestoreOptions{Store: st, Token: saved.Token, Dir: tmp})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Rendered, "garnet4242") || res.Worktree == "" {
		t.Errorf("history-only restore: worktree=%q", res.Worktree)
	}
}

func TestSessionTokenRejectsPathTricks(t *testing.T) {
	for _, bad := range []string{"", "..", "a/b", `a\b`} {
		if _, err := sessionToken(t.TempDir(), bad); err == nil {
			t.Errorf("sessionToken(%q) succeeded", bad)
		}
	}
}

func TestSaveWithVault(t *testing.T) {
	tmp := t.TempDir()
	tpath := filepath.Join(tmp, "session.jsonl")
	os.WriteFile(tpath, []byte(`{"type":"ai-title","aiTitle":"Codeword drill"}`+"\n"+transcriptJSONL), 0o600)
	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	key, _ := token.New()
	v := &vault.Vault{Key: key}
	ctx := context.Background()

	// Two devices with no shared local state save the same session.
	var toks []token.Token
	for _, dev := range []string{"laptop", "cloud"} {
		res, err := Save(ctx, SaveOptions{Store: st, SessionID: "sess-v", TranscriptPath: tpath, Dir: tmp,
			SkipWorktree: true, Vault: v, TokenDir: filepath.Join(tmp, dev), Host: dev})
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, res.Token)
	}
	if toks[0] != toks[1] || toks[0] != v.SessionToken("sess-v") {
		t.Fatal("devices sharing a vault saved the session under different tokens")
	}
	entries, bad, err := v.List(ctx, st)
	if err != nil || bad != 0 || len(entries) != 1 {
		t.Fatalf("catalog: %+v bad=%d err=%v", entries, bad, err)
	}
	e := entries[0]
	if e.Title != "Codeword drill" || e.Token != toks[0].String() || e.Host != "cloud" || e.Messages != 2 {
		t.Errorf("entry = %+v", e)
	}
	// The catalog's token opens the session.
	tok, _ := token.Parse(e.Token)
	a, err := Fetch(ctx, st, tok)
	if err != nil || !strings.Contains(string(a.Transcript), "garnet4242") {
		t.Fatalf("Fetch: %v", err)
	}
}

// brokenGet is a store in which what has the prefix can't be read for the
// moment.
type brokenGet struct {
	store.Store
	prefix string
}

func (b brokenGet) Get(ctx context.Context, name string) ([]byte, error) {
	if strings.HasPrefix(name, b.prefix) {
		return nil, errors.New("connection reset")
	}
	return b.Store.Get(ctx, name)
}

// sync saves a session's conversation alone, in place of what the plugin's
// hook saved. The working copy in that save stays, as it was then.
func TestConversationSaveKeepsWorkingCopy(t *testing.T) {
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	src := filepath.Join(tmp, "src")
	run(t, tmp, "git", "init", "-q", "--bare", "-b", "main", remote)
	run(t, tmp, "git", "clone", "-q", remote, src)
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v1\n"), 0o644)
	os.WriteFile(filepath.Join(src, "gone.txt"), []byte("old\n"), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "v1")
	run(t, src, "git", "push", "-q", "origin", "main")
	// A GitHub-token-shaped string made at run time, so none sits in the source.
	fake := "ghp_" + strings.Repeat("aB3dE5gH7j", 4)[:36]
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2 with "+fake+"\n"), 0o644)
	os.WriteFile(filepath.Join(src, "notes.md"), []byte("untracked notes\n"), 0o644)
	os.Remove(filepath.Join(src, "gone.txt"))

	tpath := filepath.Join(tmp, "session.jsonl")
	os.WriteFile(tpath, []byte(transcriptJSONL), 0o600)
	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	key, _ := token.New()
	v := &vault.Vault{Key: key}
	ctx := context.Background()
	o := SaveOptions{Store: st, SessionID: "sess-1", TranscriptPath: tpath, Dir: src, Vault: v}
	saved, err := Save(ctx, o)
	if err != nil || saved.Redacted != 1 {
		t.Fatalf("save: %+v, %v; want one secret redacted", saved, err)
	}

	// The session ends, which adds to its transcript, and the repo moves on.
	os.WriteFile(tpath, []byte(transcriptJSONL+`{"type":"user","message":{"role":"user","content":"One last thing."}}`+"\n"), 0o600)
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v3, of another session\n"), 0o644)
	o.Dir, o.SkipWorktree, o.Last = "", true, &saved.Last
	for _, unread := range []string{"v1/c/", "v1/s/"} { // the catalog entry, the archive
		broken := o
		broken.Store = brokenGet{st, unread}
		if _, err := Save(ctx, broken); err == nil || !strings.Contains(err.Error(), "connection reset") {
			t.Errorf("save without reading %s of the last one: %v", unread, err)
		}
	}
	after, err := Save(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if after.Redacted != 1 || after.Entry.Repo != saved.Entry.Repo || after.Entry.Branch != saved.Entry.Branch {
		t.Errorf("second save: %d redacted, entry %+v; want 1 and the repo and branch of %+v", after.Redacted, after.Entry, saved.Entry)
	}

	dst := filepath.Join(tmp, "dst")
	run(t, tmp, "git", "clone", "-q", remote, dst)
	res, err := Restore(ctx, RestoreOptions{Store: st, Token: after.Token, Dir: dst})
	if err != nil || res.Worktree != "" {
		t.Fatalf("working copy not restored: %q, %v", res.Worktree, err)
	}
	if !strings.Contains(res.Rendered, "One last thing.") {
		t.Error("the history is the first save's")
	}
	app, _ := os.ReadFile(filepath.Join(dst, "app.txt"))
	notes, _ := os.ReadFile(filepath.Join(dst, "notes.md"))
	if !strings.HasPrefix(string(app), "v2 with [REDACTED:") || string(notes) != "untracked notes\n" {
		t.Errorf("app.txt = %q, notes.md = %q; want the first save's", app, notes)
	}
	if _, err := os.Stat(filepath.Join(dst, "gone.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("gone.txt is back: %v", err)
	}
}

// A line that a crash cut short, or that isn't JSON at all, costs that line
// and not the session.
func TestSaveWithDamagedLines(t *testing.T) {
	tmp := t.TempDir()
	tpath := filepath.Join(tmp, "session.jsonl")
	os.WriteFile(tpath, []byte("\x00\x00\x00\n"+transcriptJSONL+`{"type":"user","message":{"role":"user","content":7}}
{"type":"user","message":{"role":"user","content":"The power w`), 0o600)
	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	ctx := context.Background()
	for _, keep := range []bool{false, true} { // with secrets kept, so are the damaged lines
		saved, err := Save(ctx, SaveOptions{Store: st, SessionID: "s", TranscriptPath: tpath, SkipWorktree: true,
			TokenDir: filepath.Join(tmp, "tok"), KeepSecrets: keep})
		if err != nil {
			t.Fatal(err)
		}
		res, err := Restore(ctx, RestoreOptions{Store: st, Token: saved.Token, Dir: tmp, Native: true, Home: tmp})
		if err != nil || res.NativeErr != "" {
			t.Fatalf("restore: %v, native %q", err, res.NativeErr)
		}
		native, _ := os.ReadFile(res.NativePath)
		if !strings.Contains(res.Rendered, "garnet4242") || !strings.Contains(string(native), "garnet4242") || strings.Contains(string(native), "The power w") {
			t.Errorf("rendered:\n%s\nnative:\n%s", res.Rendered, native)
		}
	}
}

// A transcript that lost everything isn't saved over the session's last save.
func TestSaveRefusesEmptiedTranscript(t *testing.T) {
	tmp := t.TempDir()
	tpath := filepath.Join(tmp, "session.jsonl")
	os.WriteFile(tpath, []byte(transcriptJSONL), 0o600)
	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	ctx := context.Background()
	o := SaveOptions{Store: st, SessionID: "s", TranscriptPath: tpath, SkipWorktree: true, TokenDir: filepath.Join(tmp, "tok")}
	saved, err := Save(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, left := range []string{"", "\n", "\x00\x00\x00\x00"} {
		os.WriteFile(tpath, []byte(left), 0o600)
		if _, err := Save(ctx, o); err == nil {
			t.Errorf("a transcript holding %q was saved", left)
		}
	}
	if a, err := Fetch(ctx, st, saved.Token); err != nil || !strings.Contains(string(a.Transcript), "garnet4242") {
		t.Errorf("the good save is gone: %v", err)
	}
}

// Claude Code moves a session's transcript to another project folder when
// the session changes folder. It is still one session: one catalog entry,
// one share token, holding the latest save.
func TestSessionMovesFolder(t *testing.T) {
	tmp := t.TempDir()
	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	key, _ := token.New()
	v := &vault.Vault{Key: key}
	ctx := context.Background()
	// As Claude Code does: the same transcript file moves to the new
	// project folder, gains a relocated record, and the session goes on.
	before := filepath.Join(tmp, "projects", "-repo", "moving-id.jsonl")
	os.MkdirAll(filepath.Dir(before), 0o700)
	os.WriteFile(before, []byte(`{"type":"user","cwd":"/repo","message":{"role":"user","content":"before the move"}}`+"\n"), 0o600)
	now := time.Now().UTC()
	r1, err := Save(ctx, SaveOptions{Store: st, SessionID: "moving-id", TranscriptPath: before, SkipWorktree: true, Vault: v, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	after := filepath.Join(tmp, "projects", "-repo-wt", "moving-id.jsonl")
	os.MkdirAll(filepath.Dir(after), 0o700)
	if err := os.Rename(before, after); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(after, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"type":"relocated","sessionId":"moving-id","relocatedCwd":"/repo/wt"}` + "\n" +
		`{"type":"user","cwd":"/repo/wt","message":{"role":"user","content":"after the move"}}` + "\n")
	f.Close()
	r2, err := Save(ctx, SaveOptions{Store: st, SessionID: "moving-id", TranscriptPath: after, SkipWorktree: true, Vault: v, Now: now.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Token != r2.Token {
		t.Error("the session's share token changed when it moved")
	}
	entries, _, err := v.List(ctx, st)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %+v, %v; want one session", entries, err)
	}
	if e := entries[0]; e.Cwd != "/repo/wt" || e.Token != r2.Token.String() {
		t.Errorf("entry = %+v, want the latest save", e)
	}
	a, err := Fetch(ctx, st, r2.Token)
	if err != nil || !strings.Contains(string(a.Transcript), "after the move") {
		t.Fatalf("Fetch: %v", err)
	}
}

// A session's large tool outputs and subagent transcripts travel with it,
// and the copy's transcript points at its own copies of them. Files outside
// the history (a cloud session's event pointer) stay behind.
func TestSessionFilesTravel(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src", ".claude", "projects", "-src")
	side := filepath.Join(src, "s1")
	out := filepath.Join(side, "tool-results", "toolu_1.txt")
	os.MkdirAll(filepath.Dir(out), 0o700)
	os.WriteFile(out, []byte("the large output"), 0o600)
	os.MkdirAll(filepath.Join(side, "subagents"), 0o700)
	os.WriteFile(filepath.Join(side, "subagents", "agent-a1.jsonl"),
		[]byte(`{"type":"user","sessionId":"s1","cwd":"/src","isSidechain":true,"message":{"role":"user","content":"look"}}`+"\n"), 0o600)
	os.WriteFile(filepath.Join(side, "ccr-tip.json"), []byte(`{"eventId":"x"}`), 0o600)
	tpath := filepath.Join(src, "s1.jsonl")
	os.WriteFile(tpath, []byte(`{"type":"user","sessionId":"s1","cwd":"/src","uuid":"u1","parentUuid":null,"message":{"role":"user","content":"go"}}
{"type":"user","sessionId":"s1","cwd":"/src","uuid":"u2","parentUuid":"u1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"Output has been saved to `+out+`"}]}}
`), 0o600)

	st := &store.Dir{Root: filepath.Join(tmp, "store")}
	ctx := context.Background()
	saved, err := Save(ctx, SaveOptions{Store: st, SessionID: "s1", TranscriptPath: tpath, Dir: tmp, SkipWorktree: true, TokenDir: filepath.Join(tmp, "tok")})
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(tmp, "dst")
	res, err := Restore(ctx, RestoreOptions{Store: st, Token: saved.Token, Dir: tmp, Native: true, Home: home})
	if err != nil || res.NativeErr != "" {
		t.Fatal(err, res.NativeErr)
	}
	newSide := strings.TrimSuffix(res.NativePath, ".jsonl")
	data, _ := os.ReadFile(res.NativePath)
	if !strings.Contains(string(data), "saved to "+filepath.Join(newSide, "tool-results", "toolu_1.txt")) || strings.Contains(string(data), side) {
		t.Errorf("transcript not repointed:\n%s", data)
	}
	if b, _ := os.ReadFile(filepath.Join(newSide, "tool-results", "toolu_1.txt")); string(b) != "the large output" {
		t.Errorf("tool output = %q", b)
	}
	sub, _ := os.ReadFile(filepath.Join(newSide, "subagents", "agent-a1.jsonl"))
	if !strings.Contains(string(sub), `"sessionId":"`+res.NativeSession+`"`) {
		t.Errorf("subagent transcript not rewritten: %s", sub)
	}
	if _, err := os.Stat(filepath.Join(newSide, "ccr-tip.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ccr-tip.json was copied: %v", err)
	}
}

// Claude Code keeps one folder of notes for a repository, which sessions in
// its subfolders and linked worktrees use too. It names folders by their path
// without links.
func TestMemoryOfRepository(t *testing.T) {
	src, err := filepath.EvalSymlinks(repo(t)())
	if err != nil {
		t.Fatal(err)
	}
	dst, err := filepath.EvalSymlinks(repo(t)())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dst, link); err != nil {
		t.Skip(err)
	}
	tree := filepath.Join(t.TempDir(), "tree")
	run(t, src, "git", "worktree", "add", "-q", "-b", "feat", tree)
	st := &store.Dir{Root: t.TempDir()}
	home, home2 := t.TempDir(), t.TempDir()
	notes := filepath.Join(transcript.ProjectDir(home, src), "memory")
	os.MkdirAll(notes, 0o700)
	os.WriteFile(filepath.Join(notes, "MEMORY.md"), []byte("- prefers Go\n"), 0o600)
	os.MkdirAll(filepath.Join(src, "api"), 0o755)
	os.MkdirAll(filepath.Join(dst, "api"), 0o755)
	var o SaveOptions
	restored := func(what string) {
		t.Helper()
		save, err := Save(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		o.Last = &save.Last
		res, err := Restore(context.Background(), RestoreOptions{Store: st, Token: save.Token, Dir: filepath.Join(link, "api"), Native: true, Home: home2})
		if err != nil || res.NativeErr != "" {
			t.Fatal(err, res.NativeErr)
		}
		if got, want := filepath.Dir(res.NativePath), transcript.ProjectDir(home2, filepath.Join(dst, "api")); got != want {
			t.Errorf("%s: restored in %s, want %s", what, got, want)
		}
		there := filepath.Join(transcript.ProjectDir(home2, dst), "memory", "MEMORY.md")
		if b, _ := os.ReadFile(there); string(b) != "- prefers Go\n" {
			t.Errorf("%s: the notes restored are %q", what, b)
		}
		os.Remove(there)
	}
	for _, dir := range []string{src, filepath.Join(src, "api"), tree} {
		tpath := filepath.Join(transcript.ProjectDir(home, dir), "s.jsonl")
		os.MkdirAll(filepath.Dir(tpath), 0o700)
		in := func(cwd string) string {
			return fmt.Sprintf(`{"type":"user","cwd":%q,"message":{"content":"hi"}}`+"\n", cwd)
		}
		os.WriteFile(tpath, []byte(in(dir)+in(dst)), 0o600) // Claude changed to another repository
		o = SaveOptions{Store: st, SessionID: "s", TranscriptPath: tpath, Dir: dst, TokenDir: t.TempDir()}
		restored("in " + dir)
	}
	run(t, src, "git", "worktree", "remove", tree)
	o.SkipWorktree = true
	restored("in a worktree since removed")
}

// The folders that Claude Code 2.1.358 names in each of these.
func TestMemoryDir(t *testing.T) {
	src := repo(t)()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run(t, base, "git", "clone", "-q", src, "main")
	main := filepath.Join(base, "main")
	os.MkdirAll(filepath.Join(main, "api"), 0o755)
	run(t, main, "git", "worktree", "add", "-q", "-b", "feat", filepath.Join(base, "tree"))
	run(t, main, "git", "-c", "protocol.file.allow=always", "submodule", "-q", "add", src, "vendor")
	os.MkdirAll(filepath.Join(main, "vendor", "in"), 0o755)
	run(t, base, "git", "clone", "-q", "--bare", src, "lib.git")
	run(t, filepath.Join(base, "lib.git"), "git", "worktree", "add", "-q", filepath.Join(base, "bare"), "main")
	os.MkdirAll(filepath.Join(base, "plain", "sub"), 0o755)
	for dir, top := range map[string]string{"main": "main", "main/api": "main", "tree": "main", "main/vendor": "main/vendor",
		"main/vendor/in": "main/vendor", "bare": "lib.git", "plain": "plain", "plain/sub": "plain/sub", "gone": "gone"} {
		got := memoryDir(transcript.ProjectDir("/h", filepath.Join(base, dir)), filepath.Join(base, dir))
		if want := filepath.Join(transcript.ProjectDir("/h", filepath.Join(base, top)), "memory"); got != want {
			t.Errorf("%s: %s, want %s", dir, got, want)
		}
	}
	if got := memoryDir("/h/project", ""); got != filepath.Join("/h/project", "memory") {
		t.Errorf("without a folder: %s", got)
	}
}
