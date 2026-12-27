package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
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

func statePath() string { return filepath.Join(vaultDir(), "state", storeID()+".json") }

func loadState() syncState {
	st := syncState{}
	if data, err := os.ReadFile(statePath()); err == nil {
		json.Unmarshal(data, &st)
	}
	return st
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

// noteSave records how the save of a transcript went. s describes the
// transcript as it was before the save read it, so that what was added to
// it meanwhile counts as a change.
func noteSave(s sessionState, res *sesh.SaveResult, saveErr error) {
	st := loadState()
	if saveErr != nil {
		s.Failed = now().UTC().Format(time.RFC3339) + "  " + saveErr.Error()
		s.Last = st[transcriptID(s.Path)].Last
	} else {
		s.Last = &res.Last
	}
	st[transcriptID(s.Path)] = s
	data, err := json.MarshalIndent(st, "", " ")
	if err == nil {
		err = writePrivate(statePath(), data)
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
	n, err := syncOnce(context.Background(), *quiet)
	if err == nil && !*quiet {
		fmt.Printf("sesh: %d sessions saved\n", n)
	}
	return err
}

// syncOnce saves every local session whose transcript changed. Only the
// conversation is saved: a session's working copy belongs to the moment it
// ran, so it is captured by the plugin's hook while the session is live, and
// stays as it was in what sync saves.
func syncOnce(ctx context.Context, quiet bool) (int, error) {
	v, err := requireVault()
	if err != nil {
		return 0, err
	}
	st, err := openStore(ctx)
	if err != nil {
		return 0, err
	}
	paths, err := localTranscripts()
	if err != nil {
		return 0, err
	}
	state := loadState()
	saved := 0
	var failures []string
	for _, p := range paths {
		id := transcriptID(p)
		if cur, ok := stamp(p); !ok || cur.Size == 0 || state[id].saved(cur) {
			continue
		}
		res, err := syncSession(ctx, st, v, p)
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
	return saved, nil
}

// syncSession saves the conversation of the session in path, unless the
// plugin's hook saved it while this waited its turn.
func syncSession(ctx context.Context, st store.Store, v *vault.Vault, path string) (*sesh.SaveResult, error) {
	ctx, unlock := lockSaves(ctx)
	defer unlock()
	id := transcriptID(path)
	cur, ok := stamp(path)
	if !ok || loadState()[id].saved(cur) {
		return nil, nil
	}
	return save(ctx, sesh.SaveOptions{Store: st, SessionID: id, TranscriptPath: path, SkipWorktree: true, Vault: v})
}

func cmdWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	every := fs.Duration("every", time.Minute, "how often to look for changed sessions")
	fs.Parse(args)
	if err := noArgs(fs); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "sesh: saving changed sessions every %s\n", *every)
	for {
		if n, err := syncOnce(context.Background(), true); err != nil {
			fmt.Fprintln(os.Stderr, "sesh:", err)
		} else if n > 0 {
			fmt.Fprintf(os.Stderr, "sesh: %s saved %d sessions\n", time.Now().Format("15:04:05"), n)
		}
		time.Sleep(*every)
	}
}
