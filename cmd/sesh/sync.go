package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bfulton/sesh/internal/sesh"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/vault"
)

// syncState is what this device knows of its sessions' last saves in the
// current store, by session id, so that sync uploads only what changed.
type syncState map[string]sessionState

// sessionState describes a session's transcript when it was last saved, or
// when saving it last failed.
type sessionState struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime_ns"`
	Failed  string `json:"failed,omitempty"` // when and why the save failed

	Last *sesh.LastSave `json:"last,omitempty"` // the last save that succeeded
}

// saved reports whether s notes a save of the transcript as cur describes it.
func (s sessionState) saved(cur sessionState) bool {
	return s.Failed == "" && s.Path == cur.Path && s.Size == cur.Size && s.ModTime == cur.ModTime
}

// statePath is the file of this device's notes on its saves in the current
// store. A save works it out with the store: sesh init can change the vault's
// storage before the save ends.
func statePath() string { return filepath.Join(seshHome(), "state", storeID()+".json") }

func loadState(notes string) syncState {
	st := syncState{}
	if data, err := os.ReadFile(notes); err == nil {
		json.Unmarshal(data, &st)
	}
	return st
}

// any reports whether this device saved anything there.
func (st syncState) any() bool {
	for _, s := range st {
		if s.Last != nil {
			return true
		}
	}
	return false
}

// stamp describes a transcript as it is now.
func stamp(path string) (sessionState, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return sessionState{}, false
	}
	return sessionState{Path: path, Size: fi.Size(), ModTime: fi.ModTime().UnixNano()}, true
}

// transcriptID is the session id a transcript's file is named by.
func transcriptID(path string) string { return strings.TrimSuffix(filepath.Base(path), ".jsonl") }

// noteSave records in the file notes how the save of a transcript went. s
// describes the transcript as it was before the save read it, so that what
// was added to it meanwhile counts as a change.
func noteSave(notes string, s sessionState, res *sesh.SaveResult, saveErr error) {
	st := loadState(notes)
	if saveErr != nil {
		s.Failed = now().UTC().Format(time.RFC3339) + "  " + saveErr.Error()
		s.Last = st[transcriptID(s.Path)].Last
	} else {
		s.Last = &res.Last
	}
	st[transcriptID(s.Path)] = s
	data, err := json.MarshalIndent(st, "", " ")
	if err == nil {
		err = writePrivate(notes, data)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sesh: the next sync will save the session again:", err)
	}
}

// lockSaves waits for the other saves on this device, so that none replaces
// one it hasn't seen. It returns ctx for the save, limited to an hour since
// the next one waits for it, and the function that lets that one run.
func lockSaves(ctx context.Context) (context.Context, func()) {
	os.MkdirAll(seshHome(), 0o700)
	unlock, err := lockFile(filepath.Join(seshHome(), "save.lock"))
	if err != nil {
		unlock = func() {}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	return ctx, func() { cancel(); unlock() }
}

// localTranscripts lists every Claude Code session transcript on this
// device, one per session id. A session's transcript can briefly sit in two
// project folders while Claude Code moves it, or a nested claude can inherit
// its parent's id; the most recently modified file stands for the session.
func localTranscripts() ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(claudeHome(), ".claude", "projects", "*", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	newest := map[string]string{}
	mtime := map[string]int64{}
	for _, p := range paths {
		s, ok := stamp(p)
		if !ok {
			continue
		}
		id := transcriptID(p)
		if cur, seen := newest[id]; !seen || s.ModTime > mtime[cur] {
			newest[id] = p
		}
		mtime[p] = s.ModTime
	}
	out := make([]string, 0, len(newest))
	for _, p := range newest {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func cmdSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	quiet := fs.Bool("q", false, "print only errors")
	fs.Parse(args)
	if err := noArgs(fs); err != nil {
		return err
	}
	n, err := syncOnce(context.Background(), *quiet, true)
	if err == nil && !*quiet {
		fmt.Printf("sesh: %d sessions saved\n", n)
	}
	return err
}

// syncOnce saves every local session whose transcript changed since this
// device saved it and, with check, those that the storage no longer has. Only
// the conversation is saved: a session's working copy belongs to the moment
// it ran, so it is captured by the plugin's hook while the session is live,
// and stays as it was in what sync saves.
func syncOnce(ctx context.Context, quiet, check bool) (int, error) {
	v, err := requireVault()
	if err != nil {
		return 0, err
	}
	notes := statePath()
	st, err := openStore(ctx)
	if err != nil {
		return 0, err
	}
	paths, err := localTranscripts()
	if err != nil {
		return 0, err
	}
	state := loadState(notes)
	// Emptied storage, or a disk that was away, lacks what the notes say it
	// has. It's listed after they are read, so that a save made in between
	// doesn't look lost. If it can't be listed, the notes decide.
	var there []string
	var listErr error
	if check {
		there, listErr = st.List(ctx, v.CatalogPrefix())
	}
	listed := check && listErr == nil
	saved := 0
	var failures []string
	for _, p := range paths {
		id := transcriptID(p)
		cur, ok := stamp(p)
		noted := state[id].saved(cur)
		lost := noted && listed && !slices.Contains(there, v.EntryName(id))
		if !ok || cur.Size == 0 || noted && !lost {
			continue
		}
		res, err := syncSession(ctx, st, notes, v, p, lost)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		if res == nil {
			continue
		}
		saved++
		if !quiet {
			fmt.Printf("saved %s  %s\n", id[:min(8, len(id))], res.Entry.Title)
		}
	}
	if len(failures) > 0 {
		return saved, fmt.Errorf("%d sessions failed:\n  %s", len(failures), strings.Join(failures, "\n  "))
	}
	if listErr != nil {
		return saved, fmt.Errorf("can't tell whether the storage still has every session: %w", listErr)
	}
	return saved, nil
}

// syncSession saves the conversation of the session in path, unless the
// plugin's hook saved it while this waited its turn. A lost one isn't in the
// storage, whatever the notes say.
func syncSession(ctx context.Context, st store.Store, notes string, v *vault.Vault, path string, lost bool) (*sesh.SaveResult, error) {
	ctx, unlock := lockSaves(ctx)
	defer unlock()
	id := transcriptID(path)
	cur, ok := stamp(path)
	if !ok || !lost && loadState(notes)[id].saved(cur) {
		return nil, nil
	}
	return save(ctx, notes, sesh.SaveOptions{Store: st, SessionID: id, TranscriptPath: path, SkipWorktree: true, Vault: v})
}

func cmdWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	every := fs.Duration("every", time.Minute, "how often to look for changed sessions")
	fs.Parse(args)
	if err := noArgs(fs); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "sesh: saving changed sessions every %s\n", *every)
	watch(context.Background(), *every)
	return nil
}

// watch syncs until ctx is done. Only its first pass looks for sessions that
// the storage lost.
func watch(ctx context.Context, every time.Duration) {
	for first := true; ctx.Err() == nil; first = false {
		if n, err := syncOnce(ctx, true, first); err != nil {
			fmt.Fprintln(os.Stderr, "sesh:", err)
		} else if n > 0 {
			fmt.Fprintf(os.Stderr, "sesh: %s saved %d sessions\n", time.Now().Format("15:04:05"), n)
		}
		time.Sleep(every)
	}
}
