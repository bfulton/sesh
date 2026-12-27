// Package worktree captures a git working copy as a base commit plus one
// binary patch per changed path, and restores it exactly.
package worktree

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Capture is a working copy relative to a base commit.
type Capture struct {
	Root    string            // repo top-level directory
	Repo    string            // remote URL, if any
	Branch  string            // current branch, or "HEAD" when detached
	Base    string            // full commit id the patches apply to
	Pushed  bool              // whether Base is reachable from a remote-tracking ref
	Patches map[string][]byte // path -> binary patch against Base
	Deleted []string          // paths present in Base and absent from the working copy
	LeftOut []string          // changed files, new folders and repositories inside this one, not captured; folders end in /
}

// Take captures the working copy of the repo containing dir. Untracked files
// are included and ignored files are not. The user's index is left untouched.
func Take(dir string) (*Capture, error) {
	root, err := git(dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("not a git repository: %w", err)
	}
	c := &Capture{Root: root, Patches: map[string][]byte{}}
	if c.Branch, err = git(root, nil, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return nil, fmt.Errorf("repository has no commits: %w", err)
	}
	if u, err := git(root, nil, "remote", "get-url", remoteName(root)); err == nil {
		c.Repo = withoutCredentials(u)
	}
	if c.Base, c.Pushed, err = base(root); err != nil {
		return nil, err
	}

	tmp, err := os.MkdirTemp("", "sesh-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	st, err := newStage(root, tmp)
	if err != nil {
		return nil, err
	}
	if c.LeftOut, err = st.leftOut(c.Base); err != nil {
		return nil, err
	}
	rest := []string{"--"} // the paths that aren't left out
	for _, p := range c.LeftOut {
		rest = append(rest, ":(exclude,literal)"+p)
	}
	if _, err := st.git(nil, append([]string{"-c", "core.safecrlf=false", "add", "-A"}, rest...)...); err != nil {
		return nil, err
	}

	// Not git diff, which follows the settings for how a person wants to see
	// changes, such as diff.noprefix, diff.external and color.ui.
	diff := func(args ...string) ([]byte, error) {
		args = append([]string{"diff-index", "--cached", "--no-renames"}, append(args, c.Base)...)
		return st.git(nil, append(args, rest...)...)
	}
	changed, err := diff("--name-only", "--diff-filter=d", "-z")
	if err != nil {
		return nil, err
	}
	if err := st.addLFS(changed); err != nil {
		return nil, err
	}
	list, err := diff("--name-status", "-z")
	if err != nil {
		return nil, err
	}
	// One run for all, since there can be thousands. The patches come in the
	// order of the list, each after a line that nothing inside one looks like.
	patches, err := diff("--patch", "--binary", "--full-index", "--diff-filter=d")
	if err != nil {
		return nil, err
	}
	next := func() (patch []byte) {
		n := len(patches)
		if i := bytes.Index(patches, []byte("\ndiff --git ")); i >= 0 {
			n = i + 1
		}
		patch, patches = patches[:n:n], patches[n:]
		return patch
	}
	for fields := split(list); len(fields) > 1; fields = fields[2:] {
		status, p := fields[0], fields[1]
		if status == "D" {
			c.Deleted = append(c.Deleted, p)
			continue
		}
		if c.Patches[p] = next(); len(c.Patches[p]) == 0 {
			return nil, fmt.Errorf("git made no patch for %s", p)
		}
		if status == "T" { // a file that became a symbolic link, or the reverse, has two
			c.Patches[p] = append(c.Patches[p], next()...)
		}
		// .gitattributes can call any file binary. As text, its secrets are found.
		if bytes.Contains(c.Patches[p], []byte("\nGIT binary patch\n")) && isText(filepath.Join(root, filepath.FromSlash(p))) {
			text, err := st.git(nil, "diff-index", "--cached", "--no-renames", "--patch", "--text", "--full-index", c.Base, "--", ":(literal)"+p)
			if err != nil {
				return nil, err
			}
			if !addsBinary(text) { // as an encrypting filter does
				c.Patches[p] = text
			}
		}
	}
	if len(patches) > 0 {
		return nil, errors.New("git made more patches than it lists changed files")
	}
	return c, nil
}

// A stage is a copy of a repository's index to add files to. What git stores
// of them goes beside it, so that a capture leaves nothing in the repository.
type stage struct{ root, dir string }

func newStage(root, dir string) (stage, error) {
	s := stage{root, dir}
	out, err := git(root, nil, "rev-parse", "--git-path", "index", "--git-path", "objects")
	if err != nil {
		return s, err
	}
	index, objects, _ := strings.Cut(out, "\n")
	for _, p := range []*string{&index, &objects} {
		if !filepath.IsAbs(*p) { // git before 2.31 can't be told to
			*p = filepath.Join(root, *p)
		}
	}
	info := filepath.Join(dir, "objects", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return s, err
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return s, err
	}
	// The original's mtime matters: with a fresh one, git treats every entry
	// as clean, and misses edits made in the same second as the last index
	// write, with the same size.
	if err := copyPreservingTime(index, filepath.Join(dir, "index")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	return s, nil
}

func (s stage) git(stdin io.Reader, args ...string) ([]byte, error) {
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(s.dir, "index"), "GIT_OBJECT_DIRECTORY=" + filepath.Join(s.dir, "objects"), "GIT_DIFF_OPTS="}
	return gitBytes(s.root, env, stdin, append([]string{"-c", "lfs.storage=" + filepath.Join(s.dir, "lfs")}, args...)...)
}

// maxChanged caps the changed files in one capture, in bytes, and maxLeftOut
// how many it leaves out for that. Tests lower them.
var maxChanged, maxLeftOut = int64(64 << 20), 100

// leftOut returns what a capture leaves out: repositories inside this one,
// which git would only name, and of the changed files the largest, so that
// the others fit in maxChanged. A folder with nothing but new files, such as
// node_modules, counts as one. Git needn't read any of them.
func (s stage) leftOut(base string) ([]string, error) {
	list := func(args ...string) ([]string, error) {
		out, err := s.git(nil, args...)
		return split(out), err
	}
	s.git(nil, "update-index", "-q", "--refresh") // else a file that was only touched counts as changed
	changed, err := list("diff-index", "--name-only", "--no-renames", "-z", base)
	if err != nil {
		return nil, err
	}
	added, err := list("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var out []string
	size := map[string]int64{}
	var total int64
	for _, p := range slices.Concat(changed, added) {
		if strings.HasSuffix(p, "/") {
			out = append(out, p)
		} else if fi, err := os.Lstat(filepath.Join(s.root, filepath.FromSlash(p))); err == nil && fi.Mode().IsRegular() {
			total += fi.Size() - size[p]
			size[p] = fi.Size()
		}
	}
	if total <= maxChanged {
		return out, nil
	}

	folders, err := list("ls-files", "--others", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return nil, err
	}
	allNew := map[string]bool{}
	for _, p := range folders {
		allNew[strings.TrimSuffix(p, "/")] = true
	}
	for _, p := range added {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if allNew[d] {
				size[d+"/"] += size[p]
				delete(size, p)
				break
			}
		}
	}
	largest := make([]string, 0, len(size))
	for p := range size {
		largest = append(largest, p)
	}
	sort.Slice(largest, func(i, j int) bool {
		a, b := size[largest[i]], size[largest[j]]
		return a > b || a == b && largest[i] < largest[j]
	})
	left := total
	for n, p := range largest {
		if left <= maxChanged {
			break
		}
		if n == maxLeftOut {
			return nil, fmt.Errorf("its changed files come to %d MB, too many for the %d MB a save holds; list what isn't needed in .gitignore", total>>20, maxChanged>>20)
		}
		left -= size[p]
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// addLFS adds the content of the changed files that Git LFS keeps, in place
// of its pointers: until it is pushed, only this clone has that content.
func (s stage) addLFS(changed []byte) error {
	attrs, err := s.git(bytes.NewReader(changed), "check-attr", "-z", "--stdin", "filter")
	if err != nil {
		return err
	}
	var lfs strings.Builder
	for f := split(attrs); len(f) > 2; f = f[3:] { // path, "filter" and its value
		if f[2] == "lfs" {
			lfs.WriteString(":(literal)" + f[0] + "\x00")
		}
	}
	if lfs.Len() == 0 {
		return nil
	}
	_, err = s.git(strings.NewReader(lfs.String()),
		"-c", "filter.lfs.process=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.required=false",
		"add", "--renormalize", "--pathspec-from-file=-", "--pathspec-file-nul")
	return err
}

// isText reports whether a file is text by git's rule, which its name and
// .gitattributes have no part in: no NUL near its start.
func isText(file string) bool {
	if fi, err := os.Lstat(file); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	start := make([]byte, 8000)
	n, _ := io.ReadFull(f, start)
	return !bytes.Contains(start[:n], []byte{0})
}

// addsBinary reports whether a line that a patch adds has a NUL.
func addsBinary(patch []byte) bool {
	for line := range bytes.Lines(patch) {
		if line[0] == '+' && bytes.Contains(line, []byte{0}) {
			return true
		}
	}
	return false
}

// Restore recreates a captured working copy in the repo containing dir. It
// fetches the base commit if needed, checks it out on a new branch, removes
// deleted paths and applies the patches. It refuses to run on a dirty working copy.
func Restore(dir, baseCommit, branch string, patches map[string][]byte, deleted []string) error {
	root, err := git(dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("not a git repository: %w", err)
	}
	if status, err := git(root, nil, "status", "--porcelain"); err != nil {
		return err
	} else if status != "" {
		return errors.New("working copy has uncommitted changes; commit or stash them before restoring")
	}
	if _, err := git(root, nil, "cat-file", "-e", baseCommit+"^{commit}"); err != nil {
		if _, ferr := git(root, nil, "fetch", "--quiet", remoteName(root), baseCommit); ferr != nil {
			return fmt.Errorf("base commit %s is not available locally and could not be fetched: %w", short(baseCommit), ferr)
		}
	}
	if _, err := git(root, nil, "checkout", "--quiet", "-b", branch, baseCommit); err != nil {
		return err
	}
	if err := apply(root, patches, deleted); err != nil {
		return fmt.Errorf("%w (now on the new branch %s)", err, branch)
	}
	return nil
}

// apply makes a clean working copy of the base commit the captured one.
func apply(root string, patches map[string][]byte, deleted []string) error {
	// Deleted files go first, since a folder can have taken the place of one,
	// or the reverse. Someone else may have made the save, so only files of
	// the commit go.
	out, err := gitBytes(root, nil, nil, "ls-files", "-z")
	if err != nil {
		return err
	}
	inBase := map[string]bool{}
	for _, p := range split(out) {
		inBase[p] = true
	}
	for _, p := range deleted {
		if !inBase[p] {
			continue
		}
		file := filepath.Join(root, filepath.FromSlash(p))
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			if fi, serr := os.Lstat(file); serr != nil || !fi.IsDir() { // git, too, leaves the folder of a submodule
				return err
			}
		}
		// Git has no empty folders.
		for d := filepath.Dir(file); d != root && os.Remove(d) == nil; {
			d = filepath.Dir(d)
		}
	}

	paths := make([]string, 0, len(patches))
	for p := range patches {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var all bytes.Buffer
	for _, p := range paths {
		all.Write(patches[p])
	}
	if all.Len() == 0 {
		return nil
	}
	// A pointer to content that Git LFS can't get is no reason to stop.
	_, err = gitBytes(root, []string{"GIT_LFS_SKIP_SMUDGE=1"}, &all, "apply", "--binary", "--whitespace=nowarn", "-")
	return err
}

// base picks the commit patches are taken against: the newest one on the
// current branch that a branch of the remote has too, as far as this clone
// knows, so that a fresh clone can fetch it. What was committed since travels
// as file content. If the remote has none, it is HEAD.
func base(root string) (commit string, pushed bool, err error) {
	head, err := git(root, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", false, err
	}
	// The commits that no branch of the remote has, then those they are made
	// on, newest first, each after a -.
	out, err := git(root, nil, "rev-list", "--boundary", "--date-order", "HEAD", "--not", "--remotes="+remoteName(root))
	if err != nil {
		return head, false, nil
	}
	if _, on, ok := strings.Cut(out, "\n-"); ok {
		on, _, _ = strings.Cut(on, "\n")
		return on, true, nil
	}
	return head, out == "", nil
}

// CommittedHere reports whether commit was made in the clone at root, rather
// than fetched, and not before since: git logs what moves a clone's HEAD.
func CommittedHere(root, commit string, since time.Time) bool {
	log, err := git(root, nil, "log", "--walk-reflogs", "--since="+since.UTC().Format(time.RFC3339), "--format=%H %gs", "HEAD")
	return err == nil && strings.Contains("\n"+log, "\n"+commit+" commit")
}

// remoteName is the remote of the current branch, else the only one there is,
// else origin.
func remoteName(root string) string {
	out, _ := git(root, nil, "remote")
	remotes := strings.Fields(out)
	branch, _ := git(root, nil, "rev-parse", "--abbrev-ref", "HEAD")
	if r, _ := git(root, nil, "config", "branch."+branch+".remote"); slices.Contains(remotes, r) {
		return r
	}
	if len(remotes) == 1 {
		return remotes[0]
	}
	return "origin"
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func copyPreservingTime(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, fi.ModTime(), fi.ModTime())
}

func git(dir string, env []string, args ...string) (string, error) {
	out, err := gitBytes(dir, env, nil, args...)
	return strings.TrimSpace(string(out)), err
}

// split returns the parts of what git prints with -z.
func split(out []byte) []string {
	if len(out) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func gitBytes(dir string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		for args[0] == "-c" {
			args = args[2:]
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = errors.New(msg)
		}
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

// withoutCredentials drops what could carry credentials from a remote URL:
// user information, such as a token in https://x-access-token:TOKEN@host/r,
// and the query and fragment. The URL is only shown, and saves are shared.
// It works on the text, so a password that doesn't parse as a URL goes too.
// An scp-style remote, git@host:path, has no scheme and holds no password.
func withoutCredentials(remote string) string {
	i := strings.Index(remote, "://")
	if i < 0 {
		return remote
	}
	rest := remote[i+3:]
	if q := strings.IndexAny(rest, "?#"); q >= 0 {
		rest = rest[:q]
	}
	// The last @ ends the user information, which may itself hold / or @.
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	return remote[:i+3] + rest
}
