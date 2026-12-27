package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bfulton/sesh/internal/sesh"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
	"github.com/bfulton/sesh/internal/vault"
)

// runCmd runs a sesh subcommand and returns what it printed.
func runCmd(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	capture := func(f **os.File) (done func() string) {
		r, w, perr := os.Pipe()
		if perr != nil {
			t.Fatal(perr)
		}
		old := *f
		*f = w
		out := make(chan string)
		go func() {
			b, _ := io.ReadAll(r)
			out <- string(b)
		}()
		return func() string {
			w.Close()
			*f = old
			return <-out
		}
	}
	outDone, errDone := capture(&os.Stdout), capture(&os.Stderr)
	err = subcommands[args[0]](args[1:])
	return outDone(), errDone(), err
}

// claudeEnv sets the variables that tell sesh where it runs: inside Claude
// Code or not, and in a cloud session or not.
func claudeEnv(t *testing.T, inClaude, cloud bool) {
	t.Setenv("CLAUDECODE", map[bool]string{true: "1"}[inClaude])
	t.Setenv("CLAUDE_CODE_REMOTE", map[bool]string{true: "true"}[cloud])
}

// The vault key is never printed inside a Claude Code session, whose
// transcript would keep it, and no vault is set up in a cloud session,
// whose files are lost when it ends.
func TestKeyStaysOutOfSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SESH_HOME", home)
	t.Setenv("SESH_KEY", "")
	t.Setenv("SESH_STORE", "")

	claudeEnv(t, true, true)
	if _, _, err := runCmd(t, "init"); err == nil || !strings.Contains(err.Error(), "run sesh env there") {
		t.Errorf("init in a cloud session: %v; want a refusal", err)
	}
	if _, err := os.Stat(filepath.Join(home, "default", "key")); err == nil {
		t.Error("init in a cloud session wrote a key")
	}

	// A storage URL with credentials, set up earlier in a terminal.
	if err := writeConfig(map[string]string{"store": "https://user:secret@sesh.example"}); err != nil {
		t.Fatal(err)
	}
	claudeEnv(t, true, false)
	out, _, err := runCmd(t, "init")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "secret") || !strings.Contains(out, "https://…@sesh.example") {
		t.Errorf("init inside Claude Code printed the storage credentials:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(home, "default", "key"))
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(string(data))
	if strings.Contains(out, key) || !strings.Contains(out, "sesh env in your") {
		t.Errorf("init inside Claude Code printed the key or no pointer:\n%s", out)
	}
	if out, _, err := runCmd(t, "key"); err == nil || strings.Contains(out, key) {
		t.Errorf("key inside Claude Code: %v, printed %q", err, out)
	}

	claudeEnv(t, false, false)
	if out, _, err := runCmd(t, "key"); err != nil || strings.TrimSpace(out) != key {
		t.Errorf("key in a terminal: %v, %q", err, out)
	}

}

// Locally a restore writes a session that claude --resume continues. In a
// cloud session, where that file would never be read, it prints the history
// for the model, and says where the rest can be read.
func TestRestoreLocalAndCloud(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SESH_HOME", filepath.Join(home, ".sesh"))
	key, _ := token.New()
	t.Setenv("SESH_KEY", key.String())
	t.Setenv("SESH_STORE", "file://"+filepath.Join(home, "store"))
	tp := filepath.Join(home, "s.jsonl")
	os.WriteFile(tp, []byte(`{"type":"user","message":{"role":"user","content":"Which alphabet for share tokens?"}}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Crockford base32."}]}}
`), 0o600)
	if _, err := sesh.Save(ctx, sesh.SaveOptions{
		Store: &store.Dir{Root: filepath.Join(home, "store")}, SessionID: "abcdef12-0000", TranscriptPath: tp,
		SkipWorktree: true, Vault: &vault.Vault{Key: key},
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	projects := filepath.Join(home, ".claude", "projects")

	claudeEnv(t, true, true)
	out, _, err := runCmd(t, "restore", "-dir", dir, "abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "[sesh] Restored record") || !strings.Contains(out, "Crockford base32.") ||
		!strings.Contains(out, "search_messages and read_messages") || strings.Contains(out, "claude --resume") {
		t.Errorf("cloud restore printed:\n%s", out)
	}
	if _, err := os.Stat(projects); err == nil {
		t.Error("cloud restore wrote a native session")
	}

	claudeEnv(t, false, false)
	out, _, err = runCmd(t, "restore", "-dir", dir, "abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "claude --resume ") || strings.Contains(out, "Crockford") {
		t.Errorf("local restore printed:\n%s", out)
	}
	// The words of a title need no quotes, and all of them count.
	for _, cmd := range []string{"restore", "show"} {
		if out, _, err := runCmd(t, cmd, "alphabet", "for", "share"); err != nil || out == "" {
			t.Errorf("sesh %s alphabet for share: %v", cmd, err)
		}
		if _, _, err := runCmd(t, cmd, "alphabet", "for", "zebras"); err == nil || !strings.Contains(err.Error(), `"alphabet for zebras"`) {
			t.Errorf("sesh %s alphabet for zebras: %v, want no match", cmd, err)
		}
	}
	os.RemoveAll(projects)
	out, _, err = runCmd(t, "restore", "-dir", dir, "abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(filepath.Join(projects, "*", "*.jsonl")); len(m) != 1 {
		t.Errorf("local restore wrote %d native sessions, want 1", len(m))
	}
}

// A share token is found with what was copied around it. One with a mistake
// isn't looked up in the catalog: the server asked for that, with the vault's
// token, can be that of the one who shared the session.
func TestResolveToken(t *testing.T) {
	setupHome(t)
	mustInit(t)
	tok := token.Token{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	s := tok.String()
	for _, arg := range []string{s, strings.ToUpper(s), s + ".", ` "` + s + `", `, "(“" + s + "”)\n"} {
		if got, err := resolveToken(t.Context(), nil, arg); err != nil || got != tok {
			t.Errorf("%q: %v", arg, err)
		}
	}
	for _, arg := range []string{s[1:], s[:22] + ".", s + "00", s[:9] + "u" + s[10:]} {
		if _, err := resolveToken(t.Context(), nil, arg); err == nil || !strings.Contains(err.Error(), "a share token with a mistake in it") {
			t.Errorf("%q: %v", arg, err)
		}
	}
	st, err := openStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"Benutzerverwaltungssystem", "TestResolveTokenOfSession2", "electroencephalographically", s + " please"} {
		if _, err := resolveToken(t.Context(), st, arg); err == nil || !strings.Contains(err.Error(), "no saved session matches") {
			t.Errorf("%q: %v", arg, err)
		}
	}
}

// A vault can't take the name of a folder sesh keeps other files in.
func TestReservedVaultNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SESH_HOME", home)
	t.Setenv("SESH_KEY", "")
	claudeEnv(t, false, false)
	p, _ := pendingPath("some-session")
	for _, dir := range []string{filepath.Base(filepath.Dir(p)), filepath.Base(filepath.Dir(statePath())), "plugin", "server"} {
		if _, _, err := runCmd(t, "init", dir); err == nil || !strings.Contains(err.Error(), "choose another") {
			t.Errorf("init %s: %v, want a refusal", dir, err)
		}
	}
	if left, _ := os.ReadDir(home); len(left) != 0 {
		t.Errorf("a refused init left %v", left)
	}
	if _, _, err := runCmd(t, "init", "servers"); err != nil {
		t.Error(err)
	}
}

func TestStatus(t *testing.T) {
	t.Setenv("SESH_HOME", t.TempDir())
	t.Setenv("SESH_KEY", "")
	t.Setenv("SESH_STORE", "https://user:secret@sesh.example")
	out, _, err := runCmd(t, "status")
	if err != nil || !strings.Contains(out, "vault: default, no key") || !strings.Contains(out, "store: https://…@sesh.example") || strings.Contains(out, "secret") {
		t.Errorf("status: %v\n%s", err, out)
	}
	if !strings.Contains(out, "redaction: on\n") {
		t.Errorf("status doesn't say redaction is on:\n%s", out)
	}
	t.Setenv("SESH_REDACT", "off")
	if out, _, _ := runCmd(t, "status"); !strings.Contains(out, "redaction: off") {
		t.Errorf("SESH_REDACT=off: status says\n%s", out)
	}
}

// A list that is missing a session says so.
func TestListWithoutAnArchive(t *testing.T) {
	home := setupHome(t)
	mustInit(t)
	for _, id := range []string{"aaaaaaaa-1", "bbbbbbbb-2"} {
		tp := filepath.Join(home, id+".jsonl")
		write(t, tp, `{"type":"user","message":{"role":"user","content":"Hello."}}`+"\n")
		if _, _, err := runCmd(t, "save", "-transcript", tp, "-dir", t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	archives, _ := filepath.Glob(filepath.Join(home, "default", "store", "v1", "s", "*"))
	if len(archives) != 2 {
		t.Fatalf("archives: %v", archives)
	}
	os.Remove(archives[0])
	out, errOut, err := runCmd(t, "list")
	if err != nil || strings.Count(out, "\n") != 1 || !strings.Contains(errOut, "1 sessions can't be read from the storage") {
		t.Errorf("list: %v\n%s\n%s", err, out, errOut)
	}
}

func TestVersion(t *testing.T) {
	if out, _, err := runCmd(t, "version"); err != nil || out != "dev\n" {
		t.Errorf("version of a local build: %q, %v; want dev", out, err)
	}
	defer func(v string) { version = v }(version)
	version = "v1.2.3"
	if out, _, err := runCmd(t, "version"); err != nil || out != "v1.2.3\n" {
		t.Errorf("version stamped at build time: %q, %v", out, err)
	}
}
