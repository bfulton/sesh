package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bfulton/sesh/internal/archive"
	"github.com/bfulton/sesh/internal/library"
	"github.com/bfulton/sesh/internal/sesh"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
	"github.com/bfulton/sesh/internal/transcript"
	"github.com/bfulton/sesh/internal/vault"
)

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	storeFlag := fs.String("store", "", "storage URL: file:///path, s3://bucket/prefix or https://sesh-server")
	awsFlag := fs.String("aws", "", "set up S3 storage in BUCKET[/PREFIX], with your AWS credentials")
	regionFlag := fs.String("region", "", "with -aws, the region of a new bucket")
	keyFlag := fs.String("key", "", "use this existing vault key (from another device)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: sesh init [-store URL | -aws BUCKET[/PREFIX] [-region REGION]] [-key KEY] [VAULT]")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	// The vault name may come before the flags or after them.
	if fs.NArg() > 0 {
		name := fs.Arg(0)
		fs.Parse(fs.Args()[1:])
		if fs.NArg() > 0 {
			return fmt.Errorf("init takes one vault name, not %q too", fs.Arg(0))
		}
		if err := checkVaultName(name); err != nil {
			return err
		}
		vaultOverride = name
		defer func() { vaultOverride = "" }()
	}
	if *storeFlag != "" && *awsFlag != "" {
		return errors.New("use -store or -aws, not both")
	}
	if *regionFlag != "" && *awsFlag == "" {
		return errors.New("-region goes with -aws")
	}
	if inCloud() {
		return errors.New("a cloud session's files don't outlast it, so a vault set up here would be lost. " +
			"Run sesh init on your own device, then run sesh env there and set its variables in the cloud environment's settings")
	}

	ctx := context.Background()
	v, err := loadVault()
	if err != nil {
		return err
	}
	kept, err := fileKey()
	if err != nil {
		return err
	}
	switch {
	case *keyFlag != "":
		k, err := token.Parse(*keyFlag)
		if err != nil {
			return fmt.Errorf("-key: %w", err)
		}
		if v != nil && v.Key != k {
			if os.Getenv("SESH_KEY") != "" {
				return errors.New("SESH_KEY is set to a different vault key; unset it first")
			}
			msg := fmt.Sprintf("%s holds a different vault key: move the folder %s away first, and keep it, since only its key reads what that vault saved",
				keyPath(), vaultDir())
			if *awsFlag == "" { // with it, the name is part of the place
				msg += "; or give this vault another name"
			}
			return errors.New(msg)
		}
		v = &vault.Vault{Key: k}
	case v == nil:
		k, err := token.New()
		if err != nil {
			return err
		}
		v = &vault.Vault{Key: k}
	}

	cfg := readConfig()
	before := cfg["store"]
	others := false // whether another vault is in the same place
	var target awsTarget
	switch {
	case *awsFlag != "":
		if target, err = parseAWSTarget(*awsFlag, vaultName(), before); err != nil {
			return err
		}
		// AWS shows an access key once, and allows a user two, so one that can't
		// be kept here isn't made.
		if err := tryVaultDir(); err != nil {
			return fmt.Errorf("can't write the vault's settings: %w", err)
		}
		// What an earlier run set up here, and couldn't check.
		if left := readSettings(newConfigPath()); left["store"] == target.storeURL() {
			left["redact"] = cfg["redact"]
			cfg = left
		}
		if err := setupAWS(ctx, cfg, target, *regionFlag, v.ID()); err != nil {
			return err
		}
	case *storeFlag != "":
		if others, err = setStore(ctx, cfg, *storeFlag, v); err != nil {
			return err
		}
	case before == "":
		cfg["store"] = store.FileURL(filepath.Join(vaultDir(), "store"))
	}

	// Written only now, so that a refused init leaves nothing behind.
	if err := os.MkdirAll(vaultDir(), 0o700); err != nil {
		return err
	}
	os.Chmod(vaultDir(), 0o700) // a folder made by hand may be open to others
	if kept == nil {
		if err := writePrivate(keyPath(), []byte(v.Key.String()+"\n")); err != nil {
			return err
		}
		kept = &v.Key
	}
	if *awsFlag == "" {
		if err := writeConfig(cfg); err != nil {
			return err
		}
	} else {
		if err := writeSettings(newConfigPath(), cfg); err != nil {
			return err
		}
		if err := checkS3(ctx, cfg, target, v); err != nil {
			if before != "" && before != target.storeURL() {
				err = fmt.Errorf("%w\nThe vault still uses %s", err, store.Redact(before))
			}
			return err
		}
		if err := os.Rename(newConfigPath(), configPath()); err != nil {
			return err
		}
		fmt.Printf("IAM user %s can read and write %s, and nothing else.\n", target.userName(), target.storeURL())
	}

	where := keyPath()
	if *kept != v.Key {
		where = "SESH_KEY"
		fmt.Printf("Note: SESH_KEY is set, and overrides the key in %s.\n", keyPath())
	}
	for _, k := range configKeys {
		if s3Setting(k.key) && !strings.HasPrefix(cfg["store"], "s3:") {
			continue
		}
		if val := os.Getenv(k.env); val != "" && val != cfg[k.key] {
			fmt.Printf("Note: %s is set, and overrides the vault's %s.\n", k.env, k.key)
		}
	}
	fmt.Printf("Vault %q set up.\nStorage: %s\n", vaultName(), store.Redact(cfg["store"]))
	if inClaude() {
		fmt.Printf("The vault key is in %s. It isn't printed here: this session's transcript would keep it.\n", where)
	} else {
		fmt.Printf("Vault key:\n%s\n\nKeep it safe: it is the only way to read your sessions. Anyone with it can.\n", v.Key)
	}
	if others {
		fmt.Printf("\nNote: this storage holds another vault too, and neither shows the other's sessions. If it is yours, from\n"+
			"another device, use it here instead: move the folder %s away, and copy that device's in its place.\n", vaultDir())
	}
	fmt.Print(nextSteps(before, cfg["store"]))
	return nil
}

// tryVaultDir makes sure that the vault's folder can take its key and
// settings, and leaves nothing behind.
func tryVaultDir() error {
	if _, err := os.Lstat(vaultDir()); errors.Is(err, os.ErrNotExist) {
		defer os.Remove(vaultDir())
	}
	p := filepath.Join(vaultDir(), "try")
	defer os.Remove(p)
	return writePrivate(p, make([]byte, 8<<10))
}

// setStore makes url cfg's store, with the S3 settings of the SESH_
// variables, so that they needn't be set for every command, and without those
// of the store before it. It tries the store, and refuses one that doesn't
// work. It reports whether it holds only other vaults than v.
func setStore(ctx context.Context, cfg map[string]string, url string, v *vault.Vault) (others bool, err error) {
	if !strings.HasPrefix(url, "file:") {
		url = strings.TrimRight(url, "/") // the same place, by one name
	}
	moved := cfg["store"] != "" && cfg["store"] != url
	if os.Getenv("SESH_AWS_ACCESS_KEY_ID") != "" {
		delete(cfg, "aws_session_token") // it goes with the access key it came with
	}
	for _, k := range configKeys {
		if !s3Setting(k.key) {
			continue
		}
		if moved {
			delete(cfg, k.key)
		}
		if val := os.Getenv(k.env); val != "" && strings.HasPrefix(url, "s3:") {
			cfg[k.key] = val
		}
	}
	cfg["store"] = url
	ctx, cancel := context.WithTimeout(ctx, tryFor)
	defer cancel()
	st, err := openStoreOf(ctx, func(key string) string { return cfg[key] })
	if err != nil {
		return false, err
	}
	if others, err = tryStore(ctx, st, v); err != nil {
		return false, fmt.Errorf("can't use %s: %w", store.Redact(url), err)
	}
	return others, nil
}

// setupMark is the prefix of the empty objects that sesh init writes to try a
// vault's storage, each named by the id of the vault. They also show that a
// place is taken before the vault there has any session, and to a sesh server
// whose vault it is.
const setupMark = "v1/check/"

// tryFor is how long sesh init -store waits for a store. Tests lower it.
var tryFor = 30 * time.Second

// tryStore does in a store what saving and reading v's sessions takes. It
// reports whether only other vaults were set up there.
func tryStore(ctx context.Context, st store.Store, v *vault.Vault) (others bool, err error) {
	var marks []string
	if r, ok := st.(*store.Remote); ok { // doesn't tell of other vaults
		r.Token = v.ServerToken()
	} else if marks, err = st.List(ctx, setupMark); err != nil {
		return false, err
	}
	mark := setupMark + v.ID()
	if err := st.Put(ctx, mark, nil); err != nil {
		return false, err
	}
	_, err = st.Get(ctx, mark)
	return len(marks) > 0 && !slices.Contains(marks, mark), err
}

// nextSteps says how to go on once the vault is set up. before is the store
// it had until now, if any.
func nextSteps(before, storage string) string {
	var b strings.Builder
	b.WriteString("\n")
	if vaultArg() != "" {
		fmt.Fprintf(&b, "To use this vault:      set SESH_VAULT=%s\n", vaultName())
	}
	if before != "" && before != storage {
		fmt.Fprintf(&b, "Sessions saved so far:  they stay in %s;\n"+
			"                        sesh sync saves every session on this device to the new storage\n", store.Redact(before))
	}
	if strings.HasPrefix(storage, "file:") {
		fmt.Fprintf(&b, `This storage is a folder, which cloud sessions can't reach, nor other devices
unless they share it. For storage they can reach, run sesh init -aws BUCKET%s,
or sesh init -store URL%s with an s3:// or https:// URL.
`, vaultArg(), vaultArg())
	} else {
		fmt.Fprintf(&b, "On another device:      copy the folder %s to the same place. If that has a\n"+
			"                        vault of its own, move it away first: only its key reads what it saved\n"+
			"In Claude Code cloud:   run sesh env%s in your own terminal, and set its variables in\n"+
			"                        your environment's settings\n", vaultDir(), vaultArg())
	}
	return b.String()
}

// forVault returns the subcommand name, which runs f on the vault its only
// argument names, else on the current one.
func forVault(name string, f func() error) func([]string) error {
	return func(args []string) error {
		fs := flag.NewFlagSet(name, flag.ExitOnError)
		fs.Usage = func() { fmt.Fprintf(fs.Output(), "usage: sesh %s [VAULT]\n", name) }
		fs.Parse(args)
		if fs.NArg() > 1 {
			return fmt.Errorf("%s takes one vault name, not %q too", name, fs.Arg(1))
		}
		if fs.NArg() == 1 {
			if err := checkVaultName(fs.Arg(0)); err != nil {
				return err
			}
			vaultOverride = fs.Arg(0)
			defer func() { vaultOverride = "" }()
		}
		return f()
	}
}

// noArgs refuses arguments that a command would otherwise ignore, such as
// the name of a vault.
func noArgs(fs *flag.FlagSet) error {
	if fs.NArg() > 0 {
		return fmt.Errorf("%s takes no argument %q; the vault is SESH_VAULT, else %q", fs.Name(), fs.Arg(0), defaultVault)
	}
	return nil
}

// cmdEnv prints the variables that set up a cloud environment with this
// device's vault.
func cmdEnv() error {
	if inClaude() {
		return fmt.Errorf("not printing the vault key and credentials inside a Claude Code session: its transcript would keep them. Run sesh env%s in your own terminal", vaultArg())
	}
	v, err := requireVault()
	if err != nil {
		return err
	}
	if storeURL() == "" {
		return errNoStore()
	}
	if strings.HasPrefix(storeURL(), "file:") {
		return fmt.Errorf("the storage %s is a folder, out of a cloud session's reach: run sesh init -aws BUCKET%s, or sesh init -store URL%s with an s3:// or https:// URL", storeURL(), vaultArg(), vaultArg())
	}
	if vaultName() != defaultVault {
		fmt.Printf("SESH_VAULT=%s\n", vaultName())
	}
	fmt.Printf("SESH_KEY=%s\n", v.Key)
	for _, k := range configKeys {
		if val := setting(k.key); val != "" {
			fmt.Printf("%s=%s\n", k.env, dotenv(val))
		}
	}
	return nil
}

// plainValue matches a value that means the same in a .env file and a shell
// without quotes.
var plainValue = regexp.MustCompile(`^[A-Za-z0-9_./:+=@%,-]*$`)

// dotenv quotes a value for a .env file if it needs that: without quotes, a
// # starts a comment.
func dotenv(v string) string {
	switch {
	case plainValue.MatchString(v):
		return v
	case strings.Contains(v, "'"):
		return `"` + v + `"`
	}
	return "'" + v + "'"
}

func cmdKey() error {
	if inClaude() {
		return fmt.Errorf("not printing the vault key inside a Claude Code session: its transcript would keep it. Run sesh key%s in your own terminal", vaultArg())
	}
	v, err := requireVault()
	if err != nil {
		return err
	}
	fmt.Println(v.Key)
	return nil
}

func cmdStatus() error {
	fmt.Print(statusText())
	return nil
}

func cmdSave(args []string) error {
	fs := flag.NewFlagSet("save", flag.ExitOnError)
	tpath := fs.String("transcript", "", "transcript file (default: this Claude Code session's)")
	sid := fs.String("session", "", "session id (default: the transcript's, or this Claude Code session's)")
	dir := fs.String("dir", "", "working directory to capture (default: the current one, for the current session; one you name keeps the working copy of its last save)")
	fs.Parse(args)
	if err := noArgs(fs); err != nil {
		return err
	}
	current := os.Getenv("CLAUDE_CODE_SESSION_ID")
	if *dir == "" && *tpath == "" && (*sid == "" || *sid == current) {
		*dir = "."
	}
	if *tpath == "" {
		if *sid == "" {
			*sid = current
		}
		if *sid == "" {
			return errors.New("no session: pass -transcript, or run inside Claude Code")
		}
		p, err := transcript.Find(claudeHome(), *sid)
		if err != nil {
			return err
		}
		*tpath = p
	}
	if *sid == "" {
		*sid = strings.TrimSuffix(filepath.Base(*tpath), ".jsonl")
	}
	return saveSession(os.Stdout, os.Stderr, *sid, *tpath, *dir, 0)
}

// saveSession saves a session, writing a summary to ew and its share token
// to w. Without a dir it keeps the working copy of the session's last save. A
// scanBudget above zero limits the time spent scanning for secrets.
func saveSession(w, ew io.Writer, sid, tpath, dir string, scanBudget time.Duration) error {
	v, err := loadVault()
	if err != nil {
		return err
	}
	ctx, unlock := lockSaves(context.Background())
	defer unlock()
	res, err := save(ctx, statePath(), sesh.SaveOptions{
		SessionID: sid, TranscriptPath: tpath, Dir: dir, SkipWorktree: dir == "",
		Vault: v, TokenDir: tokenDir(), ScanBudget: scanBudget,
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(ew, saveSummary(res))
	fmt.Fprintln(w, res.Token)
	return nil
}

// save saves the session o describes with this device's settings, in o's
// store or else the configured one, and notes how it went in that store's
// file notes, for sync and sesh status.
func save(ctx context.Context, notes string, o sesh.SaveOptions) (*sesh.SaveResult, error) {
	before, found := stamp(o.TranscriptPath)
	var res *sesh.SaveResult
	var err error
	if o.Store == nil {
		o.Store, err = openStore(ctx)
	}
	if err == nil {
		o.Host, o.KeepSecrets, o.ScanCache = hostLabel(), keepSecrets(), scanCache(o.SessionID)
		o.Last = loadState(notes)[transcriptID(o.TranscriptPath)].Last
		res, err = sesh.Save(ctx, o)
	}
	if found {
		noteSave(notes, before, res, err)
	}
	return res, err
}

// nearToken matches a word about as long as a share token.
var nearToken = regexp.MustCompile(`^[0-9a-z]{22,30}$`)

// resolveToken turns a restore argument into a share token: a token itself,
// or a session id prefix or title words looked up in the vault's catalog.
func resolveToken(ctx context.Context, st store.Store, arg string) (token.Token, error) {
	// A copied token can have the sentence's punctuation around it.
	word := strings.TrimFunc(arg, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	t, err := token.Parse(word)
	if err == nil {
		return t, nil
	}
	// The catalog has no word like it, and asking for it would give the
	// vault's token to the server of the one who shared this.
	if nearToken.MatchString(word) && strings.ContainsAny(word, "0123456789") {
		return token.Token{}, fmt.Errorf("that looks like a share token with a mistake in it: %w", err)
	}
	v, err := loadVault()
	if err != nil {
		return token.Token{}, err
	}
	if v == nil {
		return token.Token{}, fmt.Errorf("%q is not a share token, and there is no vault to look it up in", arg)
	}
	entries, _, err := v.List(ctx, st)
	if err != nil {
		return token.Token{}, err
	}
	found := vault.Find(entries, arg)
	switch len(found) {
	case 0:
		return token.Token{}, fmt.Errorf("no saved session matches %q", arg)
	case 1:
		return token.Parse(found[0].Token)
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "%d sessions match %q:", len(found), arg)
		for i, e := range found {
			if i == 8 {
				fmt.Fprintf(&b, "\n  …")
				break
			}
			fmt.Fprintf(&b, "\n  %s  %s", vault.Handle(entries, e), e.Title)
		}
		return token.Token{}, errors.New(b.String())
	}
}

func cmdRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	dir := fs.String("dir", ".", "working directory to restore into")
	size := fs.Int("budget", budget(), "maximum size of the rendered history in bytes")
	out := fs.String("o", "", "also write the rendered history to this file")
	fs.Parse(args)
	if fs.NArg() == 0 {
		usage()
	}
	return restoreSession(os.Stdout, os.Stderr, strings.Join(fs.Args(), " "), *dir, *size, *out)
}

// restoreSession restores the session target names into dir, writing a
// summary to ew and to w what continues it: in a cloud session the rendered
// history, elsewhere the claude --resume command. With out, it also writes
// the rendered history to that file.
func restoreSession(w, ew io.Writer, target, dir string, size int, out string) error {
	res, readable, err := restoreRun(target, dir, size)
	if err != nil {
		return err
	}
	fmt.Fprintln(ew, restoreSummary(res))
	if out != "" {
		if err := os.WriteFile(out, []byte(res.Rendered), 0o600); err != nil {
			return err
		}
	}
	if inCloud() {
		fmt.Fprint(w, res.Rendered)
		if readable {
			fmt.Fprint(w, libraryNote(res))
		}
		return nil
	}
	if res.NativeSession == "" {
		return fmt.Errorf("could not write a native session: %s", res.NativeErr)
	}
	fmt.Fprintf(w, "claude --resume %s\n", res.NativeSession)
	return nil
}

// restoreRun restores the session target names into dir, rendering its
// history within size bytes. It reports whether sesh's search tools can read
// the whole session.
func restoreRun(target, dir string, size int) (*sesh.RestoreResult, bool, error) {
	ctx := context.Background()
	st, err := openStore(ctx)
	if err != nil {
		return nil, false, err
	}
	tok, err := resolveToken(ctx, st, target)
	if err != nil {
		return nil, false, err
	}
	// Locally the history becomes a native session that claude --resume
	// continues with its real turns. A cloud session's transcript lives on
	// the provider's servers, where a native session file would never be
	// read, so there the history goes to the model instead.
	res, err := sesh.Restore(ctx, sesh.RestoreOptions{
		Store: st, Token: tok, Dir: dir, Budget: size, Native: !inCloud(), Home: claudeHome(),
	})
	if err != nil {
		return nil, false, err
	}
	return res, remember(tok, res), nil
}

// libraryNote tells the model where to read what a rendered history left out.
func libraryNote(res *sesh.RestoreResult) string {
	return fmt.Sprintf("\n[sesh] The whole session is in sesh's library as session %s: "+
		"search_messages and read_messages can read what was trimmed or left out above.\n", res.Manifest.Session)
}

// remember adds a restored session to this device's library, so sesh's
// search tools can read what its rendered history trimmed or left out. It
// reports whether they can.
func remember(tok token.Token, res *sesh.RestoreResult) bool {
	v, err := loadVault()
	if err != nil || v == nil {
		return false
	}
	if library.Remember(cacheDir(), v, tok, res.Archive) != nil {
		return false
	}
	// SESH_STORE can name someone else's storage, for this command alone. The
	// session joins the library of the vault's own storage too.
	cfg := readConfig()
	own := cacheDirOf(func(key string) string { return cfg[key] })
	return cfg["store"] == "" || own == cacheDir() || library.Remember(own, v, tok, res.Archive) == nil
}

func saveSummary(r *sesh.SaveResult) string {
	s := fmt.Sprintf("sesh saved %d messages", r.Turns)
	files := fmt.Sprintf("%d changed and %d deleted files on %s", len(r.Manifest.Patches), len(r.Manifest.Deleted), shortID(r.Manifest.Base))
	switch {
	case r.Kept:
		s += "; working copy not saved (" + r.Worktree + "), so the one saved before stays: " + files
	case r.Worktree != "":
		s += "; working copy not saved (" + r.Worktree + ")"
	default:
		s += ", " + files
		if !r.Pushed {
			s += " (base commit not pushed; restore needs it on the target)"
		}
	}
	if len(r.Manifest.LeftOut) > 0 {
		s += "; " + leftOut(r.Manifest.LeftOut)
	}
	if len(r.Skipped) > 0 {
		s += fmt.Sprintf("; %d large tool outputs left out", len(r.Skipped))
	}
	switch r.Redacted {
	case 0:
	case 1:
		s += "; 1 secret replaced by a placeholder"
	default:
		s += fmt.Sprintf("; %d secrets replaced by placeholders", r.Redacted)
	}
	return s + "."
}

func restoreSummary(r *sesh.RestoreResult) string {
	s := fmt.Sprintf("sesh restored %d messages from session %s (saved %s), %d bytes of history; %s",
		r.Turns, r.Manifest.Session, r.Manifest.SavedAt.Format(time.RFC3339), len(r.Rendered), worktreeSummary(r))
	if r.NativeSession != "" {
		s += "\nFor the real turns, start a new session here with: claude --resume " + r.NativeSession
		if n := r.Resumable; n.Compactions > 0 {
			s += fmt.Sprintf("\nIt was compacted, so Claude Code resumes it from the last compaction: %d of its %d prompts, "+
				"with a summary of the rest. sesh show %s prints the whole conversation.", n.Loaded, n.Prompts, shortID(r.Manifest.Session))
		}
	}
	return s
}

func worktreeSummary(r *sesh.RestoreResult) string {
	if r.Branch == "" {
		return "working copy not restored: " + r.Worktree + "."
	}
	s := fmt.Sprintf("working copy restored on branch %s (%d changed, %d deleted files).",
		r.Branch, len(r.Manifest.Patches), len(r.Manifest.Deleted))
	if len(r.Manifest.LeftOut) > 0 {
		s += "\nThe save doesn't have all of it: " + leftOut(r.Manifest.LeftOut) + "."
	}
	var redacted []string
	for _, p := range r.Manifest.Patches {
		if r.Manifest.Redacted[archive.PatchName(p)] > 0 {
			redacted = append(redacted, p)
		}
	}
	if len(redacted) > 0 {
		s += "\nSecrets in these files were replaced by placeholders when the session was saved: " + strings.Join(redacted, ", ")
	}
	return s
}

// leftOut names what of a working copy isn't in its save.
func leftOut(names []string) string {
	s := "left out, as too large or a repository of its own: "
	if more := len(names) - 5; more > 0 {
		return s + strings.Join(names[:5], ", ") + fmt.Sprintf(" and %d more", more)
	}
	return s + strings.Join(names, ", ")
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
