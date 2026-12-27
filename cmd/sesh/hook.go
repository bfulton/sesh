package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bfulton/sesh/internal/redact"
	"github.com/bfulton/sesh/internal/sesh"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/transcript"
)

// hookInput is the subset of a Claude Code hook event sesh uses.
type hookInput struct {
	Event          string `json:"hook_event_name"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	CommandName    string `json:"command_name"` // UserPromptExpansion: the slash command
	CommandArgs    string `json:"command_args"` // and what was typed after it
}

// cmdHook is the entry point for the plugin's Claude Code hooks:
//
//	Stop                 saves the session after each turn, detached so the
//	                     turn ends at once, and hands Claude a restored
//	                     history waiting for it
//	StopFailure          the same after a turn an API error ended,
//	Interrupt            or the user did; Claude Code ignores their output,
//	                     so a waiting history goes on waiting
//	UserPromptExpansion  runs a /sesh command and hands Claude its output
//
// Every run records what it did in ~/.sesh/hook-status.json.
func cmdHook(in io.Reader, out io.Writer) error {
	var ev hookInput
	if e := os.Getenv("SESH_HOOK_EVENT"); e != "" {
		in = strings.NewReader(e)
	}
	if err := json.NewDecoder(in).Decode(&ev); err != nil {
		return fmt.Errorf("reading hook event: %w", err)
	}
	if err := checkVault(); err != nil && ev.Event != "UserPromptExpansion" {
		return err
	}
	switch ev.Event {
	case "Stop", "SessionEnd":
		if history, ok := takePending(ev.SessionID); ok && ev.Event == "Stop" {
			if err := json.NewEncoder(out).Encode(map[string]any{"continue": false, "stopReason": history}); err != nil {
				return err
			}
		}
	case "StopFailure", "Interrupt":
	case "UserPromptExpansion":
		if ev.CommandName != skillName {
			return nil
		}
		cmd, output := hookSkill(ev)
		recordHook(ev, "/sesh "+cmd)
		shown := "sesh printed this for the user's /sesh command:\n\n" + output
		if utf8.RuneCountInString(shown) > hookContextLimit {
			shown = transcript.Trim(shown, hookContextLimit-100)
		}
		return json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptExpansion",
			"additionalContext": shown,
		}})
	default:
		return nil
	}
	// Saving can take a few seconds, so it runs detached: the turn ends at
	// once, and the save finishes even if Claude Code exits first. Saves are
	// serialized, so the last one written is the newest.
	if os.Getenv("SESH_HOOK_DETACHED") == "" {
		data, _ := json.Marshal(ev)
		if err := detach([]string{"hook"}, []string{"SESH_HOOK_DETACHED=1", "SESH_HOOK_EVENT=" + string(data)}); err == nil {
			return nil
		}
	}
	if ev.Event == "StopFailure" || ev.Event == "Interrupt" {
		time.Sleep(lastWrites)
	}
	ctx, unlock := lockSaves(context.Background())
	defer unlock()
	recordHook(ev, hookKeep(ctx, ev))
	return nil
}

// lastWrites is how long a hook gives Claude Code to write the end of a turn
// that was cut short, such as the reply up to there: with Claude Code
// 2.1.358 it came up to 0.1 s after the hook started. A turn that ends
// normally is written before its hook starts.
var lastWrites = time.Second

// hookContextLimit is the most hook context, in characters, that Claude Code
// hands the model as is. Past about 10,000 the model gets only a short
// preview and a file path: with Claude Code 2.1.296, 9,516 characters
// arrived whole and 10,516 didn't. skillHistory is how much of a restored
// session's history fits beside sesh's summary.
const (
	hookContextLimit = 9_500
	skillHistory     = 8_000
)

// skillName is the /sesh skill's command name: plugin skills are named
// plugin:skill, however they are typed.
const skillName = "sesh:sesh"

// skillScanBudget limits the time /sesh save spends scanning for secrets,
// within the 180 s Claude Code gives its hook.
const skillScanBudget = 2 * time.Minute

// skillTime is how long a /sesh command may take. Claude Code gives its hook
// 180 s, and then passes on nothing it printed. Tests lower it.
var skillTime = 170 * time.Second

// hookSkill runs the /sesh command in ev and returns its name and output,
// errors included. The command arrives as the hook's command_args, data
// rather than a shell command line, so nothing typed or pasted after /sesh
// can run as a command; and the words after the command are its argument,
// never flags.
func hookSkill(ev hookInput) (cmd, output string) {
	cmd, rest := "status", ""
	if f := strings.Fields(ev.CommandArgs); len(f) > 0 {
		cmd, rest = f[0], strings.Join(f[1:], " ")
	}
	done := make(chan string, 1)
	go func() { done <- runSkill(ev, cmd, rest) }()
	select {
	case output = <-done:
		return cmd, output
	case <-time.After(skillTime):
	}
	output = fmt.Sprintf("sesh: /sesh %s isn't done after %s, and Claude Code waits no longer", cmd, skillTime)
	if cmd == "save" {
		output += ". The plugin saves the session in the background when this turn ends; /sesh status shows how that went"
	}
	return cmd, output + "\n"
}

// runSkill returns what the /sesh command cmd prints, with the argument rest.
func runSkill(ev hookInput, cmd, rest string) string {
	if err := checkVault(); err != nil {
		return fmt.Sprintf("sesh: %v\n", err)
	}
	// An argument can mean another session or vault than these act on.
	if rest != "" && (cmd == "save" || cmd == "status" || cmd == "list") {
		msg := fmt.Sprintf("sesh: /sesh %s takes no argument %q", cmd, rest)
		if cmd == "save" {
			msg += ": it saves this session. To save another one, run sesh save -session ID in a terminal"
		}
		return msg + "\n"
	}
	var b strings.Builder
	var err error
	switch cmd {
	case "status":
		b.WriteString(statusText())
	case "list":
		err = listSessions(&b, 20, false)
	case "search":
		if rest == "" {
			err = errors.New("usage: /sesh search WORDS")
		} else {
			err = searchSessions(&b, rest, 10, false)
		}
	case "save":
		if _, statErr := os.Stat(ev.TranscriptPath); statErr != nil {
			err = errors.New("nothing to save yet: this session has no finished turns")
		} else {
			err = saveSession(&b, &b, ev.SessionID, ev.TranscriptPath, ev.Cwd, skillScanBudget)
		}
	case "restore":
		if rest == "" {
			err = errors.New("usage: /sesh restore TARGET, a share token, session id or title words")
		} else if inCloud() {
			err = hookRestore(&b, ev, rest)
		} else {
			err = restoreSession(&b, &b, rest, ev.Cwd, budget(), "")
		}
	default:
		err = fmt.Errorf("/sesh runs status, list, search WORDS, save and restore TARGET; %q isn't one of them", cmd)
	}
	if err != nil {
		fmt.Fprintln(&b, "sesh:", err)
	}
	return b.String()
}

// hookRestore restores a session into a cloud session in two steps. Hook
// context reaches the model whole only up to hookContextLimit, while a
// Stop hook's stopReason does at any size but shows nothing in the Claude
// app. So the restore turn gets the end of the history, for the model to
// say where the session stopped, and the Stop hook that ends the turn
// appends the whole history, for every turn after. A session that goes on in
// a new container has its own history already, and lacks only the work it
// hadn't committed.
func hookRestore(w io.Writer, ev hookInput, target string) error {
	res, readable, err := restoreRun(target, ev.Cwd, budget())
	if err != nil {
		return err
	}
	if res.Manifest.Session == ev.SessionID {
		fmt.Fprintln(w, "This is the session itself, so sesh didn't add its history again; "+worktreeSummary(res))
		return nil
	}
	full := res.Rendered
	if readable {
		full += libraryNote(res)
	}
	if err := putPending(ev.SessionID, full); err != nil {
		return err
	}
	fmt.Fprintln(w, restoreSummary(res))
	fmt.Fprint(w, res.RenderWithin(skillHistory))
	fmt.Fprintf(w, "\n[sesh] That is the end of the history. When this turn ends, the whole rendered history, %d KB, is added to your context.\n", (len(full)+999)/1000)
	return nil
}

// A restored history waits in ~/.sesh/pending/<session id> for the Stop
// hook that ends the restore turn. Waiting files older than a day belong to
// sessions that ended first, and are removed.
func pendingPath(sessionID string) (string, bool) {
	if sessionID == "" || strings.ContainsAny(sessionID, `/\.`) {
		return "", false
	}
	return filepath.Join(seshHome(), "pending", sessionID), true
}

func putPending(sessionID, history string) error {
	p, ok := pendingPath(sessionID)
	if !ok {
		return fmt.Errorf("no usable session id %q to restore into", sessionID)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if old, err := os.ReadDir(filepath.Dir(p)); err == nil {
		for _, e := range old {
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
				os.Remove(filepath.Join(filepath.Dir(p), e.Name()))
			}
		}
	}
	return os.WriteFile(p, []byte(history), 0o600)
}

func takePending(sessionID string) (string, bool) {
	p, ok := pendingPath(sessionID)
	if !ok {
		return "", false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	os.Remove(p)
	return string(data), true
}

// hookScanBudget limits the time a hook's save spends scanning for secrets,
// within its five minutes. Scanning a long session for the first time can
// take longer; the scan cache keeps what was scanned, so the next turn's save
// carries on, instead of starting over when the context runs out.
const hookScanBudget = 3 * time.Minute

// hookKeep saves the session after a turn, if a vault and store are set up.
func hookKeep(ctx context.Context, ev hookInput) string {
	v, err := loadVault()
	if err != nil {
		return "error: " + err.Error()
	}
	if v == nil || storeURL() == "" {
		return "not configured (no vault key or store); nothing saved"
	}
	// The next turn's save waits for this one.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	res, err := save(ctx, statePath(), sesh.SaveOptions{
		SessionID: ev.SessionID, TranscriptPath: ev.TranscriptPath, Dir: ev.Cwd,
		Vault: v, ScanBudget: hookScanBudget,
	})
	var inc *redact.Incomplete
	if errors.As(err, &inc) {
		return inc.Error()
	}
	if err != nil {
		return "error: " + err.Error()
	}
	return saveSummary(res)
}

func statusText() string {
	var b strings.Builder
	b.WriteString("sesh status\n")
	v, err := loadVault()
	switch {
	case err != nil:
		fmt.Fprintf(&b, "vault: error: %v\n", err)
	case v == nil:
		fmt.Fprintf(&b, "vault: %s, no key (run sesh init%s, or set SESH_KEY)\n", vaultName(), vaultArg())
	default:
		fmt.Fprintf(&b, "vault: %s, %s…\n", vaultName(), v.ID()[:8])
	}
	if u := storeURL(); u != "" {
		fmt.Fprintf(&b, "store: %s\n", store.Redact(u))
	} else {
		fmt.Fprintf(&b, "store: none (run sesh init%s, or set SESH_STORE)\n", vaultArg())
	}
	if keepSecrets() {
		b.WriteString("redaction: off (redact=off)\n")
	} else {
		b.WriteString("redaction: on\n")
	}
	if data, err := os.ReadFile(filepath.Join(seshHome(), "hook-status.json")); err == nil {
		fmt.Fprintf(&b, "last hook run: %s\n", strings.TrimSpace(string(data)))
	}
	var failed []string
	for id, s := range loadState(statePath()) {
		if _, err := os.Stat(s.Path); s.Failed != "" && err == nil {
			failed = append(failed, fmt.Sprintf("  %s  %s\n", id[:min(8, len(id))], s.Failed))
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		b.WriteString("sessions whose last save failed, which sesh sync saves:\n" + strings.Join(failed, ""))
	}
	return b.String()
}

// recordHook writes the latest hook run to ~/.sesh/hook-status.json, so a
// person can check that hooks run at all, e.g. in a cloud session.
func recordHook(ev hookInput, result string) {
	rec := map[string]string{
		"time":    time.Now().UTC().Format(time.RFC3339),
		"event":   ev.Event,
		"session": ev.SessionID,
		"host":    hostLabel(),
		"vault":   vaultName(),
		"result":  result,
	}
	data, _ := json.Marshal(rec)
	os.MkdirAll(seshHome(), 0o700)
	os.WriteFile(filepath.Join(seshHome(), "hook-status.json"), append(data, '\n'), 0o600)
}
