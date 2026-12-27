// Package worktree captures a git working copy as a base commit plus one
// binary patch per changed path, and restores it exactly.
package worktree

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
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
	Head    string            // full commit id of HEAD
	Base    string            // full commit id the patches apply to
	Pushed  bool              // whether Base is reachable from a remote-tracking ref
	Patches map[string][]byte // path -> binary patch against Base
	Deleted []string          // paths present in Base and absent from the working copy
	Edited  []string          // those of both that aren't committed, or not as they are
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
	if c.Head, err = git(root, nil, "rev-parse", "HEAD"); err != nil {
		return nil, err
	}
	if u, err := git(root, nil, "remote", "get-url", remoteName(root)); err == nil {
		c.Repo = withoutCredentials(u)
	}
	c.Base, c.Pushed = base(root, c.Head)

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
	edited, err := st.git(nil, append([]string{"diff-index", "--cached", "--name-only", "--no-renames", "-z", "HEAD"}, rest...)...)
	if err != nil {
		return nil, err
	}
	c.Edited = split(edited)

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
			text, err := st.git(nil, "diff-index", "--cached", "--no-renames", "--patch", "--text", "--full-index", "--diff-filter=d", c.Base, "--", ":(literal)"+p)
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
	var out bytes.Buffer
	if err := s.gitTo(&out, stdin, args...); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (s stage) gitTo(out io.Writer, stdin io.Reader, args ...string) error {
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(s.dir, "index"), "GIT_OBJECT_DIRECTORY=" + filepath.Join(s.dir, "objects"), "GIT_DIFF_OPTS="}
	return gitTo(out, s.root, env, stdin, append([]string{"-c", "lfs.storage=" + filepath.Join(s.dir, "lfs")}, args...)...)
}

// maxChanged caps the changes in one capture, in bytes. Tests lower it.
var maxChanged int64 = 64 << 20

// maxNames caps the names of what is left out for that, which git gets as
// arguments: Windows takes 32 KB of them.
const maxNames = 24 << 10

// leftOut returns what a capture leaves out: repositories inside this one, of
// which git would only keep a commit id, and what tooLarge names. Git needn't
// read any of them.
func (s stage) leftOut(base string) ([]string, error) {
	list := func(args ...string) ([]string, error) {
		out, err := s.git(nil, args...)
		return split(out), err
	}
	s.git(nil, "update-index", "-q", "--refresh") // else a file that was only touched counts as changed
	changed, err := list("diff-index", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", base)
	if err != nil {
		return nil, err
	}
	added, err := list("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var out []string
	size := map[string]int64{}
	for _, p := range slices.Concat(changed, added) {
		file := filepath.Join(s.root, filepath.FromSlash(p))
		fi, err := os.Lstat(file)
		switch {
		case strings.HasSuffix(p, "/"):
			out = append(out, p)
		case err != nil: // deleted
		case fi.Mode().IsRegular():
			size[p] = fi.Size()
		case fi.IsDir(): // a submodule at another commit, or with changes in it
			if _, err := os.Lstat(filepath.Join(file, ".git")); err == nil {
				out = append(out, p+"/")
			}
		}
	}
	if sum(size) > maxChanged {
		s.measure(base, size)
	}
	if sum(size) > maxChanged {
		folders, err := list("ls-tree", "-r", "-d", "--name-only", "-z", base)
		if err != nil {
			return nil, err
		}
		large, err := tooLarge(size, folders)
		if err != nil {
			return nil, err
		}
		out = append(out, large...)
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

// measure sets the size of edited files to that of their patches, which is
// all that a capture takes of them: a line changed in a large file, or in each
// of thousands, isn't much. Files that Git LFS keeps travel whole.
func (s stage) measure(base string, size map[string]int64) {
	diff := func(out io.Writer, args ...string) error {
		args = append([]string{"-c", "core.quotePath=false", "diff-index", "--no-renames", "--ignore-submodules", "--diff-filter=M"}, args...)
		return s.gitTo(out, nil, append(slices.Clone(withoutLFS), args...)...)
	}
	var names bytes.Buffer
	if diff(&names, "--name-only", "-z", base) != nil {
		return
	}
	edited := map[string]int64{}
	for _, p := range split(names.Bytes()) {
		edited[p] = size[p]
	}
	// Git takes a second, and 6 times its size in memory, for a file of 50 MB.
	// So the largest keep their size, if one or all of them are too much.
	args, left := []string{"--patch", "--text", base, "--"}, sum(edited)
	for i, p := range largest(edited) {
		if edited[p] <= 2*maxChanged && left <= 16*maxChanged {
			break
		}
		if i == 100 {
			return
		}
		left -= edited[p]
		args = append(args, ":(exclude,literal)"+p)
	}

	r, w := io.Pipe()
	go func() { w.CloseWithError(diff(w, args...)) }()
	patches := bufio.NewReaderSize(r, 64<<10)
	length := map[string]int64{}
	var file string
	var err error
	for err == nil || err == bufio.ErrBufferFull {
		var line []byte
		line, err = patches.ReadSlice('\n')
		if bytes.HasPrefix(line, []byte("diff --git ")) { // a/NAME b/NAME; one that git quotes isn't found
			file, _, _ = strings.Cut(strings.TrimPrefix(string(line), "diff --git a/"), " b/")
		}
		length[file] += int64(len(line))
	}
	if err != io.EOF {
		return
	}
	for p, n := range length {
		if n < size[p] {
			size[p] = n
		}
	}
}

// tooLarge returns which of the changed files, by their sizes, to leave out
// so that the others come to maxChanged at most: the largest. A new folder of
// installed packages counts as one file, so that what someone wrote beside it
// stays. If many have to go, so does a new folder with some of them in many of
// its subfolders. Those in folders, which aren't new, go as one only if there
// are too many names otherwise. The names of folders end in a slash.
func tooLarge(size map[string]int64, folders []string) ([]string, error) {
	old := map[string]bool{}
	for _, d := range folders {
		old[d] = true
	}
	// asOne has all that is in such a folder count as one file.
	asOne := func(is func(folder string) bool) {
		for _, p := range slices.Collect(maps.Keys(size)) {
			top := ""
			for d := path.Dir(p); d != "."; d = path.Dir(d) {
				if is(d) {
					top = d + "/"
				}
			}
			if top != "" {
				size[top] += size[p]
				delete(size, p)
			}
		}
	}
	asOne(func(d string) bool {
		name := path.Base(d)
		return !old[d] && (name == "node_modules" || name == "site-packages")
	})

	total := sum(size)
	for {
		names, n, long := largest(size), 0, 0
		for left := total; left > maxChanged; n++ {
			left -= size[names[n]]
			long += len(":(exclude,literal)") + len(names[n]) + 1
		}
		// How many parts of each folder have to go, or lose something, and how
		// many of a new folder's subfolders.
		parts, subfolders, seen := map[string]int{}, map[string]int{}, map[string]bool{}
		for _, p := range names[:n] {
			for part, d := p, path.Dir(p); d != "." && !seen[part]; part, d = d, path.Dir(d) {
				seen[part] = true
				parts[d]++
				if part != p && !old[d] {
					subfolders[d]++
				}
			}
		}
		count, least := subfolders, highest(subfolders)
		if n <= 100 || least < 10 {
			if long <= maxNames {
				return names[:n], nil
			}
			// All with more than half of the most, since one at a time takes long.
			if count, least = parts, highest(parts)/2+1; least < 2 {
				return nil, fmt.Errorf("its changes come to %d MB, too many for the %d MB a save holds; list what isn't needed in .gitignore", total>>20, maxChanged>>20)
			}
		}
		// These go as one, other than what has another inside.
		one := map[string]bool{}
		for d, n := range count {
			if n >= least {
				one[d] = true
			}
		}
		for d := range one {
			for d = path.Dir(d); d != "."; d = path.Dir(d) {
				delete(one, d)
			}
		}
		asOne(func(d string) bool { return one[d] })
	}
}

func sum(size map[string]int64) (total int64) {
	for _, n := range size {
		total += n
	}
	return total
}

func highest(count map[string]int) (most int) {
	for _, n := range count {
		most = max(most, n)
	}
	return most
}

// largest returns the names in size, the largest first.
func largest(size map[string]int64) []string {
	return slices.SortedFunc(maps.Keys(size), func(a, b string) int {
		return cmp.Or(cmp.Compare(size[b], size[a]), cmp.Compare(a, b))
	})
}

// withoutLFS has git take the files that Git LFS keeps as they are.
var withoutLFS = []string{"-c", "filter.lfs.process=", "-c", "filter.lfs.clean=", "-c", "filter.lfs.required=false"}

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
		append(slices.Clone(withoutLFS), "add", "--renormalize", "--pathspec-from-file=-", "--pathspec-file-nul")...)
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
		// Not commit them: a cloud session's next save in a new container would
		// take that for its work, in place of what is to be restored.
		return errors.New("working copy has uncommitted changes; stash them first, with git stash -u")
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

// base picks the commit patches are taken against: the newest one that head
// has and a branch of the remote too, as far as this clone knows, so that a
// fresh clone can fetch it. After a merge there can be one on each side; the
// one that fewer files changed from is taken. What was committed since travels
// as file content. If the remote has none, it is head.
func base(root, head string) (commit string, pushed bool) {
	// The commits that no branch of the remote has, then those they are made
	// on, newest first, each after a -.
	out, err := git(root, nil, "rev-list", "--boundary", "--date-order", head, "--not", "--remotes="+remoteName(root))
	if err != nil {
		return head, false
	}
	var shared []string
	for line := range strings.Lines(out) {
		if id, ok := strings.CutPrefix(line, "-"); ok {
			shared = append(shared, strings.TrimSpace(id))
		}
	}
	if len(shared) == 0 {
		return head, out == ""
	}
	if len(shared) == 1 {
		return shared[0], true
	}
	fewest := math.MaxInt
	for _, id := range shared[:min(len(shared), 20)] {
		files, err := gitBytes(root, nil, nil, "diff-tree", "-r", "--name-only", "-z", id, head)
		if n := bytes.Count(files, []byte{0}); err == nil && n < fewest {
			commit, fewest = id, n
		}
	}
	return cmp.Or(commit, shared[0]), true
}

// CommittedHere reports whether rev has a commit that was made in the clone
// at root since then, not fetched. Git logs what moves a clone's HEAD, and a
// commit made here has the time of its entry. A merge that git made by itself,
// such as in a pull, has nothing new.
func CommittedHere(root, rev string, since time.Time) bool {
	log, _ := git(root, nil, "log", "--walk-reflogs", "--date=unix", "--since="+since.UTC().Format(time.RFC3339), "--format=%H HEAD@{%ct} %gd %gs", "HEAD")
	return slices.ContainsFunc(strings.Split(log, "\n"), func(entry string) bool {
		f := strings.SplitN(entry, " ", 4)
		if len(f) < 4 || f[1] != f[2] || strings.Contains(f[3], ": Merge made by ") {
			return false
		}
		_, err := git(root, nil, "merge-base", "--is-ancestor", f[0], rev)
		return err == nil
	})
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
	var out bytes.Buffer
	if err := gitTo(&out, dir, env, stdin, args...); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func gitTo(out io.Writer, dir string, env []string, stdin io.Reader, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	cmd.Stdout = out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		for args[0] == "-c" {
			args = args[2:]
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = errors.New(msg)
		}
		return fmt.Errorf("git %s: %w", args[0], err)
	}
	return nil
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
