package sesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bfulton/sesh/internal/archive"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
	"github.com/bfulton/sesh/internal/transcript"
	"github.com/bfulton/sesh/internal/vault"
	"github.com/bfulton/sesh/internal/worktree"
)

// What a save keeps of the one it replaces.

// LastSave is what a device notes of a save it made, for its next save of the
// session.
type LastSave struct {
	SavedAt   time.Time `json:"saved_at"`             // as in the catalog
	Size      int       `json:"size"`                 // of the transcript here
	Sum       string    `json:"sum"`                  // its SHA-256
	Files     []string  `json:"files,omitempty"`      // the session and memory files here, by their names in the archive
	MemoryDir string    `json:"memory_dir,omitempty"` // where the memory files are
	Work      string    `json:"work,omitempty"`       // hash of the save's working copy, if it is from here
	Kept      bool      `json:"kept,omitempty"`       // the save has more than there is here
}

// covers reports whether everything in the save l notes is here too, where
// the session is now as in a, with its memory files from memoryDir. Claude
// Code only ever adds to a transcript, but its clean-up deletes old tool
// outputs, even of a session in use. A memory file that is gone was deleted
// on purpose.
func (l *LastSave) covers(a *archive.Archive, memoryDir string) bool {
	for _, name := range l.Files {
		if p, ok := strings.CutPrefix(name, archive.FileName("")); ok {
			if _, ok := a.Files[p]; !ok {
				return false
			}
		}
	}
	return !l.Kept && l.Size <= len(a.Transcript) && l.Sum == sum(a.Transcript[:l.Size]) &&
		(l.MemoryDir == "" || l.MemoryDir == memoryDir)
}

func sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// work returns a hash of the working copy in a.
func work(a *archive.Archive) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%q %q", a.Manifest.Base, a.Manifest.Deleted)
	for _, p := range sortedKeys(a.Patches) {
		fmt.Fprintf(&b, " %q %s", p, sum(a.Patches[p]))
	}
	return sum([]byte(b.String()))
}

// replaced returns the session's last save, which the new one replaces, if it
// may hold anything that isn't here, where the session is as in a, with its
// memory files from memoryDir. mine reports whether this device made it.
func replaced(ctx context.Context, o SaveOptions, tok token.Token, a *archive.Archive, memoryDir string) (last *archive.Archive, mine bool, err error) {
	mine = o.Last != nil
	if o.Vault != nil {
		e, err := o.Vault.Get(ctx, o.Store, o.SessionID)
		switch {
		case errors.Is(err, store.ErrNotFound), errors.Is(err, vault.ErrDecrypt):
			mine = false // there can be a save without its entry, or with a damaged one
		case err != nil:
			return nil, false, fmt.Errorf("reading the session's catalog entry: %w", err)
		default:
			mine = mine && e.SavedAt.Equal(o.Last.SavedAt)
		}
	}
	if mine && o.Last.covers(a, memoryDir) {
		return nil, true, nil
	}
	last, err = lastSave(ctx, o.Store, tok)
	return last, mine, err
}

// lastSave returns the session's last save, or nil if there is none, or none
// that can be opened, such as one that a crash cut short.
func lastSave(ctx context.Context, st store.Store, tok token.Token) (*archive.Archive, error) {
	last, err := Fetch(ctx, st, tok)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, archive.ErrDamaged) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the session's last save, to keep what only it has: %w", err)
	}
	return last, nil
}

// takeWorktree gives a the working copy in o.Dir, or kept that of the last
// save, if there is none to take here. That is also so in a fresh clone,
// where a cloud session goes on in a new container: what another device
// hadn't committed stays, until there is new work here. It reports whether
// the working copy that the new save gets is from here.
func takeWorktree(ctx context.Context, o SaveOptions, a, kept, last *archive.Archive, res *SaveResult) (ours bool, err error) {
	// Another device may have saved the session since, and kept ours.
	ours = last == nil || o.Last != nil && o.Last.Work == work(last)
	if o.SkipWorktree {
		res.Worktree = "no folder given"
	} else if c, err := worktree.Take(o.Dir); err != nil {
		res.Worktree = err.Error()
	} else if !ours && len(last.Patches)+len(last.Manifest.Deleted) > 0 && !newWork(c, last) {
		res.Worktree = "nothing new here"
	} else {
		a.Patches, res.Pushed = c.Patches, c.Pushed
		setWorktree(&a.Manifest, archive.Manifest{Repo: c.Repo, Branch: c.Branch, Base: c.Base, Deleted: c.Deleted, LeftOut: c.LeftOut})
		return true, nil
	}
	if last == nil && o.Last != nil && o.Last.Work != "" {
		if last, err = lastSave(ctx, o.Store, res.Token); err != nil {
			return false, err
		}
	}
	if last == nil || last.Manifest.Base == "" {
		return false, nil
	}
	kept.Patches, kept.Manifest.Redacted = last.Patches, last.Manifest.Redacted
	setWorktree(&kept.Manifest, last.Manifest)
	res.Kept = true
	return ours, nil
}

// newWork reports whether c has work that isn't in last, another device's
// save: an edit, or a commit since. A pull or a checkout is neither, nor is a
// change that last has too: set-up can make the same one in every container.
// If c is all that last has, the work goes on here, after a restore. That may
// have fetched last's base by its id, so that it is HEAD, but no branch has it.
func newWork(c *worktree.Capture, last *archive.Archive) bool {
	isNew := func(p string) bool {
		if patch, ok := c.Patches[p]; ok {
			return !sameChange(patch, last.Patches[p])
		}
		return !slices.Contains(last.Manifest.Deleted, p)
	}
	allOfLast := func(base string, changed []string) bool {
		return base == last.Manifest.Base && len(changed) == len(last.Patches)+len(last.Manifest.Deleted) && !slices.ContainsFunc(changed, isNew)
	}
	all := append(sortedKeys(c.Patches), c.Deleted...)
	if allOfLast(c.Base, all) || allOfLast(c.Head, c.Edited) {
		return true
	}
	rev := "HEAD"
	if !slices.ContainsFunc(all, isNew) {
		rev = c.Base // last has what isn't pushed
	}
	return slices.ContainsFunc(c.Edited, isNew) || worktree.CommittedHere(c.Root, rev, last.Manifest.SavedAt)
}

// sameChange reports whether two patches change a file in the same way. The
// secrets in one may be replaced, but not in its headers, which have hashes of
// the file before and after. Only they, and binary data, start with a letter.
func sameChange(a, b []byte) bool {
	headers := func(patch []byte) (h []byte) {
		for line := range bytes.Lines(patch) {
			if 'a' <= line[0] && line[0] <= 'z' {
				h = append(h, line...)
			}
		}
		return h
	}
	return bytes.Equal(headers(a), headers(b))
}

// setWorktree gives m the working copy that from describes.
func setWorktree(m *archive.Manifest, from archive.Manifest) {
	m.Repo, m.Branch, m.Base, m.Deleted, m.LeftOut = from.Repo, from.Branch, from.Base, from.Deleted, from.LeftOut
}

// merge adds to a what only kept, from the session's last save, has, and
// notes in res whether there is any.
func merge(a, kept *archive.Archive, res *SaveResult) {
	// Both count the placeholders in what they share.
	count := func(name string) {
		if n := kept.Manifest.Redacted[name]; n > a.Manifest.Redacted[name] {
			a.Manifest.Redacted[name] = n
		}
	}
	join := func(name string, saved, cur []byte) []byte {
		out, more := transcript.Merge(saved, cur)
		res.Last.Kept = res.Last.Kept || more
		count(name)
		return out
	}
	if len(kept.Transcript) > 0 {
		a.Transcript = join(archive.TranscriptName, kept.Transcript, a.Transcript)
	}
	for p, cur := range a.Files {
		if saved, ok := kept.Files[p]; ok && strings.HasSuffix(p, ".jsonl") {
			a.Files[p] = join(archive.FileName(p), saved, cur)
		}
	}
	// Smallest first, up to a limit, as readSessionFiles does.
	add := func(files, saved map[string][]byte, name func(string) string, limit int) {
		for _, b := range files {
			limit -= len(b)
		}
		paths := sortedKeys(saved)
		sort.SliceStable(paths, func(i, j int) bool { return len(saved[paths[i]]) < len(saved[paths[j]]) })
		for _, p := range paths {
			if _, ok := files[p]; ok {
				continue
			}
			if len(saved[p]) > limit {
				if !slices.Contains(res.Skipped, name(p)) {
					res.Skipped = append(res.Skipped, name(p))
				}
				continue
			}
			files[p], res.Last.Kept = saved[p], true
			limit -= len(saved[p])
			count(name(p))
		}
	}
	add(a.Files, kept.Files, archive.FileName, maxSessionFiles)
	add(a.Memory, kept.Memory, archive.MemoryName, maxMemory)
	if kept.Manifest.Base != "" {
		a.Patches = kept.Patches
		setWorktree(&a.Manifest, kept.Manifest)
		for p := range a.Patches {
			count(archive.PatchName(p))
		}
	}
}
