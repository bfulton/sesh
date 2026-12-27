package sesh

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bfulton/sesh/internal/archive"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
	"github.com/bfulton/sesh/internal/vault"
)

// said is a transcript in which the user says each text, "u1 hello" under
// the uuid u1.
func said(texts ...string) string {
	var b strings.Builder
	for _, s := range texts {
		id, text, _ := strings.Cut(s, " ")
		fmt.Fprintf(&b, `{"type":"user","uuid":%q,"message":{"role":"user","content":%q}}`+"\n", id, text)
	}
	return b.String()
}

// device is one of the places a session is saved from.
type device struct {
	t    *testing.T
	home string
	o    SaveOptions
}

func newDevice(t *testing.T, st store.Store, v *vault.Vault, dir string) *device {
	home := t.TempDir()
	return &device{t, home, SaveOptions{Store: st, SessionID: "s", TranscriptPath: filepath.Join(home, "s.jsonl"),
		Dir: dir, SkipWorktree: dir == "", Vault: v, ScanCache: filepath.Join(home, "scanned")}}
}

func (d *device) write(file, text string) {
	p := filepath.Join(d.home, filepath.FromSlash(file))
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		d.t.Fatal(err)
	}
}

// save saves the session as this device has it, and returns the result and
// what the store has then.
func (d *device) save(transcript string) (*SaveResult, *archive.Archive) {
	d.t.Helper()
	d.write("s.jsonl", transcript)
	res, err := Save(context.Background(), d.o)
	if err != nil {
		d.t.Fatal(err)
	}
	d.o.Last = &res.Last
	a, err := Fetch(context.Background(), d.o.Store, res.Token)
	if err != nil {
		d.t.Fatal(err)
	}
	return res, a
}

func testVault(t *testing.T) (*vault.Vault, *store.Dir) {
	key, err := token.New()
	if err != nil {
		t.Fatal(err)
	}
	return &vault.Vault{Key: key}, &store.Dir{Root: filepath.Join(t.TempDir(), "store")}
}

// repo makes a repository with one commit, pushed, and returns a function
// that clones it.
func repo(t *testing.T) (clone func() string) {
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	run(t, tmp, "git", "init", "-q", "--bare", "-b", "main", remote)
	n := 0
	clone = func() string {
		n++
		dir := filepath.Join(tmp, fmt.Sprint("clone", n))
		run(t, tmp, "git", "clone", "-q", remote, dir)
		return dir
	}
	first := clone()
	earlier(t, func() { commit(t, first, "app.txt", "v1\n") })
	run(t, first, "git", "push", "-q", "origin", "main")
	return clone
}

// earlier runs f, whose commits are from an hour ago, as those are that a
// clone gets from others. One of the same second as its clone counts as made
// there.
func earlier(t *testing.T, f func()) {
	t.Setenv("GIT_COMMITTER_DATE", time.Now().Add(-time.Hour).Format(time.RFC3339))
	f()
	t.Setenv("GIT_COMMITTER_DATE", "")
}

func commit(t *testing.T, dir, file, text string) {
	os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644)
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", file)
}

// A cloud session that goes on in a new container has a transcript rebuilt
// from its last compaction on, in a fresh clone. Its saves keep the rest.
func TestSaveInNewContainer(t *testing.T) {
	v, st := testVault(t)
	clone := repo(t)

	src := clone()
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2, uncommitted\n"), 0o644)
	first := newDevice(t, st, v, src)
	first.write("memory/MEMORY.md", "- prefers Go\n")
	first.write("s/tool-results/one.txt", "the first output")
	first.write("s/subagents/agent-a.jsonl", said("a1 look", "a2 found"))
	title := `{"type":"custom-title","customTitle":"The plan"}` + "\n"
	res, _ := first.save(title + said("u1 first words", "u2 more", "u3 summary", "u4 then"))
	if res.Kept || res.Last.Kept || res.Last.Work == "" {
		t.Errorf("first save: %+v", res)
	}

	check := func(what string, res *SaveResult, a *archive.Archive, transcript string, patches int, reason string) {
		t.Helper()
		if string(a.Transcript) != transcript {
			t.Errorf("%s: transcript:\n%swant:\n%s", what, a.Transcript, transcript)
		}
		if string(a.Files["tool-results/one.txt"]) != "the first output" || string(a.Files["tool-results/two.txt"]) != "the second output" ||
			string(a.Files["subagents/agent-a.jsonl"]) != said("a1 look", "a2 found", "a3 went on") || string(a.Memory["MEMORY.md"]) != "- prefers Go\n" {
			t.Errorf("%s: files %q, memory %q", what, a.Files, a.Memory)
		}
		if a.Manifest.SessionDir == "" || res.Entry.Title != "The plan" || res.Turns != res.Entry.Messages || !res.Last.Kept {
			t.Errorf("%s: %+v, entry %+v", what, res, res.Entry)
		}
		if len(a.Patches) != patches || len(res.Manifest.Patches) != patches || res.Kept != (reason != "") || res.Worktree != reason {
			t.Errorf("%s: %d patches, kept %v, reason %q; want %d and %q", what, len(a.Patches), res.Kept, res.Worktree, patches, reason)
		}
	}
	dst := clone()
	second := newDevice(t, st, v, dst)
	second.write("s/tool-results/two.txt", "the second output")
	second.write("s/subagents/agent-a.jsonl", said("a2 rebuilt", "a3 went on"))
	rebuilt := said("u3 rebuilt", "u4 rebuilt", "u5 again")
	all := title + said("u1 first words", "u2 more", "u3 summary", "u4 then", "u5 again")
	const clean = "nothing new here"
	res, a := second.save(rebuilt)
	check("new container", res, a, all, 1, clean)
	if res.Turns != 5 {
		t.Errorf("%d messages, want 5", res.Turns)
	}
	base := a.Manifest.Base
	res, a = second.save(rebuilt + said("u6 on"))
	check("next turn", res, a, all+said("u6 on"), 1, clean)

	// A restore has all of it.
	to := clone()
	back, err := Restore(context.Background(), RestoreOptions{Store: st, Token: res.Token, Dir: to})
	if err != nil || back.Worktree != "" || !strings.Contains(back.Rendered, "first words") {
		t.Errorf("restore: %v, %+v", err, back)
	}
	if app, _ := os.ReadFile(filepath.Join(to, "app.txt")); string(app) != "v2, uncommitted\n" {
		t.Errorf("app.txt = %q", app)
	}

	// Once the session commits and pushes here, the work is what is here.
	commit(t, dst, "more.txt", "more\n")
	run(t, dst, "git", "push", "-q", "origin", "main")
	res, a = second.save(rebuilt + said("u6 on", "u7 committed"))
	check("after a commit", res, a, all+said("u6 on", "u7 committed"), 0, "")
	if a.Manifest.Base == base || res.Last.Work == "" {
		t.Errorf("after a commit: base %s, %+v", a.Manifest.Base, res.Last)
	}
	os.WriteFile(filepath.Join(dst, "app.txt"), []byte("v3\n"), 0o644)
	os.WriteFile(filepath.Join(dst, "new.txt"), []byte("new\n"), 0o644)
	res, a = second.save(rebuilt + said("u6 on", "u7 committed"))
	check("new changes", res, a, all+said("u6 on", "u7 committed"), 2, "")
	run(t, dst, "git", "checkout", "-q", "app.txt")
	res, a = second.save(rebuilt + said("u6 on", "u7 committed"))
	check("some undone", res, a, all+said("u6 on", "u7 committed"), 1, "")
	os.Remove(filepath.Join(dst, "new.txt"))
	res, a = second.save(rebuilt + said("u6 on", "u7 committed"))
	check("all undone", res, a, all+said("u6 on", "u7 committed"), 0, "")
}

// Changes made in the new container before anything is committed there are
// saved instead of the old container's: a save holds one working copy.
func TestSaveNewChangesInNewContainer(t *testing.T) {
	v, st := testVault(t)
	clone := repo(t)
	src, dst := clone(), clone()
	os.WriteFile(filepath.Join(src, "old.txt"), []byte("old\n"), 0o644)
	newDevice(t, st, v, src).save(said("u1 one"))
	d := newDevice(t, st, v, dst)
	for range 3 {
		if res, a := d.save(said("u1 one")); !res.Kept || a.Patches["old.txt"] == nil {
			t.Errorf("before a change: %+v", res)
		}
	}
	os.WriteFile(filepath.Join(dst, "new.txt"), []byte("new\n"), 0o644)
	if res, a := d.save(said("u1 one", "u2 two")); res.Kept || res.Last.Work == "" || len(a.Patches) != 1 || a.Patches["new.txt"] == nil {
		t.Errorf("after a change: %+v", res)
	}
	os.Remove(filepath.Join(dst, "new.txt"))
	if res, a := d.save(said("u1 one", "u2 two", "u3 three")); res.Kept || len(a.Patches) != 0 {
		t.Errorf("after undoing it: %+v", res)
	}

	// So is a commit that isn't pushed: its files are in no other clone.
	newDevice(t, st, v, src).save(said("u1 one"))
	dst = clone()
	commit(t, dst, "local.txt", "local\n")
	d = newDevice(t, st, v, dst)
	if res, a := d.save(said("u1 one")); res.Kept || len(a.Patches) != 1 || a.Patches["local.txt"] == nil {
		t.Errorf("after a commit: %+v", res)
	}

	// Nor is there anything to keep where all was committed.
	run(t, dst, "git", "push", "-q", "origin", "main")
	if res, a := d.save(said("u1 one")); res.Kept || len(a.Patches) != 0 {
		t.Errorf("after pushing it: %+v", res)
	}
	commit(t, dst, "next.txt", "next\n")
	run(t, dst, "git", "push", "-q", "origin", "main")
	dst = clone()
	if res, a := newDevice(t, st, v, dst).save(said("u1 one")); res.Kept || a.Manifest.Base != run(t, dst, "git", "rev-parse", "HEAD") {
		t.Errorf("with all committed: %+v", res)
	}
}

// A pull or a checkout is no work of the session: what the old container
// hadn't committed stays in the save. A commit made here is, even if the
// session pushes it before its first save here.
func TestSaveKeepsWorktreeWithoutNewWork(t *testing.T) {
	v, st := testVault(t)
	clone := repo(t)
	src, other := clone(), clone()
	run(t, src, "git", "checkout", "-q", "-b", "work")
	earlier(t, func() { commit(t, src, "pushed.txt", "pushed\n") })
	run(t, src, "git", "push", "-q", "-u", "origin", "work")
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2\n"), 0o644)
	newDevice(t, st, v, src).save(said("u1 one"))

	dst, late := clone(), clone()
	earlier(t, func() {
		commit(t, other, "theirs.txt", "theirs\n")
		run(t, other, "git", "push", "-q", "origin", "main")
		commit(t, other, "pr.txt", "in a pull request\n") // on no branch of the remote
		run(t, other, "git", "push", "-q", "origin", "main:refs/pull/7/head")
	})
	d := newDevice(t, st, v, dst)
	for i, do := range []string{"status", "checkout -q work", "checkout -q main", "pull -q", "fetch -q origin pull/7/head", "checkout -q FETCH_HEAD", "checkout -q work", "merge -q --no-edit FETCH_HEAD"} {
		run(t, dst, append([]string{"git"}, strings.Fields(do)...)...)
		if res, a := d.save(said("u1 one", fmt.Sprintf("v%d on", i))); !res.Kept || a.Patches["app.txt"] == nil {
			t.Errorf("after git %v: %+v", do, res)
		}
	}
	commit(t, late, "mine.txt", "mine\n")
	run(t, late, "git", "push", "-q", "origin", "main:mine")
	if res, a := newDevice(t, st, v, late).save(said("u1 one", "w1 pushed")); res.Kept || len(a.Patches) != 0 {
		t.Errorf("after a commit: %+v", res)
	}
}

// Set-up can change the same files in every container, such as a lock file.
// That is no work of the session either, unless it is all that was saved.
func TestSaveKeepsWorktreeAfterSetup(t *testing.T) {
	v, st := testVault(t)
	clone := repo(t)
	src := clone()
	earlier(t, func() {
		commit(t, src, "lock.txt", "1\n")
		commit(t, src, "sample.txt", "a sample\n")
	})
	run(t, src, "git", "push", "-q", "origin", "main")
	secret := fakeToken(rand.New(rand.NewSource(3))) // not in the save, which it is compared to
	setup := func(dir, lock string) {
		os.WriteFile(filepath.Join(dir, "lock.txt"), []byte(lock), 0o644)
		os.WriteFile(filepath.Join(dir, ".npmrc"), []byte("token="+secret+"\n"), 0o644)
		os.Remove(filepath.Join(dir, "sample.txt"))
	}
	setup(src, "2\n")
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2\n"), 0o644)
	newDevice(t, st, v, src).save(said("u1 one"))

	dst := clone()
	setup(dst, "2\n")
	d := newDevice(t, st, v, dst)
	for range 2 {
		if res, a := d.save(said("u1 one")); !res.Kept || strings.Join(sortedKeys(a.Patches), " ") != ".npmrc app.txt lock.txt" || len(a.Manifest.Deleted) != 1 {
			t.Errorf("after the same set-up: %+v", res)
		}
	}
	run(t, dst, "git", "add", "-A")
	run(t, dst, "git", "commit", "-q", "-m", "set-up")
	if res, a := d.save(said("u1 one")); !res.Kept || a.Patches["app.txt"] == nil {
		t.Errorf("after committing it: %+v", res)
	}
	setup(dst, "3\n")
	if res, a := d.save(said("u1 one", "u2 two")); res.Kept || strings.Join(sortedKeys(a.Patches), " ") != ".npmrc lock.txt" {
		t.Errorf("after another change: %+v", res)
	}

	// Nor does it bring the session back to another commit.
	src, dst = clone(), clone()
	earlier(t, func() { commit(t, src, "done.txt", "done\n") })
	run(t, src, "git", "push", "-q", "origin", "main:work")
	os.WriteFile(filepath.Join(src, "lock.txt"), []byte("4\n"), 0o644)
	newDevice(t, st, v, src).save(said("u1 one"))
	os.WriteFile(filepath.Join(dst, "lock.txt"), []byte("4\n"), 0o644)
	d = newDevice(t, st, v, dst)
	for _, do := range []string{"status", "commit -q -a -m set-up"} {
		run(t, dst, append([]string{"git"}, strings.Fields(do)...)...)
		if res, a := d.save(said("u1 one")); !res.Kept || a.Manifest.Base != run(t, src, "git", "rev-parse", "HEAD") {
			t.Errorf("on another commit, after git %s: %+v", do, res)
		}
	}

	// A commit that is pushed from here is, whatever it changes.
	run(t, dst, "git", "push", "-q", "origin", "main:set-up")
	if res, a := d.save(said("u1 one")); res.Kept || a.Manifest.Base != run(t, dst, "git", "rev-parse", "HEAD") {
		t.Errorf("after pushing it: %+v", res)
	}
}

// After a restore the work is what is here, from the next save on.
func TestSaveAfterRestore(t *testing.T) {
	v, st := testVault(t)
	clone := repo(t)
	src, dst := clone(), clone()
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2\n"), 0o644)
	os.WriteFile(filepath.Join(src, "new.txt"), []byte("new\n"), 0o644)
	res, _ := newDevice(t, st, v, src).save(said("u1 one"))
	if back, err := Restore(context.Background(), RestoreOptions{Store: st, Token: res.Token, Dir: dst}); err != nil || back.Worktree != "" {
		t.Fatal(err, back)
	}
	d := newDevice(t, st, v, dst)
	if res, a := d.save(said("u1 one")); res.Kept || res.Last.Work == "" || len(a.Patches) != 2 {
		t.Errorf("after a restore: %+v", res)
	}
	os.Remove(filepath.Join(dst, "new.txt"))
	if res, a := d.save(said("u1 one", "u2 two")); res.Kept || len(a.Patches) != 1 {
		t.Errorf("after undoing some of it: %+v", res)
	}

	// Also if it is committed first.
	dst = clone()
	if back, err := Restore(context.Background(), RestoreOptions{Store: st, Token: res.Token, Dir: dst}); err != nil || back.Worktree != "" {
		t.Fatal(err, back)
	}
	run(t, dst, "git", "commit", "-q", "-a", "-m", "work")
	if res, a := newDevice(t, st, v, dst).save(said("u1 one", "u2 two")); res.Kept || len(a.Patches) != 1 {
		t.Errorf("after committing it: %+v", res)
	}

	// Also where no branch has the commit that the work is based on, as far as
	// the clone knows.
	src, dst = clone(), clone()
	earlier(t, func() { commit(t, src, "done.txt", "done\n") })
	run(t, src, "git", "push", "-q", "origin", "main:work")
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v3\n"), 0o644)
	os.Remove(filepath.Join(src, "done.txt"))
	res, _ = newDevice(t, st, v, src).save(said("u1 one"))
	if back, err := Restore(context.Background(), RestoreOptions{Store: st, Token: res.Token, Dir: dst}); err != nil || back.Worktree != "" {
		t.Fatal(err, back)
	}
	d = newDevice(t, st, v, dst)
	if res, _ := d.save(said("u1 one")); res.Kept {
		t.Errorf("after a restore on an unknown commit: %+v", res)
	}
	run(t, dst, "git", "checkout", "-q", "app.txt")
	if res, a := d.save(said("u1 one", "u2 two")); res.Kept || len(a.Patches) != 0 {
		t.Errorf("after undoing some of that: %+v %v", res, sortedKeys(a.Patches))
	}
}

// A device that only goes on with the conversation keeps the working copy of
// another, which can still replace it by its own.
func TestSaveAfterAnotherDevice(t *testing.T) {
	v, st := testVault(t)
	clone := repo(t)
	src := clone()
	edit := func(text string) { t.Helper(); os.WriteFile(filepath.Join(src, "app.txt"), []byte(text), 0o644) }
	edit("v2\n")
	first, second := newDevice(t, st, v, src), newDevice(t, st, v, clone())
	first.save(said("u1 one"))
	other := func(more string) {
		t.Helper()
		if res, a := second.save(said("u1 one") + more); !res.Kept || !res.Last.Kept || res.Last.Work != "" || a.Patches["app.txt"] == nil {
			t.Errorf("the other device: %+v", res)
		}
	}
	other("")
	edit("v1\n") // as committed
	if res, a := first.save(said("u1 one", "u2 undone")); res.Kept || len(a.Patches) != 0 {
		t.Errorf("after undoing the change: %+v", res)
	}
	edit("v3\n")
	first.save(said("u1 one", "u2 undone"))
	other(said("u2 undone"))
	first.o.SkipWorktree = true // as sync does
	if res, _ := first.save(said("u1 one", "u2 undone", "u3 on")); !res.Kept || res.Last.Work == "" || res.Last.Kept {
		t.Errorf("sync: %+v", res)
	}
	other(said("u2 undone", "u3 on"))
	first.o.SkipWorktree = false
	run(t, src, "git", "commit", "-q", "-a", "-m", "v3")
	run(t, src, "git", "push", "-q", "origin", "main")
	if res, a := first.save(said("u1 one", "u2 undone", "u3 on")); res.Kept || len(a.Patches) != 0 || a.Manifest.Base != run(t, src, "git", "rev-parse", "HEAD") {
		t.Errorf("after pushing it: %+v", res)
	}
}

// Tool outputs stay in the save while there is room, the smallest first, as
// when they are read here.
func TestSaveKeepsFiles(t *testing.T) {
	defer func(n int) { maxSessionFiles = n }(maxSessionFiles)
	maxSessionFiles = 100
	v, st := testVault(t)
	first, second := newDevice(t, st, v, ""), newDevice(t, st, v, "")
	for file, size := range map[string]int{"a": 60, "b": 30, "c": 20, "d": 200} {
		first.write("s/tool-results/"+file, strings.Repeat(file, size))
	}
	files := func(a *archive.Archive) string { return strings.Join(sortedKeys(a.Files), " ") }
	res, a := first.save(said("u1 one"))
	if files(a) != "tool-results/b tool-results/c" || len(res.Skipped) != 2 {
		t.Errorf("first save has %s, and left out %v", files(a), res.Skipped)
	}
	second.write("s/tool-results/e", strings.Repeat("e", 55))
	for i, skipped := range []int{1, 0} { // what was left out is gone
		res, a = second.save(said("u1 one"))
		if files(a) != "tool-results/c tool-results/e" || len(res.Skipped) != skipped || !res.Last.Kept {
			t.Errorf("save %d elsewhere has %s, and left out %v", i, files(a), res.Skipped)
		}
	}
}

// Copies of a session that went their own ways, on two computers or from a
// backup, add to its save by turns.
func TestSaveFromTwoDevices(t *testing.T) {
	v, st := testVault(t)
	a, b := newDevice(t, st, v, ""), newDevice(t, st, v, "")
	shared := said("u1 one", "u2 two")
	a.save(shared + said("u3 three"))
	for _, s := range []struct {
		d          *device
		here, want string
		kept       bool
	}{
		{b, shared, said("u3 three"), true}, // an older copy
		{b, shared + said("v1 other"), said("u3 three", "v1 other"), true},
		{a, shared + said("u3 three", "u4 four"), said("u3 three", "v1 other", "u4 four"), true},
		{a, shared + said("u3 three", "u4 four", "u5 five"), said("u3 three", "v1 other", "u4 four", "u5 five"), true},
		{b, shared + said("v1 other", "v2 more"), said("u3 three", "v1 other", "u4 four", "u5 five", "v2 more"), true},
		{b, shared + said("u3 three", "v1 other", "u4 four", "u5 five", "v2 more"), said("u3 three", "v1 other", "u4 four", "u5 five", "v2 more"), false}, // brought up to date
	} {
		res, got := s.d.save(s.here)
		if string(got.Transcript) != shared+s.want || res.Last.Kept != s.kept {
			t.Fatalf("saved:\n%sfrom:\n%s(kept %v), want:\n%s", got.Transcript, s.here, res.Last.Kept, shared+s.want)
		}
	}
}

// counting counts the archives read from a store.
type counting struct {
	store.Store
	n int
}

func (c *counting) Get(ctx context.Context, name string) ([]byte, error) {
	if strings.HasPrefix(name, "v1/s/") {
		c.n++
	}
	return c.Store.Get(ctx, name)
}

// A device reads the last save only for what it lacks.
func TestSaveReadsLastSaveOnlyIfNeeded(t *testing.T) {
	v, dir := testVault(t)
	st := &counting{Store: dir}
	clone := repo(t)
	src := clone()
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2\n"), 0o644)
	d, other := newDevice(t, st, v, src), newDevice(t, st, v, "")
	d.write("memory/old.md", "old\n")
	step := func(what string, dev *device, transcript string, want int) *archive.Archive {
		t.Helper()
		st.n = -1 // for the check in save
		_, a := dev.save(transcript)
		if st.n != want {
			t.Errorf("%s: read %d archives, want %d", what, st.n, want)
		}
		return a
	}
	step("first save", d, said("u1 one"), 1) // there could be one without its entry
	os.Remove(filepath.Join(d.home, "memory", "old.md"))
	if a := step("next save", d, said("u1 one", "u2 two"), 0); len(a.Memory) != 0 {
		t.Error("a memory file deleted here is still in the save")
	}
	d.o.SkipWorktree = true
	if a := step("sync, which keeps the working copy", d, said("u1 one", "u2 two", "u3 three"), 1); len(a.Patches) != 1 || len(a.Memory) != 0 {
		t.Errorf("sync: %d patches, memory %v", len(a.Patches), a.Memory)
	}
	d.o.SkipWorktree = false
	step("a turn after sync", d, said("u1 one", "u2 two", "u3 three", "u4 four"), 0)
	step("another device", other, said("u1 one", "u2 two"), 1)
	step("after another device", d, said("u1 one", "u2 two", "u3 three", "u4 four"), 1)
	step("and again", d, said("u1 one", "u2 two", "u3 three", "u4 four", "u5 five"), 0)
	lost := said("u3 three", "u4 four", "u5 five", "u6 six", "u7 seven", "u8 eight")
	if a := step("a transcript that lost its beginning", d, lost, 1); string(a.Transcript) != said("u1 one", "u2 two")+lost {
		t.Errorf("after losing its beginning:\n%s", a.Transcript)
	}

	// Claude Code deletes tool outputs after 30 days, even of a session in use.
	old := newDevice(t, st, v, "")
	old.o.SessionID = "old"
	old.write("s/tool-results/one.txt", "one")
	old.write("s/tool-results/two.txt", "two")
	old.write("memory/a.md", "a\n")
	old.write("memory/b.md", "b\n")
	step("a session with tool outputs", old, said("u1 one"), 1)
	old.write("s/tool-results/three.txt", "three")
	step("with one more", old, said("u1 one", "u2 two"), 0)
	os.Remove(filepath.Join(old.home, "s", "tool-results", "one.txt"))
	os.Remove(filepath.Join(old.home, "memory", "a.md"))
	for i, more := range []string{"", said("u3 three")} {
		if a := step("after the clean-up", old, said("u1 one", "u2 two")+more, 1); len(a.Files) != 3 || len(a.Memory) != 1 {
			t.Errorf("save %d after the clean-up has %v and %v", i, sortedKeys(a.Files), sortedKeys(a.Memory))
		}
	}

	bare := newDevice(t, st, v, "")
	bare.o.SessionID = "t"
	step("a session with no working copy", bare, said("u1 one"), 1)
	step("its next save", bare, said("u1 one", "u2 two"), 0)
}

// A turn whose working copy can't be captured doesn't cost the one saved.
func TestSaveKeepsWorktreeWhenCaptureFails(t *testing.T) {
	v, st := testVault(t)
	src := repo(t)()
	os.WriteFile(filepath.Join(src, "app.txt"), []byte("v2\n"), 0o644)
	d := newDevice(t, st, v, src)
	d.save(said("u1 one"))
	d.o.Dir = t.TempDir() // no repository
	for i, more := range []string{"", said("u2 two"), said("u2 two", "u3 three")} {
		res, a := d.save(said("u1 one") + more)
		if !res.Kept || res.Last.Work == "" || res.Last.Kept || res.Worktree == "" || a.Patches["app.txt"] == nil || res.Entry.Repo == "" {
			t.Errorf("save %d: %+v", i, res)
		}
	}
	d.o.Dir = src
	run(t, src, "git", "checkout", "-q", "app.txt")
	if res, a := d.save(said("u1 one", "u2 two")); res.Kept || res.Worktree != "" || len(a.Patches) != 0 || a.Manifest.Base == "" {
		t.Errorf("back in the repository: %+v", res)
	}
}

// A save cut short by a crash is no reason to stop saving, and a damaged or
// missing catalog entry none to overwrite the archive unread.
func TestSaveOverDamage(t *testing.T) {
	v, st := testVault(t)
	d := newDevice(t, st, v, "")
	res, _ := d.save(said("u1 one", "u2 two"))
	ctx := context.Background()
	object := vault.ArchiveName(res.Token)
	for _, left := range []string{"", "short", strings.Repeat("x", 500)} {
		st.Put(ctx, object, []byte(left))
		d.o.Last = nil
		if _, a := d.save(said("u2 two")); string(a.Transcript) != said("u2 two") {
			t.Errorf("over an archive of %d bytes: %s", len(left), a.Transcript)
		}
	}
	d.save(said("u1 one", "u2 two"))
	st.Put(ctx, v.EntryName("s"), []byte("damaged"))
	if _, a := d.save(said("u2 two", "u3 three")); string(a.Transcript) != said("u1 one", "u2 two", "u3 three") {
		t.Errorf("with a damaged entry: %s", a.Transcript)
	}
	os.Remove(filepath.Join(st.Root, filepath.FromSlash(v.EntryName("s"))))
	if _, a := d.save(said("u3 three", "u4 four")); string(a.Transcript) != said("u1 one", "u2 two", "u3 three", "u4 four") {
		t.Errorf("without its entry: %s", a.Transcript)
	}

	// One that is whole, but that this version can't read, is.
	block, _ := aes.NewCipher(res.Token.Key())
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	st.Put(ctx, object, gcm.Seal(nonce, nonce, []byte("of a later version"), nil))
	d.o.Last = nil
	if _, err := Save(ctx, d.o); !errors.Is(err, archive.ErrUnreadable) {
		t.Errorf("over an archive of a later version: %v", err)
	}
}

// Merging a save with redacted copies of what is here in full neither brings
// a secret back nor piles up copies, and counts each placeholder once.
func TestSaveMergesRedacted(t *testing.T) {
	v, st := testVault(t)
	r := rand.New(rand.NewSource(2))
	one, two, three := fakeToken(r), fakeToken(r), fakeToken(r)
	prompt := `{"type":"last-prompt","lastPrompt":"use ` + one + `"}` + "\n"
	first, second := newDevice(t, st, v, ""), newDevice(t, st, v, "")
	first.write("s/tool-results/one.txt", "GH_TOKEN="+two+"\n")
	first.save(said("u1 start", "u2 use "+one) + prompt)
	here := said("u2 use "+one) + prompt
	for i := range 3 {
		here += said(fmt.Sprintf("v%d on", i))
		res, a := second.save(here)
		all := string(a.Transcript) + string(a.Files["tool-results/one.txt"])
		if strings.Contains(all, one) || strings.Contains(all, two) {
			t.Fatal("a secret reached the archive")
		}
		if n := strings.Count(string(a.Transcript), "\n"); n != 4+i || res.Redacted != 3 || strings.Count(all, "[REDACTED:") != 3 {
			t.Errorf("save %d: %d secrets replaced in %d lines, want 3 in %d:\n%s", i, res.Redacted, n, 4+i, all)
		}
	}

	// What was saved with its secrets loses them once redaction is on.
	v, st = testVault(t)
	first, second = newDevice(t, st, v, ""), newDevice(t, st, v, "")
	first.o.KeepSecrets = true
	first.save(said("u1 use " + three))
	res, a := second.save(said("u2 on"))
	if strings.Contains(string(a.Transcript), three) || res.Redacted != 1 {
		t.Errorf("%d secrets replaced:\n%s", res.Redacted, a.Transcript)
	}
}

// Work that only deletes files is work too: a save in a new container keeps it.
func TestSaveKeepsDeletions(t *testing.T) {
	v, st := testVault(t)
	clone := repo(t)
	src := clone()
	os.Remove(filepath.Join(src, "app.txt"))
	newDevice(t, st, v, src).save(said("u1 one"))
	if res, a := newDevice(t, st, v, clone()).save(said("u1 one", "u2 two")); !res.Kept || strings.Join(a.Manifest.Deleted, " ") != "app.txt" {
		t.Errorf("in a new container: kept %v, deleted %v", res.Kept, a.Manifest.Deleted)
	}
}

// A restored copy finds the tool outputs that only the last save had.
func TestRestoreFindsKeptOutputs(t *testing.T) {
	v, st := testVault(t)
	d := newDevice(t, st, v, "")
	d.write("s/tool-results/one.txt", "the output")
	first := `{"type":"user","uuid":"u1","message":{"role":"user","content":"Output saved to: ` + filepath.Join(d.home, "s", "tool-results", "one.txt") + `"}}` + "\n"
	d.save(first)
	os.RemoveAll(filepath.Join(d.home, "s")) // as in a new container, in the same place
	d.o.Last = nil
	res, _ := d.save(first + said("u2 two"))
	back, err := Restore(context.Background(), RestoreOptions{Store: st, Token: res.Token, Dir: t.TempDir(), Native: true, Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	native, _ := os.ReadFile(back.NativePath)
	want := filepath.Join(strings.TrimSuffix(back.NativePath, ".jsonl"), "tool-results", "one.txt")
	if _, err := os.Stat(want); err != nil || !strings.Contains(string(native), want) {
		t.Errorf("the copy doesn't name its output %s: %v\n%s", want, err, native)
	}
}
