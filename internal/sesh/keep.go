package sesh

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	SavedAt time.Time `json:"saved_at"`       // as in the catalog
	Size    int       `json:"size"`           // of the transcript here
	Sum     string    `json:"sum"`            // its SHA-256
	Kept    bool      `json:"kept,omitempty"` // the save has more than there is here

	Worktree bool   `json:"worktree,omitempty"` // the save has a working copy,
	Away     bool   `json:"away,omitempty"`     // which another device saved
	Base     string `json:"base,omitempty"`     // commit of the working copy here, when last looked at
}

// covers reports whether everything in the save l notes is here too, where
// the transcript now is data. Claude Code only ever adds to a transcript.
func (l *LastSave) covers(data []byte) bool {
	return !l.Kept && l.Size <= len(data) && l.Sum == sum(data[:l.Size])
}

func sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// replaced returns the session's last save, which the new one replaces, if it
// may hold anything that isn't here, where the transcript is data. mine
// reports whether this device made it.
func replaced(ctx context.Context, o SaveOptions, tok token.Token, data []byte) (last *archive.Archive, mine bool, err error) {
	mine = o.Last != nil
	if o.Vault != nil {
		e, err := o.Vault.Get(ctx, o.Store, o.SessionID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, false, nil
		case errors.Is(err, vault.ErrDecrypt):
			mine = false // a damaged entry doesn't say
		case err != nil:
			return nil, false, fmt.Errorf("reading the session's catalog entry: %w", err)
		default:
			mine = mine && e.SavedAt.Equal(o.Last.SavedAt)
		}
	}
	if mine && o.Last.covers(data) {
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
// hadn't committed stays, until there are changes here, or a commit.
func takeWorktree(ctx context.Context, o SaveOptions, a, kept, last *archive.Archive, mine bool, res *SaveResult) error {
	note := &res.Last
	if mine {
		note.Base = o.Last.Base
	}
	away := !mine || o.Last.Away
	var c *worktree.Capture
	var err error
	if o.SkipWorktree {
		res.Worktree = "no folder given"
	} else if c, err = worktree.Take(o.Dir); err != nil {
		res.Worktree = err.Error()
	} else {
		moved := note.Base != "" && note.Base != c.Base
		note.Base = c.Base
		if away && !moved && len(c.Patches)+len(c.Deleted) == 0 &&
			last != nil && len(last.Patches)+len(last.Manifest.Deleted) > 0 {
			res.Worktree = "no uncommitted changes here"
		}
	}
	if res.Worktree == "" {
		a.Patches = c.Patches
		a.Manifest.Repo, a.Manifest.Branch, a.Manifest.Base, a.Manifest.Deleted = c.Repo, c.Branch, c.Base, c.Deleted
		res.Pushed, note.Worktree = c.Pushed, true
		return nil
	}
	if last == nil && mine && o.Last.Worktree {
		if last, err = lastSave(ctx, o.Store, res.Token); err != nil {
			return err
		}
	}
	if last == nil || last.Manifest.Base == "" {
		return nil
	}
	m := last.Manifest
	kept.Patches, kept.Manifest.Redacted = last.Patches, m.Redacted
	kept.Manifest.Repo, kept.Manifest.Branch, kept.Manifest.Base, kept.Manifest.Deleted = m.Repo, m.Branch, m.Base, m.Deleted
	res.Kept, note.Worktree, note.Away, note.Kept = true, true, away, away
	return nil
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
				res.Skipped++
				continue
			}
			files[p], res.Last.Kept = saved[p], true
			limit -= len(saved[p])
			count(name(p))
		}
	}
	add(a.Files, kept.Files, archive.FileName, maxSessionFiles)
	add(a.Memory, kept.Memory, archive.MemoryName, maxMemory)
	if m := kept.Manifest; m.Base != "" {
		a.Patches = kept.Patches
		a.Manifest.Repo, a.Manifest.Branch, a.Manifest.Base, a.Manifest.Deleted = m.Repo, m.Branch, m.Base, m.Deleted
		for p := range a.Patches {
			count(archive.PatchName(p))
		}
	}
}
