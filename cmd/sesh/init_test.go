package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bfulton/sesh/internal/server"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
)

// setupHome gives a test its own ~/.sesh and no SESH_ settings, in a terminal.
func setupHome(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("SESH_HOME", home)
	for _, k := range configKeys {
		t.Setenv(k.env, "")
	}
	t.Setenv("SESH_KEY", "")
	t.Setenv("SESH_VAULT", "")
	claudeEnv(t, false, false)
	return home
}

// seshServer starts a sesh server and returns its URL and folder.
func seshServer(t *testing.T) (url, dir string) {
	t.Helper()
	dir = t.TempDir()
	s, err := server.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" && !strings.HasPrefix(r.URL.Path, "/v1/o/v1/s/") {
			t.Errorf("%s %s without the vault's token", r.Method, r.URL)
		}
		s.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, dir
}

func mustInit(t *testing.T, args ...string) (stdout string) {
	t.Helper()
	out, _, err := runCmd(t, append([]string{"init"}, args...)...)
	if err != nil {
		t.Fatalf("sesh init %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func TestEnv(t *testing.T) {
	setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	mustInit(t)
	if _, _, err := runCmd(t, "env"); err == nil || !strings.Contains(err.Error(), "out of a cloud session's reach") {
		t.Errorf("env with a file store: %v", err)
	}
	for _, vault := range []string{"default", "work"} {
		t.Setenv("SESH_VAULT", "")
		mustInit(t, "-aws", "env-bucket", vault)
		claudeEnv(t, true, false)
		if out, _, err := runCmd(t, "env", vault); err == nil || out != "" {
			t.Errorf("env inside Claude Code: %v, %q", err, out)
		}
		claudeEnv(t, false, false)
		out, _, err := runCmd(t, "env", vault)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("SESH_VAULT", vault)
		cfg := readConfig()
		key, _ := os.ReadFile(keyPath())
		want := map[string]string{"work": "SESH_VAULT=work\n"}[vault] +
			"SESH_KEY=" + strings.TrimSpace(string(key)) + "\n" +
			"SESH_STORE=s3://env-bucket/" + vault + "\n" +
			"SESH_AWS_ACCESS_KEY_ID=" + cfg["aws_access_key_id"] + "\n" +
			"SESH_AWS_SECRET_ACCESS_KEY=" + cfg["aws_secret_access_key"] + "\n" +
			"SESH_AWS_REGION=eu-west-1\n" +
			"SESH_AWS_ACCOUNT_ID=111122223333\n"
		if out != want {
			t.Errorf("env %s printed:\n%s\nwant:\n%s", vault, out, want)
		}
	}
}

// In a .env file an unquoted # starts a comment.
func TestEnvQuotes(t *testing.T) {
	for in, want := range map[string]string{
		"s3://b/p_x.y":  "s3://b/p_x.y",
		"aB3/x+y==":     "aB3/x+y==",
		"pass#word":     "'pass#word'",
		"two words":     "'two words'",
		`say "hi"`:      `'say "hi"'`,
		"it's":          `"it's"`,
		"$HOME":         "'$HOME'",
		"https://h:1/%": "https://h:1/%",
	} {
		if got := dotenv(in); got != want {
			t.Errorf("dotenv(%q) = %s, want %s", in, got, want)
		}
	}
	setupHome(t)
	key, _ := token.New()
	t.Setenv("SESH_KEY", key.String())
	if out, _, err := runCmd(t, "env"); err == nil || !strings.Contains(err.Error(), "vault default has no storage") {
		t.Errorf("env without storage: %v\n%s", err, out)
	}
	t.Setenv("SESH_STORE", "s3://b/x")
	t.Setenv("SESH_AWS_SECRET_ACCESS_KEY", "made#up")
	if out, _, err := runCmd(t, "env"); err != nil || !strings.Contains(out, "SESH_AWS_SECRET_ACCESS_KEY='made#up'\n") {
		t.Errorf("env with a # in a value: %v\n%s", err, out)
	}
}

// Commands that act on a vault take its name; those that don't refuse it,
// instead of acting on another vault.
func TestVaultArguments(t *testing.T) {
	setupHome(t)
	mustInit(t)
	out := mustInit(t, "work")
	for _, want := range []string{"set SESH_VAULT=work\n", "sesh init -aws BUCKET work,"} {
		if !strings.Contains(out, want) {
			t.Errorf("init work doesn't say %q:\n%s", want, out)
		}
	}
	defaultKey, _, _ := runCmd(t, "key")
	workKey, _, err := runCmd(t, "key", "work")
	if err != nil || workKey == defaultKey || !strings.Contains(out, workKey) {
		t.Errorf("key work: %v, the default vault's: %v", err, workKey == defaultKey)
	}
	if again, _, _ := runCmd(t, "key"); again != defaultKey {
		t.Error("key work changed the vault of the next command")
	}
	if out, _, err := runCmd(t, "status", "work"); err != nil || !strings.Contains(out, "vault: work, ") {
		t.Errorf("status work: %v\n%s", err, out)
	}
	if _, _, err := runCmd(t, "key", "wrok"); err == nil || !strings.Contains(err.Error(), "vault wrok has no key: run sesh init wrok") {
		t.Errorf("key of a vault that isn't there: %v", err)
	}
	for _, args := range [][]string{{"key", "a", "b"}, {"status", "Work"}, {"env", "plugin"}} {
		if _, _, err := runCmd(t, args...); err == nil {
			t.Errorf("sesh %s succeeded", strings.Join(args, " "))
		}
	}
	for _, cmd := range []string{"sync", "watch", "list", "save", "mcp", "serve"} {
		if _, _, err := runCmd(t, cmd, "work"); err == nil || !strings.Contains(err.Error(), cmd+` takes no argument "work"`) {
			t.Errorf("sesh %s work: %v, want a refusal", cmd, err)
		}
	}

	// With SESH_VAULT naming another, the default vault needs its name too.
	t.Setenv("SESH_VAULT", "work")
	if out := mustInit(t, "default"); !strings.Contains(out, "set SESH_VAULT=default\n") {
		t.Errorf("init default with SESH_VAULT=work printed:\n%s", out)
	}
}

// init -store keeps the S3 settings it ran with, so that the hook and the
// other commands have them too, and none of the store before it.
func TestInitStoreSettings(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	f.addBucket("mine", "auto", f.account, true)
	f.addBucket("other", "auto", f.account, true)
	f.addBucket("public", "auto", f.account, false)
	set := map[string]string{
		"SESH_AWS_ACCESS_KEY_ID": "id", "SESH_AWS_SECRET_ACCESS_KEY": "made-up", "SESH_AWS_REGION": "auto",
		"SESH_AWS_ENDPOINT_URL_S3": awsCheckEndpoint, "SESH_S3_PATH_STYLE": "1",
	}
	withSettings := func(on bool) {
		for k, v := range set {
			t.Setenv(k, map[bool]string{true: v}[on])
		}
	}
	list := func() error {
		_, _, err := runCmd(t, "list")
		return err
	}

	// Without credentials there is no such store, and nothing is set up.
	if _, _, err := runCmd(t, "init", "-store", "s3://mine/x"); err == nil || !strings.Contains(err.Error(), "needs credentials") {
		t.Errorf("init -store without credentials: %v", err)
	}
	if left, _ := os.ReadDir(os.Getenv("SESH_HOME")); len(left) != 0 {
		t.Errorf("a refused init left %v", left)
	}

	withSettings(true)
	if out := mustInit(t, "-store", "s3://mine/x"); strings.Contains(out, "overrides") {
		t.Errorf("init says that settings it keeps override the vault's:\n%s", out)
	}
	withSettings(false)
	if err := list(); err != nil {
		t.Errorf("without the variables: %v", err)
	}
	if out := mustInit(t); strings.Contains(out, "Sessions saved so far") {
		t.Errorf("init of the same store speaks of another:\n%s", out)
	}

	// A session token goes with its access key: a new key doesn't get the old
	// one's.
	withSettings(true)
	for _, token := range []string{"temporary", ""} {
		t.Setenv("SESH_AWS_SESSION_TOKEN", token)
		mustInit(t, "-store", "s3://mine/x")
		if got := readConfig()["aws_session_token"]; got != token {
			t.Errorf("session token %q in the config, want %q", got, token)
		}
	}
	withSettings(false)

	// Another store doesn't get the first one's credentials.
	if _, _, err := runCmd(t, "init", "-store", "s3://other/x"); err == nil || !strings.Contains(err.Error(), "needs credentials") {
		t.Errorf("init of another store without credentials: %v", err)
	}
	if err := list(); err != nil || storeURL() != "s3://mine/x" {
		t.Errorf("a refused init changed the vault: store %s, %v", storeURL(), err)
	}
	// A bucket that could be public is refused at init, as init -aws does.
	withSettings(true)
	if _, _, err := runCmd(t, "init", "-store", "s3://public/x"); err == nil || !strings.Contains(err.Error(), "could be made public") {
		t.Errorf("init of a public bucket: %v", err)
	}
	withSettings(false)
	if storeURL() != "s3://mine/x" {
		t.Errorf("a refused init changed the store to %s", storeURL())
	}

	srv, _ := seshServer(t)
	out := mustInit(t, "-store", srv)
	if !strings.Contains(out, "they stay in s3://mine/x;") || !strings.Contains(out, "sesh sync saves every session") {
		t.Errorf("init of another store doesn't say where the sessions are:\n%s", out)
	}
	if cfg := readConfig(); len(cfg) != 1 || cfg["store"] != srv {
		t.Errorf("config %v, want the store alone", redactedCfg(cfg))
	}

	// Variables that do differ from the vault's settings are noted, the S3
	// ones with an s3 store only.
	t.Setenv("SESH_AWS_ENDPOINT_URL_S3", "https://elsewhere.example")
	if out := mustInit(t); strings.Contains(out, "overrides") {
		t.Errorf("an S3 setting noted for another store:\n%s", out)
	}
	if out := mustInit(t, "-aws", "aws-bucket"); !strings.Contains(out, "SESH_AWS_ENDPOINT_URL_S3 is set, and overrides the vault's aws_endpoint_url_s3.") {
		t.Errorf("no note of the endpoint:\n%s", out)
	}
}

// An s3 store gets every setting.
func TestS3Config(t *testing.T) {
	got := s3Config(func(key string) string { return key })
	want := store.S3Config{AccessKeyID: "aws_access_key_id", SecretAccessKey: "aws_secret_access_key", SessionToken: "aws_session_token",
		Region: "aws_region", Endpoint: "aws_endpoint_url_s3", PathStyle: true, AccountID: "aws_account_id"}
	if got != want {
		t.Errorf("s3Config = %+v", got)
	}
}

// init -store refuses storage that doesn't work, instead of leaving that to
// the first save, whose error the hook doesn't show. The vault stays as it is.
func TestInitStoreTriesIt(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	f.addBucket("mine", "auto", f.account, true)
	for k, v := range map[string]string{
		"SESH_AWS_ACCESS_KEY_ID": "id", "SESH_AWS_SECRET_ACCESS_KEY": "made-up", "SESH_AWS_REGION": "auto",
		"SESH_AWS_ENDPOINT_URL_S3": awsCheckEndpoint, "SESH_S3_PATH_STYLE": "1",
	} {
		t.Setenv(k, v)
	}
	mustInit(t, "-store", "s3://mine/x")
	v, _ := loadVault()
	if _, err := f.backend.HeadObject("mine", "x/"+setupMark+v.ID()); err != nil {
		t.Errorf("init left no mark: %v", err)
	}
	before, _ := os.ReadFile(configPath())
	refused := func(url, want string) {
		t.Helper()
		if _, _, err := runCmd(t, "init", "-store", url); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("init -store %s: %v, want %q", url, err, want)
		}
		if now, _ := os.ReadFile(configPath()); string(now) != string(before) {
			t.Fatalf("init -store %s, refused, changed the config", url)
		}
	}
	forbid := func(what string, forbidden func(*http.Request) bool) {
		f.objects = func(w http.ResponseWriter, r *http.Request, _ bool) bool {
			if !forbidden(r) {
				return false
			}
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, "<Error><Code>"+what+"</Code></Error>")
			return true
		}
	}

	// The bucket passed the public access check a moment ago, which says
	// nothing about these credentials.
	t.Setenv("SESH_AWS_ACCESS_KEY_ID", "wrong")
	forbid("InvalidAccessKeyId", func(r *http.Request) bool {
		return strings.Contains(r.Header.Get("Authorization"), "Credential=wrong/")
	})
	refused("s3://mine/x", "InvalidAccessKeyId")
	t.Setenv("SESH_AWS_ACCESS_KEY_ID", "id")
	forbid("MayNotWrite", func(r *http.Request) bool { return r.Method == http.MethodPut })
	refused("s3://mine/x", "MayNotWrite")
	forbid("MayNotRead", func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.Contains(r.URL.Path, setupMark)
	})
	refused("s3://mine/x", "MayNotRead")
	forbid("MayNotList", func(r *http.Request) bool { return r.URL.Query().Has("list-type") })
	refused("s3://mine/x", "MayNotList")
	f.objects = nil
	checkAllBuckets = false // as for storage other than AWS's
	refused("s3://none/x", "NoSuchBucket")

	refused("http://127.0.0.1:1", "can't use http://127.0.0.1:1")
	refused("file:///dev/null/x", "can't use file:///dev/null/x")
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "<html>\nHello\n</html>\n") }))
	defer site.Close()
	refused(site.URL, "no sesh server answers there")
	defer func(d time.Duration) { tryFor = d }(tryFor)
	tryFor = 50 * time.Millisecond
	ended := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-ended }))
	defer silent.Close()
	defer close(ended)
	refused(silent.URL, "deadline exceeded")
}

// Several vaults can share a store, so a second device that makes one of its
// own there isn't stopped, as with -aws, but told.
func TestInitStoreOfAnotherVault(t *testing.T) {
	setupHome(t)
	shared := store.FileURL(t.TempDir())
	const note = "this storage holds another vault too"
	for range 2 {
		if out := mustInit(t, "-store", shared); strings.Contains(out, note) {
			t.Errorf("the first vault, alone there, is told:\n%s", out)
		}
	}
	first := seshHome()
	t.Setenv("SESH_HOME", t.TempDir())
	if out := mustInit(t, "-store", shared); !strings.Contains(out, note) || !strings.Contains(out, "move the folder "+vaultDir()+" away") {
		t.Errorf("the second one isn't:\n%s", out)
	}
	for _, home := range []string{seshHome(), first} { // both know by now
		t.Setenv("SESH_HOME", home)
		if out := mustInit(t, "-store", shared); strings.Contains(out, note) {
			t.Errorf("told again:\n%s", out)
		}
	}
}

// The vault's folder ends up holding the vault's key, and init leaves a key
// that is there alone: a write cut short would lose every session.
func TestInitKeepsTheKey(t *testing.T) {
	home := setupHome(t)
	// Made by hand before the first init, open to other users.
	dir := filepath.Join(home, "default")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "config"), []byte("redact=off\n"), 0o644)
	mustInit(t)
	for name, want := range map[string]os.FileMode{"": 0o700, "config": 0o600, "key": 0o600} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("mode of default/%s: %v %v, want %v", name, fi.Mode(), err, want)
		}
	}
	if cfg := readConfig(); cfg["redact"] != "off" || cfg["store"] == "" {
		t.Errorf("config %v", cfg)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(keyPath(), old, old); err != nil {
		t.Fatal(err)
	}
	mustInit(t)
	if fi, err := os.Stat(keyPath()); err != nil || !fi.ModTime().Equal(old) {
		t.Errorf("a second init wrote the key again: %v", err)
	}

	// A key that can't be read is never replaced, and is named.
	key, _ := os.ReadFile(keyPath())
	for _, bad := range []string{"", "not a key"} {
		os.WriteFile(keyPath(), []byte(bad), 0o600)
		for _, args := range [][]string{{"init"}, {"init", "-key", strings.TrimSpace(string(key))}} {
			if _, _, err := runCmd(t, args...); err == nil || !strings.Contains(err.Error(), keyPath()) {
				t.Errorf("init with the key file %q: %v", bad, err)
			}
		}
	}
	os.WriteFile(keyPath(), key, 0o600)

	other, _ := token.New()
	for _, c := range []struct {
		args []string
		name bool // whether another name for the vault helps
	}{{[]string{"-store", store.FileURL(t.TempDir())}, true}, {[]string{"-aws", "my-bucket"}, false}} {
		_, _, err := runCmd(t, append([]string{"init", "-key", other.String()}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), keyPath()+" holds a different vault key: move the folder "+vaultDir()+" away first, and keep it") ||
			strings.Contains(err.Error(), "give this vault another name") != c.name {
			t.Errorf("init %v with another key in place: %v", c.args, err)
		}
	}

	// SESH_KEY's key is kept too, except in place of another.
	t.Setenv("SESH_KEY", other.String())
	out := mustInit(t)
	if !strings.Contains(out, "SESH_KEY is set, and overrides the key in "+keyPath()) || !strings.Contains(out, other.String()) {
		t.Errorf("init with SESH_KEY and another key in place printed:\n%s", out)
	}
	claudeEnv(t, true, false)
	if out := mustInit(t); !strings.Contains(out, "The vault key is in SESH_KEY.") || strings.Contains(out, other.String()) {
		t.Errorf("the same inside Claude Code printed:\n%s", out)
	}
	claudeEnv(t, false, false)
	if now, _ := os.ReadFile(keyPath()); string(now) != string(key) {
		t.Error("init with SESH_KEY replaced the vault's key")
	}
	mustInit(t, "work")
	t.Setenv("SESH_KEY", "")
	if got, _, err := runCmd(t, "key", "work"); err != nil || got != other.String()+"\n" {
		t.Errorf("the vault set up with SESH_KEY lost its key: %v", err)
	}
	t.Setenv("SESH_KEY", strings.TrimSpace(string(key)))
	if _, _, err := runCmd(t, "init", "-key", other.String()); err == nil || !strings.Contains(err.Error(), "SESH_KEY is set to a different vault key") {
		t.Errorf("init -key with another key in SESH_KEY: %v", err)
	}
}

// The default storage works wherever the home folder is, and init says that
// it is out of other devices' reach.
func TestInitDefaultStore(t *testing.T) {
	home := setupHome(t)
	odd := filepath.Join(home, "100% al#ice?")
	t.Setenv("SESH_HOME", odd)
	out := mustInit(t)
	if !strings.Contains(out, "other devices\nunless they share it") || strings.Contains(out, "On another device") || strings.Contains(out, "sesh env") {
		t.Errorf("init with storage in a folder printed:\n%s", out)
	}
	st, err := openStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := st.(*store.Dir).Root, filepath.Join(odd, "default", "store"); got != want {
		t.Errorf("the default store is %s, want %s", got, want)
	}
	srv, _ := seshServer(t)
	mustInit(t, "-store", srv)
	if out := mustInit(t); !strings.Contains(out, "copy the folder "+vaultDir()) || !strings.Contains(out, "move it away first") ||
		!strings.Contains(out, "run sesh env in your own terminal") {
		t.Errorf("init with a sesh server printed:\n%s", out)
	}
}

// writePrivate leaves the old file when it can't write the new one.
func TestWritePrivate(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	if err := writePrivate(p, []byte("one")); err != nil {
		t.Fatal(err)
	}
	// A folder in the file's place makes the last step fail.
	taken := filepath.Join(dir, "taken")
	if err := os.MkdirAll(filepath.Join(taken, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(taken, []byte("two")); err == nil {
		t.Error("writePrivate over a folder succeeded")
	}
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 2 {
		t.Errorf("left behind: %v %v", left, err)
	}
	if b, err := os.ReadFile(p); string(b) != "one" {
		t.Errorf("%q %v", b, err)
	}
}

// Sessions copied to a sesh server show there before anything is saved, since
// sesh init has made the vault's place the vault's own.
func TestMoveToServer(t *testing.T) {
	home, write := syncHome(t)
	write("aaaaaaaa-1", "First question")
	if _, _, err := runCmd(t, "sync"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESH_STORE", "")
	url, dir := seshServer(t)
	mustInit(t, "-store", url)
	if err := os.CopyFS(filepath.Join(dir, "objects"), os.DirFS(filepath.Join(home, "store"))); err != nil {
		t.Fatal(err)
	}
	if out, _, err := runCmd(t, "list"); err != nil || !strings.Contains(out, "First question") {
		t.Errorf("list after the move: %v\n%s", err, out)
	}
}
