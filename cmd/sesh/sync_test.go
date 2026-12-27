package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bfulton/sesh/internal/server"
	"github.com/bfulton/sesh/internal/sesh"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
)

// syncHome sets up a home with a vault and a store, and returns the home and
// a function that writes a session's transcript.
func syncHome(t *testing.T) (home string, write func(id, text string) (path string)) {
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SESH_HOME", filepath.Join(home, ".sesh"))
	key, _ := token.New()
	t.Setenv("SESH_KEY", key.String())
	t.Setenv("SESH_STORE", "file://"+filepath.Join(home, "store"))
	claudeEnv(t, false, false)
	return home, func(id, text string) string {
		p := filepath.Join(home, ".claude", "projects", "-repo", id+".jsonl")
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, []byte(fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%q}}`+"\n", text)), 0o600)
		return p
	}
}

// When one session id has transcripts in two project folders, sync takes
// the most recently modified: the session's current home.
func TestLocalTranscriptsOnePerSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	put := func(folder, id string, age time.Duration) string {
		p := filepath.Join(home, ".claude", "projects", folder, id+".jsonl")
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, []byte("{}\n"), 0o600)
		ts := time.Now().Add(-age)
		os.Chtimes(p, ts, ts)
		return p
	}
	put("-repo", "moved", time.Hour)
	moved := put("-repo-worktree", "moved", time.Minute)
	other := put("-repo", "other", time.Hour)
	got, err := localTranscripts()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{moved, other} // sorted: "-repo-worktree/" < "-repo/"
	if !reflect.DeepEqual(got, want) {
		t.Errorf("localTranscripts = %v, want %v", got, want)
	}
}

// mustSync runs sesh sync, which must save as many sessions as want.
func mustSync(t *testing.T, want int) {
	t.Helper()
	if out, _, err := runCmd(t, "sync"); err != nil || !strings.HasSuffix(out, fmt.Sprintf("sesh: %d sessions saved\n", want)) {
		t.Errorf("sync: %q, %v; want %d saved", out, err, want)
	}
}

// What was saved to one store isn't in another: sync saves every session
// there, and lists show only what a store has.
func TestSyncToAnotherStore(t *testing.T) {
	home, write := syncHome(t)
	write("aaaaaaaa-1", "First question")
	mustSync(t, 1)
	mustSync(t, 0)
	if out, _, err := runCmd(t, "list"); err != nil || !strings.Contains(out, "First question") {
		t.Fatalf("list: %q, %v", out, err)
	}
	first := os.Getenv("SESH_STORE")
	t.Setenv("SESH_STORE", "file://"+filepath.Join(home, "other"))
	if out, _, err := runCmd(t, "list"); err != nil || strings.Contains(out, "First question") {
		t.Errorf("list of an empty store: %q, %v", out, err)
	}
	mustSync(t, 1)
	if out, _, err := runCmd(t, "list"); err != nil || !strings.Contains(out, "First question") {
		t.Errorf("list after sync: %q, %v", out, err)
	}
	// Going back uploads nothing again.
	t.Setenv("SESH_STORE", first)
	mustSync(t, 0)
	// Another key makes another vault, also in the same store.
	key, _ := token.New()
	t.Setenv("SESH_KEY", key.String())
	mustSync(t, 1)
}

// What goes to the storage a sync began with isn't noted as saved in the one
// that sesh init gives the vault meanwhile.
func TestStorageChangedDuringSync(t *testing.T) {
	home, write := syncHome(t)
	write("aaaaaaaa-1", "First question")
	write("bbbbbbbb-2", "Second question")
	objects, err := server.New(filepath.Join(home, "server"))
	if err != nil {
		t.Fatal(err)
	}
	second := os.Getenv("SESH_STORE")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			os.Setenv("SESH_STORE", second)
		}
		objects.ServeHTTP(w, r)
	}))
	defer srv.Close()
	t.Setenv("SESH_STORE", srv.URL)
	mustSync(t, 2)
	if storeURL() != second {
		t.Fatal("the storage didn't change")
	}
	mustSync(t, 2)
	mustSync(t, 0)
}

// sync sends again what the storage lost since. Storage that is gone as a
// whole is most likely a disk that isn't mounted: nothing goes there.
func TestSyncAfterStorageLostSessions(t *testing.T) {
	home, write := syncHome(t)
	tp := write("aaaaaaaa-1", "First question")
	root := filepath.Join(home, "store")
	mustSync(t, 1)
	os.RemoveAll(filepath.Join(root, "v1", "c"))
	if n, err := syncOnce(t.Context(), true, false); n != 0 || err != nil {
		t.Errorf("without a check of the storage: %d saved, %v", n, err)
	}
	mustSync(t, 1)
	mustSync(t, 0)
	catalog := filepath.Join(root, "v1", "c")
	os.Rename(catalog, catalog+"-away")
	os.WriteFile(catalog, nil, 0o600)
	if n, err := syncOnce(t.Context(), true, true); n != 0 || err == nil || !strings.Contains(err.Error(), "whether the storage still has every session") {
		t.Errorf("with a storage that can't be listed: %d saved, %v", n, err)
	}
	if n, err := syncOnce(t.Context(), true, false); n != 0 || err != nil {
		t.Errorf("listed the storage without need: %d saved, %v", n, err)
	}
	os.Remove(catalog)
	os.Rename(catalog+"-away", catalog)

	os.Rename(root, root+"-away")
	for _, mountPoint := range []bool{false, true} {
		if mountPoint {
			os.Mkdir(root, 0o700)
		}
		for _, args := range [][]string{{"sync"}, {"list"}, {"save", "-transcript", tp}} {
			if _, _, err := runCmd(t, args...); err == nil || !strings.Contains(err.Error(), "If its disk isn't mounted, mount it") {
				t.Errorf("sesh %s without the storage: %v", args[0], err)
			}
		}
		if left, _ := os.ReadDir(root); len(left) > 0 {
			t.Errorf("saved where the storage was: %v", left)
		}
	}
	mustInit(t, "-store", store.FileURL(root)) // to start again there, as the message says
	mustSync(t, 1)
}

// The storage in the vault's own folder can't be on a disk that is away,
// unless it is a link. One that is gone was deleted, to start again.
func TestSyncAfterDeletingDefaultStore(t *testing.T) {
	home, write := syncHome(t)
	write("aaaaaaaa-1", "First question")
	t.Setenv("SESH_STORE", "")
	mustInit(t)
	mustSync(t, 1)
	root, disk := filepath.Join(vaultDir(), "store"), filepath.Join(home, "disk")
	os.RemoveAll(root)
	mustSync(t, 1)

	os.Rename(root, disk)
	if err := os.Symlink(disk, root); err != nil {
		t.Skip(err)
	}
	mustSync(t, 0)
	os.RemoveAll(disk)
	if _, _, err := runCmd(t, "sync"); err == nil || !strings.Contains(err.Error(), "If its disk isn't mounted, mount it") {
		t.Errorf("sync to a disk that is away: %v", err)
	}
}

// The vault's folder is copied to other computers. What one noted of its saves
// isn't in it, or another would take those for its own.
func TestSyncWithACopiedVault(t *testing.T) {
	home, write := syncHome(t)
	t.Setenv("SESH_KEY", "")
	t.Setenv("SESH_STORE", "")
	mustInit(t, "-store", store.FileURL(filepath.Join(home, "store")))
	write("aaaaaaaa-1", "First question")
	mustSync(t, 1)
	copied := t.TempDir()
	if err := os.CopyFS(filepath.Join(copied, "default"), os.DirFS(vaultDir())); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESH_HOME", copied)
	mustSync(t, 1)
}

// A session that can't be saved doesn't keep sync from the others.
func TestSyncGoesOnAfterAFailure(t *testing.T) {
	home, write := syncHome(t)
	os.MkdirAll(filepath.Join(home, ".claude", "projects", "-repo", "aaaaaaaa-1.jsonl"), 0o700) // can't be read
	write("bbbbbbbb-2", "The other one")
	if _, _, err := runCmd(t, "sync"); err == nil || !strings.Contains(err.Error(), "1 sessions failed") {
		t.Errorf("sync: %v; want one failure told", err)
	}
	if out, _, err := runCmd(t, "list"); err != nil || !strings.Contains(out, "The other one") {
		t.Errorf("list: %v\n%s", err, out)
	}
}

// addsWhileSaving is a store during whose uploads the session goes on.
type addsWhileSaving struct {
	store.Store
	goOn func()
}

func (s addsWhileSaving) Put(ctx context.Context, name string, data []byte) error {
	s.goOn()
	return s.Store.Put(ctx, name, data)
}

// sync saves what was added to a session while it was being saved.
func TestSyncSavesWhatWasAddedMeanwhile(t *testing.T) {
	_, write := syncHome(t)
	p := write("aaaaaaaa-1", "First")
	st, err := openStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	v, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	busy := addsWhileSaving{st, func() { write("aaaaaaaa-1", "First, then more") }}
	if _, err := save(t.Context(), statePath(), sesh.SaveOptions{Store: busy, SessionID: "aaaaaaaa-1", TranscriptPath: p, SkipWorktree: true, Vault: v}); err != nil {
		t.Fatal(err)
	}
	mustSync(t, 1)
}

// sesh watch goes on saving what changes.
func TestWatch(t *testing.T) {
	_, write := syncHome(t)
	write("aaaaaaaa-1", "First question")
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { watch(ctx, time.Millisecond); close(done) }()
	defer func() { stop(); <-done }()
	saved := func(id string) {
		t.Helper()
		v, _ := loadVault()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if st, err := openStore(ctx); err == nil {
				if _, err := st.Get(ctx, v.EntryName(id)); err == nil {
					return
				}
			}
		}
		t.Errorf("sesh watch didn't save %s", id)
	}
	saved("aaaaaaaa-1")
	write("bbbbbbbb-2", "Second question")
	saved("bbbbbbbb-2")
}

// sesh save takes turns with the others too: a save it overtook would put
// back what that one had read before.
func TestSaveWaitsForItsTurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file locks")
	}
	_, write := syncHome(t)
	p := write("aaaaaaaa-1", "Question")
	_, unlock := lockSaves(t.Context())
	done := make(chan error)
	go func() {
		_, _, err := runCmd(t, "save", "-transcript", p)
		done <- err
	}()
	select {
	case <-done:
		t.Error("sesh save didn't wait for another save")
	case <-time.After(300 * time.Millisecond):
		unlock()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// sync and the plugin's hook take turns. sync leaves a session the hook
// saved meanwhile alone.
func TestSyncWaitsForHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file locks")
	}
	_, write := syncHome(t)
	p := write("aaaaaaaa-1", "Question")
	_, unlock := lockSaves(t.Context())
	done := make(chan int)
	go func() {
		n, err := syncOnce(context.Background(), true, true)
		if err != nil {
			t.Error(err)
		}
		done <- n
	}()
	select {
	case <-done:
		t.Error("sync saved during the hook's save")
		return
	case <-time.After(300 * time.Millisecond):
	}
	s, _ := stamp(p)
	noteSave(statePath(), s, &sesh.SaveResult{}, nil)
	unlock()
	if n := <-done; n != 0 {
		t.Errorf("sync saved %d sessions the hook had just saved", n)
	}
}

// A session whose last save failed shows in sesh status, also after another
// session's save went well, until a save of it does.
func TestFailedSaveShowsInStatus(t *testing.T) {
	home, write := syncHome(t)
	t.Setenv("SESH_HOOK_DETACHED", "1") // save in this process, not a detached copy
	hook := func(id string) {
		t.Helper()
		ev := fmt.Sprintf(`{"hook_event_name":"Stop","session_id":%q,"transcript_path":%q,"cwd":%q}`,
			id, filepath.Join(home, ".claude", "projects", "-repo", id+".jsonl"), home)
		if err := cmdHook(strings.NewReader(ev), &strings.Builder{}); err != nil {
			t.Fatal(err)
		}
	}
	write("aaaaaaaa-1", "Unlucky")
	write("bbbbbbbb-2", "Lucky")
	store := filepath.Join(home, "store")
	os.WriteFile(store, nil, 0o600) // in the way of the store's folder
	hook("aaaaaaaa-1")
	os.Remove(store)
	hook("bbbbbbbb-2")
	out, _, err := runCmd(t, "status")
	if err != nil || !strings.Contains(out, "sesh saved 1 messages") || !strings.Contains(out, "\n  aaaaaaaa  ") || strings.Contains(out, "\n  bbbbbbbb  ") {
		t.Errorf("status after a failed save: %v\n%s", err, out)
	}
	if out, _, err := runCmd(t, "sync"); err != nil || !strings.HasSuffix(out, "\nsesh: 1 sessions saved\n") {
		t.Errorf("sync: %q, %v; want the one that failed saved", out, err)
	}
	if out, _, err := runCmd(t, "status"); err != nil || strings.Contains(out, "aaaaaaaa  ") {
		t.Errorf("status after sync: %v\n%s", err, out)
	}
}

// Every way a turn ends saves it: also when an API error or the user cut it
// short, where Claude Code runs other hooks than Stop. Those discard their
// output, so a restored history goes on waiting for the next Stop.
func TestHookSavesHoweverTheTurnEnds(t *testing.T) {
	home, write := syncHome(t)
	t.Setenv("SESH_HOOK_DETACHED", "1") // save in this process, not a detached copy
	defer func(d time.Duration) { lastWrites = d }(lastWrites)
	lastWrites = 300 * time.Millisecond
	repo := filepath.Join(home, "repo")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.MkdirAll(repo, 0o700)
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "start")
	tp := write("aaaaaaaa-1", "Write the notes")
	if err := putPending("aaaaaaaa-1", "the restored history"); err != nil {
		t.Fatal(err)
	}
	for i, event := range []string{"StopFailure", "Interrupt", "Stop"} {
		os.WriteFile(filepath.Join(repo, fmt.Sprintf("notes%d.md", i)), []byte("notes\n"), 0o600)
		ev := fmt.Sprintf(`{"hook_event_name":%q,"session_id":"aaaaaaaa-1","transcript_path":%q,"cwd":%q}`, event, tp, repo)
		if event != "Stop" { // whose turn is written before the hook starts
			time.AfterFunc(lastWrites/10, func() { write("aaaaaaaa-1", "Write the notes, until "+event) })
		}
		var out strings.Builder
		if err := cmdHook(strings.NewReader(ev), &out); err != nil {
			t.Fatal(err)
		}
		if saved, _, err := runCmd(t, "show", "aaaaaaaa"); event != "Stop" && !strings.Contains(saved, "until "+event) {
			t.Errorf("%s: the end of the turn isn't saved: %v\n%s", event, err, saved)
		}
		if got := strings.Contains(out.String(), "the restored history"); got != (event == "Stop") {
			t.Errorf("%s: printed %q", event, out.String())
		}
		status, _, _ := runCmd(t, "status")
		if want := fmt.Sprintf(", %d changed", i+1); !strings.Contains(status, want) || !strings.Contains(status, `"vault":"default"`) {
			t.Errorf("%s: want %q and the vault in\n%s", event, want, status)
		}
	}
	// What was added since is saved by sync, and what the hook saved of the
	// working copy stays.
	write("aaaaaaaa-1", "Write the notes, then stop")
	if out, _, err := runCmd(t, "sync"); err != nil || !strings.HasSuffix(out, "\nsesh: 1 sessions saved\n") {
		t.Errorf("sync: %q, %v", out, err)
	}
	git("stash", "-u", "-q")
	if _, stderr, err := runCmd(t, "restore", "-dir", repo, "aaaaaaaa"); err != nil || !strings.Contains(stderr, "(3 changed, 0 deleted files)") {
		t.Errorf("restore: %v\n%s", err, stderr)
	}
	if notes, _ := os.ReadFile(filepath.Join(repo, "notes2.md")); string(notes) != "notes\n" {
		t.Errorf("restored notes: %q", notes)
	}
}

// sesh save of a session it's told, such as to get the share token of an
// earlier one, keeps the uncommitted work saved with it, wherever it runs;
// -dir says to save a folder's.
func TestSaveNamedSessionKeepsWorkingCopy(t *testing.T) {
	home, write := syncHome(t)
	t.Setenv("SESH_HOOK_DETACHED", "1") // save in this process, not a detached copy
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	repo := func(name, file string) string {
		dir := filepath.Join(home, name)
		os.MkdirAll(dir, 0o700)
		for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", name}} {
			cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		os.WriteFile(filepath.Join(dir, file), []byte(name+"\n"), 0o600)
		return dir
	}
	theirs, other := repo("theirs", "work.txt"), repo("other", "private.txt")
	tp := write("aaaaaaaa-1", "Write the notes")
	ev := fmt.Sprintf(`{"hook_event_name":"Stop","session_id":"aaaaaaaa-1","transcript_path":%q,"cwd":%q}`, tp, theirs)
	if err := cmdHook(strings.NewReader(ev), &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	saved := func(args ...string) string {
		t.Helper()
		out, _, err := runCmd(t, append([]string{"save"}, args...)...)
		if err != nil {
			t.Fatalf("save %v: %v", args, err)
		}
		tok, err := token.Parse(strings.TrimSpace(out))
		if err != nil {
			t.Fatal(err)
		}
		st, err := openStore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		a, err := sesh.Fetch(t.Context(), st, tok)
		if err != nil {
			t.Fatal(err)
		}
		var files []string
		for f := range a.Patches {
			files = append(files, f)
		}
		return strings.Join(files, " ")
	}
	for _, dir := range []string{other, home} { // another project's folder, and one without a repository
		t.Chdir(dir)
		for _, args := range [][]string{{"-session", "aaaaaaaa-1"}, {"-transcript", tp}} {
			if got := saved(args...); got != "work.txt" {
				t.Errorf("save %v in %s: working copy %q, want the session's", args, dir, got)
			}
		}
	}
	if got := saved("-session", "aaaaaaaa-1", "-dir", other); got != "private.txt" {
		t.Errorf("save -dir: working copy %q, want that folder's", got)
	}
	// Inside Claude Code, the current session is saved with the current folder.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "aaaaaaaa-1")
	t.Chdir(theirs)
	os.WriteFile(filepath.Join(theirs, "more.txt"), nil, 0o600)
	for _, args := range [][]string{nil, {"-session", "aaaaaaaa-1"}} {
		if got := saved(args...); !strings.Contains(got, "work.txt") || !strings.Contains(got, "more.txt") {
			t.Errorf("save %v of the current session: working copy %q, want this folder's", args, got)
		}
	}
}

// What is deleted on the device that made the last save leaves the next one:
// only what another device saved is kept for it.
func TestSyncAfterDeletingMemory(t *testing.T) {
	_, write := syncHome(t)
	note := filepath.Join(filepath.Dir(write("aaaaaaaa-1", "First")), "memory", "note.md")
	os.MkdirAll(filepath.Dir(note), 0o700)
	os.WriteFile(note, []byte("note\n"), 0o600)
	for _, want := range []int{1, 0} {
		if _, _, err := runCmd(t, "sync"); err != nil {
			t.Fatal(err)
		}
		v, _ := loadVault()
		st, err := openStore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		a, err := sesh.Fetch(t.Context(), st, v.SessionToken("aaaaaaaa-1"))
		if err != nil || len(a.Memory) != want {
			t.Errorf("%d memory files saved, want %d: %v", len(a.Memory), want, err)
		}
		os.Remove(note)
		f, _ := os.OpenFile(filepath.Join(filepath.Dir(filepath.Dir(note)), "aaaaaaaa-1.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
		f.WriteString(`{"type":"user","message":{"role":"user","content":"Next"}}` + "\n")
		f.Close()
	}
}

// A copy of a session that is behind, from a backup or on another computer,
// adds to the session's save and takes nothing from it.
func TestSyncOlderCopy(t *testing.T) {
	home, _ := syncHome(t)
	id := "aaaaaaaa-1"
	turn := func(uuid, text string) string {
		return fmt.Sprintf(`{"type":"user","uuid":%q,"message":{"role":"user","content":%q}}`+"\n", uuid, text)
	}
	saved := func() string {
		t.Helper()
		if out, _, err := runCmd(t, "sync"); err != nil || !strings.HasSuffix(out, "\nsesh: 1 sessions saved\n") {
			t.Fatalf("sync: %q, %v", out, err)
		}
		if out, _, err := runCmd(t, "sync"); err != nil || out != "sesh: 0 sessions saved\n" {
			t.Errorf("sync again: %q, %v", out, err)
		}
		v, _ := loadVault()
		st, err := openStore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		a, err := sesh.Fetch(t.Context(), st, v.SessionToken(id))
		if err != nil {
			t.Fatal(err)
		}
		if last := loadState(statePath())[id].Last; last == nil || !last.SavedAt.Equal(a.Manifest.SavedAt) {
			t.Errorf("this device noted %+v of a save at %v", last, a.Manifest.SavedAt)
		}
		return string(a.Transcript)
	}
	on := func(device, transcript string) {
		h := filepath.Join(home, device)
		t.Setenv("HOME", h)
		t.Setenv("SESH_HOME", filepath.Join(h, ".sesh"))
		p := filepath.Join(h, ".claude", "projects", "-repo", id+".jsonl")
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, []byte(transcript), 0o600)
	}
	shared := turn("u1", "First") + turn("u2", "Second")
	on("laptop", shared+turn("u3", "Third"))
	saved()
	on("desktop", shared)
	if got := saved(); got != shared+turn("u3", "Third") {
		t.Errorf("after syncing an older copy:\n%s", got)
	}
	// A save that fails loses nothing of what the last one noted.
	on("desktop", shared+turn("u4", "Fourth"))
	before := loadState(statePath())[id].Last
	store := filepath.Join(home, "store", "v1", "s")
	os.Rename(store, store+"-away")
	os.WriteFile(store, nil, 0o600)
	if _, _, err := runCmd(t, "sync"); err == nil {
		t.Error("sync without a store succeeded")
	}
	if s := loadState(statePath())[id]; s.Failed == "" || s.Last == nil || !reflect.DeepEqual(s.Last, before) {
		t.Errorf("after a failed save: %+v, want the last save %+v", s, before)
	}
	os.Remove(store)
	os.Rename(store+"-away", store)
	if got, want := saved(), shared+turn("u3", "Third")+turn("u4", "Fourth"); got != want {
		t.Errorf("after the older copy went on:\n%swant:\n%s", got, want)
	}
	on("laptop", shared+turn("u3", "Third")+turn("u5", "Fifth"))
	if got, want := saved(), shared+turn("u3", "Third")+turn("u4", "Fourth")+turn("u5", "Fifth"); got != want {
		t.Errorf("after the first copy went on:\n%swant:\n%s", got, want)
	}
}
