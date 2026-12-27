package worktree

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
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

func write(t *testing.T, root, p, content string, mode fs.FileMode) {
	t.Helper()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
}

// snapshot maps every non-.git, non-ignored path to its mode and content.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	ignored := map[string]bool{}
	for _, p := range strings.Split(run(t, root, "git", "ls-files", "--others", "--ignored", "--exclude-standard", "--directory"), "\n") {
		if p != "" {
			ignored[strings.TrimSuffix(p, "/")] = true
		}
	}
	got := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == ".git" || ignored[filepath.ToSlash(rel)] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		var content []byte
		if fi.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			content = []byte("-> " + target)
		} else if content, err = os.ReadFile(p); err != nil {
			return err
		}
		exec := fi.Mode()&0o100 != 0
		got[filepath.ToSlash(rel)] = map[bool]string{true: "x ", false: "- "}[exec] + string(content)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func diffSnapshots(t *testing.T, want, got map[string]string) {
	t.Helper()
	for p, w := range want {
		if g, ok := got[p]; !ok {
			t.Errorf("missing %s", p)
		} else if g != w {
			t.Errorf("%s differs:\nwant %q\ngot  %q", p, trunc(w), trunc(g))
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			t.Errorf("unexpected %s", p)
		}
	}
}

func trunc(s string) string {
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

// setup creates a bare remote and a source clone with one pushed commit.
func setup(t *testing.T) (remote, src string) {
	t.Helper()
	tmp := t.TempDir()
	remote = filepath.Join(tmp, "remote.git")
	src = filepath.Join(tmp, "src")
	run(t, tmp, "git", "init", "-q", "--bare", "-b", "main", remote)
	run(t, tmp, "git", "clone", "-q", remote, src)
	write(t, src, "README.md", "hello\n", 0o644)
	write(t, src, "src/app.go", "package app\n\nfunc A() {}\n", 0o644)
	write(t, src, "old/gone.txt", "to be deleted\n", 0o644)
	write(t, src, "rename/from.txt", strings.Repeat("rename me\n", 50), 0o644)
	write(t, src, "same.txt", "AAAA\n", 0o644)
	write(t, src, "script.sh", "#!/bin/sh\necho hi\n", 0o644)
	write(t, src, ".gitignore", "*.log\n", 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "base")
	run(t, src, "git", "push", "-q", "origin", "main")
	return remote, src
}

// dotGit returns the content of a repository's own files.
func dotGit(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(filepath.Join(root, ".git"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		files[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestCaptureRestoreExact(t *testing.T) {
	remote, src := setup(t)

	// An unpushed commit: travels as content, not history.
	write(t, src, "unpushed.txt", "committed but not pushed\n", 0o644)
	run(t, src, "git", "add", "unpushed.txt")
	run(t, src, "git", "commit", "-q", "-m", "local only")

	// Working-copy changes of every kind.
	write(t, src, "src/app.go", "package app\n\nfunc A() {}\nfunc B() {}\n", 0o644)       // edit
	write(t, src, "new/untracked.txt", "brand new\n", 0o644)                              // untracked
	write(t, src, "bin/data.bin", string([]byte{0, 1, 2, 255, 0, 0, 7}), 0o644)           // binary
	write(t, src, "README.md", "", 0o644)                                                 // truncated
	os.Remove(filepath.Join(src, "old/gone.txt"))                                         // deleted
	os.Rename(filepath.Join(src, "rename/from.txt"), filepath.Join(src, "rename/to.txt")) // renamed
	os.Chmod(filepath.Join(src, "script.sh"), 0o755)                                      // mode change
	os.Symlink("src/app.go", filepath.Join(src, "link"))                                  // symlink
	write(t, src, "debug.log", "ignored\n", 0o644)                                        // ignored: must not travel
	run(t, src, "git", "add", "src/app.go")                                               // a staged change too

	before := dotGit(t, src)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	for p, content := range dotGit(t, src) {
		if was, ok := before[p]; !ok || was != content {
			t.Errorf("Take changed the repository's %s", p)
		}
	}
	if !c.Pushed {
		t.Error("base should be a pushed commit")
	}
	if pushed := run(t, src, "git", "rev-parse", "origin/main"); c.Base != pushed {
		t.Errorf("base = %s, want pushed origin/main %s", c.Base, pushed)
	}
	if _, ok := c.Patches["debug.log"]; ok {
		t.Error("ignored file was captured")
	}
	wantDeleted := []string{"old/gone.txt", "rename/from.txt"}
	if strings.Join(c.Deleted, ",") != strings.Join(wantDeleted, ",") {
		t.Errorf("deleted = %v, want %v", c.Deleted, wantDeleted)
	}

	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", remote, dst)
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, c.Deleted); err != nil {
		t.Fatal(err)
	}
	want := snapshot(t, src)
	delete(want, "debug.log")
	diffSnapshots(t, want, snapshot(t, dst))
}

func TestSameSecondSameSizeEdit(t *testing.T) {
	_, src := setup(t)
	// Git compares file stat data at one-second granularity. Stage a file and
	// then edit it, same size, within one wall-clock second, so the index
	// entry's stat still matches the edited file. Git catches that edit only
	// because the entry is "racy": its mtime is not older than the index
	// file's. A copy of the index with a fresh, later mtime loses that, and
	// the edit is silently missed.
	sleepToNextSecond()
	start := time.Now().Unix()
	write(t, src, "same.txt", "CCCC\n", 0o644)
	run(t, src, "git", "add", "same.txt")
	write(t, src, "same.txt", "BBBB\n", 0o644)
	if time.Now().Unix() != start {
		t.Skip("setup crossed a second boundary; the race can't be staged")
	}
	sleepToNextSecond()

	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	// Check the post-image blob id in the patch's index line, not the patch
	// body: when the stat data matches, git diff reads the working-tree file
	// for the body, so a body showing BBBB can sit under a header naming the
	// stale staged blob (CCCC).
	patch := string(c.Patches["same.txt"])
	want := run(t, src, "git", "hash-object", "same.txt")
	if !strings.Contains(patch, ".."+want) {
		t.Fatalf("same-second same-size edit was missed: patch post-image is not %s (hash of BBBB):\n%s", want, patch)
	}
}

func TestRestoreRefusesDirty(t *testing.T) {
	remote, src := setup(t)
	write(t, src, "src/app.go", "changed\n", 0o644)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", remote, dst)
	write(t, dst, "README.md", "local edit\n", 0o644)
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, c.Deleted); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("err = %v, want refusal on dirty working copy", err)
	}
}

// restored checks that a capture of src gives a fresh clone the same files.
func restored(t *testing.T, remote, src string, c *Capture) {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", remote, dst)
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, c.Deleted); err != nil {
		t.Fatal(err)
	}
	diffSnapshots(t, snapshot(t, src), snapshot(t, dst))
}

func commit(t *testing.T, dir, file string) string {
	t.Helper()
	write(t, dir, file, file+"\n", 0o644)
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", file)
	return run(t, dir, "git", "rev-parse", "HEAD")
}

// The base is the newest commit that any branch of the remote has, whether or
// not the current branch tracks one and git knows the remote's default branch:
// a cloud container's clone is made with git init and git fetch.
func TestBase(t *testing.T) {
	remote, src := setup(t)
	pushed := run(t, src, "git", "rev-parse", "HEAD")
	check := func(what, dir, base string, changed ...string) {
		t.Helper()
		c, err := Take(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := keys(c.Patches); c.Base != base || !c.Pushed || strings.Join(got, " ") != strings.Join(changed, " ") {
			t.Errorf("%s: base %.8s, pushed %v, with %v; want %.8s with %v", what, c.Base, c.Pushed, got, base, changed)
		}
	}
	cloud := filepath.Join(t.TempDir(), "cloud")
	run(t, src, "git", "init", "-q", "-b", "scratch", cloud)
	run(t, cloud, "git", "remote", "add", "github", remote) // its only remote, whatever the name
	run(t, cloud, "git", "fetch", "-q", "github", "main")
	run(t, cloud, "git", "checkout", "-q", "--no-track", "-b", "work", "github/main")
	check("a clone by fetch", cloud, pushed)
	commit(t, cloud, "one.txt")
	check("a commit on a new branch", cloud, pushed, "one.txt")
	run(t, cloud, "git", "checkout", "-q", "-b", "next", "--track", "work")
	commit(t, cloud, "two.txt")
	check("a branch that tracks a local one", cloud, pushed, "one.txt", "two.txt")
	run(t, cloud, "git", "push", "-q", "github", "next") // without -u
	last := run(t, cloud, "git", "rev-parse", "HEAD")
	check("pushed", cloud, last)
	commit(t, cloud, "three.txt")
	check("a commit after that", cloud, last, "three.txt")

	// Two pushed commits under one that isn't: the one that less changed from.
	t.Setenv("GIT_COMMITTER_DATE", time.Now().Add(time.Hour).Format(time.RFC3339))
	theirs := commit(t, src, "theirs 1.txt")
	run(t, src, "git", "push", "-q", "origin", "main")
	run(t, cloud, "git", "fetch", "-q", "github", "main")
	check("someone else's push", cloud, last, "three.txt")
	run(t, cloud, "git", "merge", "-q", "-m", "merge", "github/main")
	check("a merge of little", cloud, last, "theirs 1.txt", "three.txt")
	for _, f := range []string{"theirs 2.txt", "theirs 3.txt", "theirs 4.txt"} {
		theirs = commit(t, src, f)
	}
	run(t, src, "git", "push", "-q", "origin", "main")
	run(t, cloud, "git", "fetch", "-q", "github", "main")
	run(t, cloud, "git", "merge", "-q", "-m", "merge", "github/main")
	check("a merge of much", cloud, theirs, "one.txt", "three.txt", "two.txt")
}

// What others committed earlier doesn't count, however it got here, and
// neither does a merge of it that git made by itself.
func TestCommittedHere(t *testing.T) {
	before := time.Now().Add(-2 * time.Hour)
	earlier := before.Add(time.Hour).Format(time.RFC3339)
	t.Setenv("GIT_COMMITTER_DATE", earlier)
	remote, src := setup(t)
	theirs := func(ref, file string) {
		t.Helper()
		t.Setenv("GIT_COMMITTER_DATE", earlier)
		run(t, src, "git", "checkout", "-q", "-B", "theirs", "origin/main")
		commit(t, src, file)
		run(t, src, "git", "push", "-q", "origin", "theirs:"+ref)
		t.Setenv("GIT_COMMITTER_DATE", "")
	}
	theirs("refs/pull/7/head", "pr.txt")
	clone := filepath.Join(t.TempDir(), "clone")
	run(t, src, "git", "clone", "-q", remote, clone)
	theirs("refs/heads/main", "main.txt")
	for _, do := range []string{
		"status", "checkout -q -B main origin/main", "fetch -q origin pull/7/head:pr-7", "checkout -q pr-7", "checkout -q main",
		"merge -q pr-7", "reset -q --hard origin/main", "rebase -q pr-7", "reset -q --hard HEAD~1", "cherry-pick --ff pr-7",
		"pull -q --no-rebase --no-edit", "reset -q --hard pr-7", "merge -q --no-edit origin/main", "stash",
	} {
		run(t, clone, append([]string{"git"}, strings.Fields(do)...)...)
		if CommittedHere(clone, "HEAD", before) {
			t.Errorf("after git %s, a commit counts as made here", do)
		}
	}
	run(t, clone, "git", "reset", "-q", "--hard", "pr-7")
	commit(t, clone, "ours.txt")
	if !CommittedHere(clone, "HEAD", before) || CommittedHere(clone, "HEAD", time.Now().Add(time.Hour)) {
		t.Error("the clone's own commit doesn't count, or does after its time")
	}
	since := time.Now()
	for _, do := range []string{"commit -q --amend -m again", "pull -q --rebase origin main", "merge -q --no-edit pr-7"} {
		run(t, clone, append([]string{"git"}, strings.Fields(do)...)...)
		if !CommittedHere(clone, "HEAD", since) {
			t.Errorf("after git %s, the clone's own commit doesn't count", do)
		}
	}
	run(t, clone, "git", "checkout", "-q", "--detach", "origin/main")
	if CommittedHere(clone, "HEAD", before) {
		t.Error("a commit that HEAD doesn't have counts")
	}
}

// How someone set git up doesn't touch what is captured.
func TestCaptureIgnoresSettings(t *testing.T) {
	remote, src := setup(t)
	write(t, src, ".gitattributes", "*.go diff=code\n*.md diff=doc\n", 0o644)
	write(t, src, "src/app.go", "package app\n\nfunc A() {}\nfunc B() {}\n", 0o644)
	write(t, src, "README.md", "hello again\n", 0o644)
	write(t, src, "same.txt", "one\ntwo\nthree\n", 0o644)
	run(t, src, "git", "add", "same.txt")
	run(t, src, "git", "commit", "-q", "-m", "more lines")
	run(t, src, "git", "push", "-q", "origin", "main")
	write(t, src, "same.txt", "one\n2\nthree\n", 0o644)
	write(t, src, "crlf.txt", "one\r\ntwo\n", 0o644)
	want, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	show := filepath.Join(t.TempDir(), "show")
	if err := os.WriteFile(show, []byte("#!/bin/sh\necho for people\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIFF_OPTS", "-u0")
	t.Setenv("GIT_EXTERNAL_DIFF", show)
	for _, set := range []string{"diff.noprefix=true", "diff.mnemonicPrefix=true", "diff.context=0", "diff.external=" + show, "color.ui=always",
		"color.diff=always", "diff.code.command=" + show, "diff.doc.textconv=" + show} {
		key, value, _ := strings.Cut(set, "=")
		run(t, src, "git", "config", key, value)
		c, err := Take(src)
		run(t, src, "git", "config", "--unset", key)
		if err != nil {
			t.Fatalf("with %s: %v", set, err)
		}
		for p, patch := range want.Patches {
			if got := c.Patches[p]; !bytes.Equal(got, patch) {
				t.Errorf("with %s, the patch of %s is:\n%s", set, p, got)
			}
		}
	}
	restored(t, remote, src, want)

	run(t, src, "git", "config", "core.autocrlf", "input")
	run(t, src, "git", "config", "core.safecrlf", "true") // stops git add
	if c, err := Take(src); err != nil || !bytes.Contains(c.Patches["crlf.txt"], []byte("+one\n+two\n")) {
		t.Errorf("with core.safecrlf: %v", err)
	}
}

// .gitattributes can call any file binary, such as a key or a lock file. One
// with text travels as text, so that secrets in it are found.
func TestTextCalledBinary(t *testing.T) {
	remote, src := setup(t)
	write(t, src, ".gitattributes", "*.key binary\n*.lock -diff\n*.cfg diff=x\n*.enc -diff filter=crypt\n", 0o644)
	run(t, src, "git", "config", "diff.x.binary", "true")
	text := []string{"[a].key", "a.key", "b.lock", "c.cfg", "was.bin"}
	for _, p := range text {
		write(t, src, p, "one\r\ntwo", 0o644)
	}
	write(t, src, "was.bin", "a\x00b\n", 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "files")
	run(t, src, "git", "push", "-q", "origin", "main")
	for _, p := range text {
		write(t, src, p, "one\r\nin "+p+"\nthree", 0o644)
	}
	write(t, src, "new.key", "in new.key\n", 0o600)
	write(t, src, "now.bin", "a\x00b", 0o644)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range append(text, "new.key") {
		if patch := c.Patches[p]; !bytes.Contains(patch, []byte("\n+in "+p+"\n")) || bytes.Count(patch, []byte("diff --git ")) != 1 {
			t.Errorf("the patch of %s is:\n%s", p, c.Patches[p])
		}
	}
	if !bytes.Contains(c.Patches["now.bin"], []byte("GIT binary patch")) {
		t.Errorf("the patch of now.bin is:\n%s", c.Patches["now.bin"])
	}
	restored(t, remote, src, c)

	// What a filter encrypts, as git-crypt does, isn't text in git.
	crypt := filepath.Join(t.TempDir(), "crypt")
	if err := os.WriteFile(crypt, []byte("#!/bin/sh\nprintf '\\0'; tr a-z n-za-m\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, src, "git", "config", "filter.crypt.clean", crypt)
	write(t, src, "x.enc", "secret\n", 0o644)
	if c, err = Take(src); err != nil || !bytes.Contains(c.Patches["x.enc"], []byte("GIT binary patch")) {
		t.Errorf("the patch of an encrypted file is, %v:\n%s", err, c.Patches["x.enc"])
	}
}

// Git reads some names as patterns, such as those of Next.js routes.
func TestNamesThatAreNoPatterns(t *testing.T) {
	remote, src := setup(t)
	names := []string{"[id].tsx", "i.tsx", ":x.txt", "a*b", "ab", "Zoë \"q\" \t.txt", "diff --git a", "-n"}
	for _, n := range names {
		write(t, src, n, "one\ntwo\nthree\n", 0o644)
	}
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "routes")
	run(t, src, "git", "push", "-q", "origin", "main")
	for _, n := range names {
		write(t, src, n, "one\nchanged in "+n+"\ndiff --git a/x b/x\nthree\n", 0o644)
	}
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if !bytes.Contains(c.Patches[n], []byte("+changed in "+n+"\n")) {
			t.Errorf("the patch of %q is:\n%s", n, c.Patches[n])
		}
	}
	restored(t, remote, src, c)
}

// Files that take the place of folders and symbolic links, and the reverse.
func TestSwaps(t *testing.T) {
	remote, src := setup(t)
	link := func(target, p string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(src, p)); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(p string) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(src, p)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, src, ".gitattributes", "deep binary\n", 0o644)
	write(t, src, "deep/a/b/c.txt", "c\n", 0o644)
	write(t, src, "deep/a/d.txt", "d\n", 0o644)
	link("src", "link")
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "more")
	run(t, src, "git", "push", "-q", "origin", "main")

	remove("deep")
	write(t, src, "deep", "a file now\n", 0o644)
	remove("README.md")
	write(t, src, "README.md/index.md", "a folder now\n", 0o644)
	remove("link")
	write(t, src, "link", "a file now\n", 0o644)
	remove("same.txt")
	link("script.sh", "same.txt")
	write(t, src, "script.sh", "#!/bin/sh\necho after the two that have two patches\n", 0o644)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	restored(t, remote, src, c)
}

// A clone can have the files of a submodule that was removed.
func TestRemovedSubmodule(t *testing.T) {
	remote, src := setup(t)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	run(t, src, "git", "submodule", "--quiet", "add", remote, "sub")
	run(t, src, "git", "commit", "-q", "-m", "a submodule")
	run(t, src, "git", "push", "-q", "origin", "main")
	run(t, src, "git", "rm", "-q", "-f", "sub")
	write(t, src, "script.sh", "changed\n", 0o755)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.Deleted, ", ") != "sub" && strings.Join(c.Deleted, ", ") != ".gitmodules, sub" {
		t.Errorf("deleted %q", c.Deleted)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", "--recurse-submodules", remote, dst)
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, c.Deleted); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "script.sh")); err != nil || string(b) != "changed\n" {
		t.Errorf("script.sh is %q, %v", b, err)
	}
}

// A save can come from someone else, so what it says was deleted counts only
// for files of the commit.
func TestRestoreDeletesOnlyTrackedFiles(t *testing.T) {
	remote, src := setup(t)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", remote, dst)
	write(t, dst, "../beside.txt", "not in the clone\n", 0o644)
	write(t, dst, "debug.log", "ignored\n", 0o644)
	deleted := []string{"../beside.txt", "src/../../beside.txt", filepath.Join(filepath.Dir(dst), "beside.txt"), "debug.log", ".git/HEAD", "missing.txt", "src", "script.sh"}
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, deleted); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../beside.txt", "debug.log", ".git/HEAD", "src/app.go"} {
		if _, err := os.Lstat(filepath.Join(dst, p)); err != nil {
			t.Errorf("%s is gone: %v", p, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dst, "script.sh")); err == nil {
		t.Error("a deleted file is still there")
	}
}

// Git LFS keeps the content of a file outside git, which has a pointer. A
// changed file travels whole; one that git only reads again, such as after a
// clone, isn't changed. Here the filter is a stand-in for git-lfs.
func TestCaptureLFS(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1") // where git-lfs itself may be set up
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	remote, src := setup(t)
	clean := filepath.Join(t.TempDir(), "clean")
	if err := os.WriteFile(clean, []byte("#!/bin/sh\ncat > \"$0.$$\"\n"+
		"if grep -q '^pointer ' \"$0.$$\"; then cat \"$0.$$\"; else echo pointer $(git hash-object --no-filters \"$0.$$\"); fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	lfs := func(dir string) {
		for _, set := range [][2]string{{"clean", clean}, {"smudge", "cat"}, {"required", "true"}} {
			run(t, dir, "git", "config", "filter.lfs."+set[0], set[1])
		}
	}
	lfs(src)
	write(t, src, ".gitattributes", "*.png filter=lfs diff=lfs merge=lfs -text\n", 0o644)
	write(t, src, "same.png", "same\n", 0o644)
	write(t, src, "a n one.png", "matches a [new] one.png\n", 0o644)
	write(t, src, "logo.png", "logo 1\n", 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "images")
	run(t, src, "git", "push", "-q", "origin", "main")
	touched := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(src, "same.png"), touched, touched); err != nil {
		t.Fatal(err)
	}
	write(t, src, "logo.png", "logo 2\n", 0o755)
	write(t, src, "a [new] one.png", string([]byte{0, 1, 2, 255, 0}), 0o644)
	write(t, src, ":(top)x.png", "x\n", 0o644)
	write(t, src, "README.md", "changed\n", 0o644)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(keys(c.Patches), ", "); got != ":(top)x.png, README.md, a [new] one.png, logo.png" {
		t.Errorf("changed: %s", got)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", remote, dst)
	lfs(dst)
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, c.Deleted); err != nil {
		t.Fatal(err)
	}
	want := snapshot(t, src)
	for _, p := range []string{"same.png", "a n one.png"} {
		want[p] = snapshot(t, dst)[p] // the stand-in downloads nothing
	}
	diffSnapshots(t, want, snapshot(t, dst))

	// A file that git has as it is, from before LFS, isn't changed either.
	write(t, src, "b.png", "from before LFS\n", 0o644)
	run(t, src, "git", "-c", "filter.lfs.clean=", "-c", "filter.lfs.required=false", "add", "b.png")
	run(t, src, "git", "commit", "-q", "-m", "an image", "b.png")
	run(t, src, "git", "push", "-q", "origin", "main")
	if err := os.Chtimes(filepath.Join(src, "b.png"), touched, touched); err != nil {
		t.Fatal(err)
	}
	if c, err = Take(src); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(keys(c.Patches), ", "); got != ":(top)x.png, README.md, a [new] one.png, logo.png" || !bytes.Contains(c.Patches["logo.png"], []byte("+logo 2")) {
		t.Errorf("changed: %s, with the logo:\n%s", got, c.Patches["logo.png"])
	}

	// What counts is the size of the content, not of its pointer.
	defer func(size int64) { maxChanged = size }(maxChanged)
	maxChanged = 1000
	write(t, src, "logo.png", strings.Repeat("logo 3\n", 200), 0o755)
	if c, err = Take(src); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(keys(c.Patches), ", "); got != ":(top)x.png, README.md, a [new] one.png" || strings.Join(c.LeftOut, ", ") != "logo.png" {
		t.Errorf("changed %s, and left out %q", got, c.LeftOut)
	}
}

// Of changed files too large for a save, the largest are left out, whether
// they are new, changed or in a commit that isn't pushed, and so are
// repositories inside this one.
func TestCaptureLeavesOut(t *testing.T) {
	defer func(size int64) { maxChanged = size }(maxChanged)
	maxChanged = 1000
	remote, src := setup(t)
	fill := func(p string, n int) { t.Helper(); write(t, src, p, strings.Repeat("x", n), 0o644) }
	fill("tracked.bin", 10)
	fill("same.bin", 5000) // larger than all, and not changed
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "pushed")
	run(t, src, "git", "push", "-q", "origin", "main")
	fill("committed.bin", 2000)
	fill("tracked.bin", 20)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "not pushed")
	fill("tracked.bin", 2000)
	fill("app/new [1] *.bin", 2000)
	fill("app/new 1 .bin", 300)
	write(t, src, "app/main.go", "beside a large file\n", 0o644)
	write(t, src, "README.md", "small\n", 0o644)
	os.Remove(filepath.Join(src, "src", "app.go"))
	run(t, src, "git", "init", "-q", filepath.Join(src, "inner"))
	write(t, src, "inner/file.txt", "in a repository without a commit\n", 0o644)
	touched := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(src, "same.bin"), touched, touched); err != nil {
		t.Fatal(err)
	}

	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.LeftOut, ", "); got != "app/new [1] *.bin, committed.bin, inner/, tracked.bin" {
		t.Errorf("left out: %s", got)
	}
	if got := strings.Join(keys(c.Patches), ", "); got != "README.md, app/main.go, app/new 1 .bin" || strings.Join(c.Deleted, ", ") != "src/app.go" {
		t.Errorf("changed %s, deleted %q", got, c.Deleted)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", remote, dst)
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, c.Deleted); err != nil {
		t.Fatal(err)
	}
}

// A small change in a large file, or in many files, is a small one.
func TestCaptureMeasuresPatches(t *testing.T) {
	defer func(size int64) { maxChanged = size }(maxChanged)
	maxChanged = 10_000
	remote, src := setup(t)
	lines := func(n int, first string) string { return first + strings.Repeat("one line\n", n) }
	for i := range 40 {
		write(t, src, fmt.Sprintf("many/Zoë %d.txt", i), lines(100, "old name\n"), 0o644)
	}
	write(t, src, "large.txt", lines(2000, "old name\n"), 0o644)     // up to twice the limit
	write(t, src, "too large.txt", lines(3000, "old name\n"), 0o644) // more
	write(t, src, "all new.txt", strings.Repeat("one\n", 3000), 0o644)
	write(t, src, "all new.bin", strings.Repeat("one\x00", 3000), 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "files")
	run(t, src, "git", "push", "-q", "origin", "main")

	for i := range 40 {
		write(t, src, fmt.Sprintf("many/Zoë %d.txt", i), lines(100, "new name\n"), 0o644)
	}
	write(t, src, "large.txt", lines(2000, "new name\n"), 0o644)
	run(t, src, "git", "commit", "-q", "-a", "-m", "not pushed")
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Patches) != 41 || len(c.LeftOut) != 0 {
		t.Errorf("changed %d files, left out %q", len(c.Patches), c.LeftOut)
	}
	restored(t, remote, src, c)

	write(t, src, "too large.txt", lines(3000, "new name\n"), 0o644)
	write(t, src, "all new.txt", strings.Repeat("two\n", 3000), 0o644)
	write(t, src, "all new.bin", strings.Repeat("two\x00", 3000), 0o644)
	if c, err = Take(src); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.LeftOut, ", "); got != "all new.bin, all new.txt, too large.txt" || len(c.Patches) != 41 {
		t.Errorf("changed %d files, left out %s", len(c.Patches), got)
	}
}

func TestTooLarge(t *testing.T) {
	const kB, MB = 1 << 10, 1 << 20
	type files map[string]int64
	many := func(n int, size int64, name func(i int) string) files {
		f := files{}
		for i := range n {
			f[name(i)] = size
		}
		return f
	}
	in := func(folder string, folders int) func(int) string {
		return func(i int) string { return fmt.Sprintf("%s/m%d/%d.js", folder, i%folders, i) }
	}
	source := files{"web/src/a/main.ts": 5 * kB, "web/src/b/large.ts": 100 * kB, "web/public/photo.jpg": 900 * kB, "web/package-lock.json": 400 * kB}
	for _, c := range []struct {
		what    string
		add     []files
		folders string // that aren't new
		want    string
	}{
		{"what just fits", []files{{"a": 64 * MB}}, "", ""},
		{"one large file in a new folder", []files{source, {"web/data/cache.db": 70 * MB}}, "", "web/data/cache.db"},
		{"the largest of a few, by name if they are as large", []files{{"a": 30 * MB, "b/c": 30 * MB, "b/d": 30 * MB, "e": 31 * MB}}, "", "a e"},
		{"a few large files in modules", []files{source, many(60, 2*MB, in("web/node_modules", 30))}, "web web/src web/public", "web/node_modules/"},
		{"modules at the top, with others inside", []files{source, many(60, 2*MB, in("node_modules/a/node_modules", 30))}, "", "node_modules/"},
		{"modules and a file as large", []files{source, many(40, MB, in("web/node_modules", 30)), {"web/data.db": 63 * MB}}, "", "web/data.db"},
		{"a Python environment", []files{source, many(60, 2*MB, in("api/env/lib/python3.12/site-packages", 3))}, "api", "api/env/lib/python3.12/site-packages/"},
		{"many modules in a new app", []files{source, many(12000, 8*kB, in("web/vendor", 400))}, "", "web/vendor/"},
		{"large files in many modules", []files{source, many(300, 400*kB, in("web/vendor", 300))}, "", "web/vendor/"},
		{"many modules in an app that isn't new", []files{source, many(12000, 8*kB, in("web/vendor", 400))}, "web web/src web/public", "web/vendor/"},
		{"those of two new apps", []files{source, many(3000, 31*kB, in("web/vendor", 300)), many(3000, 31*kB, in("api/vendor", 300)), {"api/main.go": 100 * kB}}, "",
			"api/vendor/ web/vendor/"},
		{"a picture in each of many new apps", []files{many(30, 5*MB, in("apps", 30)), many(300, 5*kB, func(i int) string { return fmt.Sprintf("apps/m%d/src/%d.go", i%30, i) })}, "",
			"apps/m0/0.js apps/m1/1.js apps/m10/10.js apps/m11/11.js apps/m12/12.js apps/m13/13.js apps/m14/14.js apps/m15/15.js apps/m16/16.js apps/m17/17.js apps/m18/18.js apps/m19/19.js apps/m2/2.js apps/m20/20.js apps/m21/21.js apps/m22/22.js apps/m23/23.js apps/m24/24.js"},
		{"very many files in an old folder", []files{source, many(5000, 30*kB, in("data/out", 1)), {"data/notes.txt": 5 * kB}}, "data data/out data/out/m0", "data/out/m0/"},
		{"a few in each of very many old folders", []files{source, many(10000, 10*kB, in("lib", 5000))}, "lib web" + strings.Join(slices.Collect(maps.Keys(many(5000, 0, func(i int) string { return fmt.Sprintf(" lib/m%d", i) }))), ""), "lib/"},
		{"very many files at the top", []files{many(5000, 30*kB, func(i int) string { return fmt.Sprint(i) })}, "", "error"},
	} {
		size := map[string]int64{}
		for _, f := range c.add {
			maps.Copy(size, f)
		}
		left := maps.Clone(size)
		names, err := tooLarge(size, strings.Fields(c.folders))
		slices.Sort(names)
		got := strings.Join(names, " ")
		if err != nil {
			got = "error"
		}
		if got != c.want {
			t.Errorf("%s: left out %d: %.300s", c.what, len(names), got)
		}
		if err == nil {
			for _, name := range names {
				maps.DeleteFunc(left, func(p string, _ int64) bool {
					return p == name || strings.HasSuffix(name, "/") && strings.HasPrefix(p, name)
				})
			}
			if n := sum(left); n > maxChanged {
				t.Errorf("%s: %d MB are left", c.what, n>>20)
			}
		}
	}

	// Not a whole folder where it needn't be: what isn't new may be edited.
	var old []string
	photos := files{"img/index.html": 5 * kB}
	for i := range 400 {
		photos[fmt.Sprintf("img/%d/%d.jpg", i%40, i)] = 300 * kB
		old = append(old, "img", fmt.Sprintf("img/%d", i%40))
	}
	nested := many(127, 513*kB, in("old/a/small", 1)) // all that fits
	maps.Copy(nested, many(499, MB, func(i int) string { return fmt.Sprintf("old/a/%d", i) }))
	maps.Copy(nested, many(500, MB, func(i int) string { return fmt.Sprintf("old/a/b/%d", i) }))
	pictures := files{"data/labels.csv": 4 * kB}
	for i := range 100 {
		maps.Copy(pictures, many(300+4*i, 60*kB, func(j int) string { return fmt.Sprintf("data/m%d/%d.jpg", i, j) }))
	}
	for _, c := range []struct {
		what    string
		size    files
		folders []string
		names   int
		has     string
	}{
		{"photos in many old folders", photos, old, 182, "img/0/0.jpg"},
		{"modules that aren't new", many(60, 2*MB, in("node_modules", 2)), []string{"node_modules"}, 28, "node_modules/m0/0.js"},
		{"very many in new folders beside a small file", pictures, []string{"data"}, 98, "data/m98/"},
		{"photos in a few new folders", many(300, 400*kB, in("web/public", 3)), nil, 137, "web/public/m0/0.js"},
		{"as many in a folder as inside another", nested, []string{"old", "old/a", "old/a/b", "old/a/small"}, 500, "old/a/b/"},
	} {
		if names, err := tooLarge(c.size, c.folders); len(names) != c.names || !slices.Contains(names, c.has) || err != nil {
			t.Errorf("%s: left out %d, %v", c.what, len(names), err)
		}
	}
}

// What was done in a submodule isn't saved, and the save says so.
func TestCaptureNamesSubmodules(t *testing.T) {
	remote, src := setup(t)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	run(t, src, "git", "submodule", "--quiet", "add", remote, "sub")
	run(t, src, "git", "commit", "-q", "-m", "a submodule")
	run(t, src, "git", "push", "-q", "origin", "main")
	if err := os.Symlink("sub", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(src, "sub")
	for _, s := range []struct {
		what, leftOut string
		do            func()
	}{
		{"as it was", "", func() {}},
		{"a new file", "sub/", func() { write(t, sub, "new.txt", "new\n", 0o644) }},
		{"a commit", "sub/", func() { commit(t, sub, "new.txt") }},
		{"that commit in the project too", "sub/", func() { run(t, src, "git", "commit", "-q", "-m", "newer", "sub") }},
		{"a changed file", "sub/", func() {
			run(t, src, "git", "reset", "-q", "--hard", "origin/main")
			run(t, sub, "git", "reset", "-q", "--hard", "HEAD~1")
			write(t, sub, "README.md", "changed\n", 0o644)
		}},
		{"no submodule any more", "sub/", func() { run(t, src, "git", "rm", "-q", "--cached", "sub") }},
	} {
		s.do()
		c, err := Take(src)
		if err != nil {
			t.Fatalf("%s: %v", s.what, err)
		}
		if got := strings.Join(c.LeftOut, " "); got != s.leftOut || c.Patches["link"] == nil || c.Patches["sub"] != nil {
			t.Errorf("%s: left out %q, changed %v", s.what, got, keys(c.Patches))
		}
	}
}

func TestNoRemote(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q", "-b", "main")
	write(t, dir, "a.txt", "a\n", 0o644)
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", "init")
	write(t, dir, "a.txt", "b\n", 0o644)
	c, err := Take(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pushed {
		t.Error("base reported as pushed with no remote")
	}
	if head := run(t, dir, "git", "rev-parse", "HEAD"); c.Base != head {
		t.Errorf("base = %s, want HEAD %s", c.Base, head)
	}
	if _, ok := c.Patches["a.txt"]; !ok {
		t.Error("edit not captured")
	}
}

func sleepToNextSecond() {
	now := time.Now()
	time.Sleep(now.Truncate(time.Second).Add(time.Second).Sub(now) + 10*time.Millisecond)
}

func keys(m map[string][]byte) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func TestWithoutCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"https://x-access-token:abc123@github.com/o/r.git": "https://github.com/o/r.git",
		"https://abc123@github.com/o/r":                    "https://github.com/o/r",
		"ssh://git@host:22/o/r.git":                        "ssh://host:22/o/r.git",
		"https://github.com/o/r.git":                       "https://github.com/o/r.git",
		"git@github.com:o/r.git":                           "git@github.com:o/r.git",
		"/srv/git/r.git":                                   "/srv/git/r.git",
		"https://host/r.git?access_token=abc123":           "https://host/r.git",
		"https://user:p%zz@host/r.git":                     "https://host/r.git",
		"https://user:pa/ss@host/r.git":                    "https://host/r.git",
	} {
		if got := withoutCredentials(in); got != want {
			t.Errorf("withoutCredentials(%q) = %q, want %q", in, got, want)
		}
	}
}

// What a capture notes of the remote has no credentials.
func TestCaptureWithoutCredentials(t *testing.T) {
	_, src := setup(t)
	run(t, src, "git", "remote", "set-url", "origin", "https://user:not-a-secret@example.com/r.git")
	if c, err := Take(src); err != nil || c.Repo != "https://example.com/r.git" {
		t.Errorf("repo %q, %v", c.Repo, err)
	}
}

// A clone made before the base was pushed fetches it.
func TestRestoreFetchesBase(t *testing.T) {
	remote, src := setup(t)
	dst := filepath.Join(t.TempDir(), "dst")
	run(t, filepath.Dir(dst), "git", "clone", "-q", remote, dst)
	write(t, src, "later.txt", "later\n", 0o644)
	run(t, src, "git", "add", "-A")
	run(t, src, "git", "commit", "-q", "-m", "later")
	run(t, src, "git", "push", "-q", "origin", "main")
	write(t, src, "README.md", "changed\n", 0o644)
	c, err := Take(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := Restore(dst, c.Base, "sesh-restore", c.Patches, c.Deleted); err != nil {
		t.Fatal(err)
	}
	diffSnapshots(t, snapshot(t, src), snapshot(t, dst))
}
