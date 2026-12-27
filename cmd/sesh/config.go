package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bfulton/sesh/internal/sesh"
	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/token"
	"github.com/bfulton/sesh/internal/vault"
)

// Settings live in ~/.sesh (or $SESH_HOME), a folder per vault:
//
//	<vault>/config    key=value lines: "store" is the storage URL;
//	                  "redact=off" saves secrets as they are; the aws_
//	                  settings are an s3 store's credentials and region
//	<vault>/config.new  what sesh init -aws set up and hasn't checked yet
//	<vault>/key       the vault key
//	<vault>/tokens/   share tokens for sessions saved without a vault
//	<vault>/cache/    per store, decrypted sessions (this device only)
//	<vault>/scanned/  per session, hashes of content already scanned for
//	                  secrets, and redacted copies of what held secrets
//	state/            per store and vault, this device's last save of each
//	                  session, for sync. Not in the vault's folder, which is
//	                  copied to other devices
//	hook-status.json, save.lock, pending/  the plugin's hook, for every vault
//
// The vault is SESH_VAULT, else "default". SESH_STORE, SESH_KEY, SESH_REDACT
// and the SESH_AWS_ variables override its files, which is how cloud
// sessions are configured: as environment variables of the cloud
// environment.

func seshHome() string {
	if d := os.Getenv("SESH_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".sesh")
}

// defaultVault is the vault sesh uses unless SESH_VAULT names another, so a
// first setup needs no name.
const defaultVault = "default"

// vaultOverride is the vault a command names on its command line.
var vaultOverride string

func vaultName() string {
	if vaultOverride != "" {
		return vaultOverride
	}
	if n := os.Getenv("SESH_VAULT"); n != "" {
		return n
	}
	return defaultVault
}

// vaultArg is what a command such as sesh init needs after it to act on this
// vault: its name, unless it is the default one and SESH_VAULT names no other.
func vaultArg() string {
	if n := os.Getenv("SESH_VAULT"); vaultName() == defaultVault && (n == "" || n == defaultVault) {
		return ""
	}
	return " " + vaultName()
}

// validVault matches a vault name: it names a folder, the last part of an
// s3 store's path and part of its IAM user's name.
var validVault = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// reservedNames can't name a vault: they are folders of ~/.sesh that sesh
// serve, sync, the plugin's hook and its launcher use.
var reservedNames = []string{"pending", "plugin", "server", "state"}

func checkVaultName(name string) error {
	if !validVault.MatchString(name) {
		return fmt.Errorf("vault name %q: use up to 32 lowercase letters, digits, - and _, starting with a letter or digit", name)
	}
	if slices.Contains(reservedNames, name) {
		return fmt.Errorf("vault name %q: sesh keeps other files in a folder of that name; choose another", name)
	}
	return nil
}

// checkVault checks the name of the vault that commands use.
func checkVault() error {
	if err := checkVaultName(vaultName()); err != nil {
		return fmt.Errorf("SESH_VAULT: %w", err)
	}
	return nil
}

// vaultDir is the folder of the vault's settings and local state.
func vaultDir() string { return filepath.Join(seshHome(), vaultName()) }

func configPath() string { return filepath.Join(vaultDir(), "config") }

// newConfigPath is where sesh init -aws keeps the vault's new settings until
// they pass its check. The vault goes on with those it has, and the next run
// finds the access key, which AWS shows once.
func newConfigPath() string { return configPath() + ".new" }

func readConfig() map[string]string { return readSettings(configPath()) }

func readSettings(path string) map[string]string {
	cfg := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return cfg
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			cfg[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return cfg
}

// configKeys are the settings a vault's config file holds, each with the
// variable that overrides it.
var configKeys = []struct{ key, env string }{
	{"store", "SESH_STORE"},
	{"redact", "SESH_REDACT"},
	{"aws_access_key_id", "SESH_AWS_ACCESS_KEY_ID"},
	{"aws_secret_access_key", "SESH_AWS_SECRET_ACCESS_KEY"},
	{"aws_session_token", "SESH_AWS_SESSION_TOKEN"},
	{"aws_region", "SESH_AWS_REGION"},
	{"aws_account_id", "SESH_AWS_ACCOUNT_ID"},
	{"aws_endpoint_url_s3", "SESH_AWS_ENDPOINT_URL_S3"},
	{"s3_path_style", "SESH_S3_PATH_STYLE"},
}

// s3Setting reports whether a setting describes an s3 store.
func s3Setting(key string) bool {
	return strings.HasPrefix(key, "aws_") || key == "s3_path_style"
}

func writeConfig(cfg map[string]string) error { return writeSettings(configPath(), cfg) }

func writeSettings(path string, cfg map[string]string) error {
	var b strings.Builder
	b.WriteString("# sesh settings for this vault; each SESH_ variable overrides its setting\n")
	for _, k := range configKeys {
		if v := cfg[k.key]; v != "" {
			fmt.Fprintf(&b, "%s=%s\n", k.key, v)
		}
	}
	return writePrivate(path, []byte(b.String()))
}

// setting returns a setting: its variable if set, else the config file's.
func setting(key string) string {
	for _, k := range configKeys {
		if k.key == key {
			if v := os.Getenv(k.env); v != "" {
				return v
			}
		}
	}
	return readConfig()[key]
}

func keyPath() string { return filepath.Join(vaultDir(), "key") }

// fileKey returns the vault key in the vault's folder, or nil if it has none.
func fileKey() (*token.Token, error) {
	b, err := os.ReadFile(keyPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k, err := token.Parse(string(b))
	if err != nil {
		return nil, fmt.Errorf("vault key in %s: %w", keyPath(), err)
	}
	return &k, nil
}

// loadVault returns the vault of SESH_KEY, else of the key in its folder, or
// nil if there is none.
func loadVault() (*vault.Vault, error) {
	if s := os.Getenv("SESH_KEY"); s != "" {
		k, err := token.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("vault key in SESH_KEY: %w", err)
		}
		return &vault.Vault{Key: k}, nil
	}
	k, err := fileKey()
	if k == nil || err != nil {
		return nil, err
	}
	return &vault.Vault{Key: *k}, nil
}

func requireVault() (*vault.Vault, error) {
	v, err := loadVault()
	if err == nil && v == nil {
		err = fmt.Errorf("vault %s has no key: run sesh init%s, or set SESH_KEY", vaultName(), vaultArg())
	}
	return v, err
}

func storeURL() string { return setting("store") }

func errNoStore() error {
	return fmt.Errorf("vault %s has no storage: run sesh init%s, or set SESH_STORE", vaultName(), vaultArg())
}

// s3Config is an s3 store's settings.
func s3Config(setting func(key string) string) store.S3Config {
	return store.S3Config{
		AccessKeyID:     setting("aws_access_key_id"),
		SecretAccessKey: setting("aws_secret_access_key"),
		SessionToken:    setting("aws_session_token"),
		Region:          setting("aws_region"),
		Endpoint:        setting("aws_endpoint_url_s3"),
		PathStyle:       setting("s3_path_style") != "",
		AccountID:       setting("aws_account_id"),
	}
}

// privateFor is how long a bucket found private stays trusted without
// asking again. The hook opens the store every turn, and watch every
// minute; this keeps that to a request an hour, and a bucket made public
// is still refused within the hour.
const privateFor = time.Hour

// now is the clock, for tests.
var now = time.Now

// privateCheck is what checkPrivate remembers of its last pass.
type privateCheck struct {
	Store   string    `json:"store"`
	Owner   string    `json:"owner"`
	Checked time.Time `json:"checked"`
}

func privateCheckPath() string { return filepath.Join(vaultDir(), "bucket-checked.json") }

// checkPrivate is s.CheckPrivate, unless the same bucket and owner passed
// within privateFor. Only a pass is remembered, so a refusal holds until
// the bucket is fixed.
func checkPrivate(ctx context.Context, s *store.S3, storeURL string) error {
	var last privateCheck
	if b, err := os.ReadFile(privateCheckPath()); err == nil && json.Unmarshal(b, &last) == nil &&
		last.Store == storeURL && last.Owner == s.Owner {
		if age := now().Sub(last.Checked); age >= 0 && age < privateFor {
			return nil
		}
	}
	if err := s.CheckPrivate(ctx); err != nil {
		os.Remove(privateCheckPath())
		return err
	}
	// Best effort: without it, the next command asks again.
	if b, err := json.Marshal(privateCheck{storeURL, s.Owner, now()}); err == nil && os.MkdirAll(vaultDir(), 0o700) == nil {
		os.WriteFile(privateCheckPath(), b, 0o600)
	}
	return nil
}

// checkAllBuckets has openStore check S3 stores other than AWS's, for tests.
var checkAllBuckets bool

// openStore opens the configured store. For a sesh server it authenticates
// with the token derived from the vault key, if there is one.
func openStore(ctx context.Context) (store.Store, error) {
	if storeURL() == "" {
		return nil, errNoStore()
	}
	st, err := openStoreOf(ctx, setting)
	if err != nil {
		return nil, err
	}
	if r, ok := st.(*store.Remote); ok {
		if v, _ := loadVault(); v != nil {
			r.Token = v.ServerToken()
		}
	}
	// Where this device has saved before, an empty folder is most likely one
	// whose disk isn't mounted, which would hide what is saved there now. One
	// in the vault's own folder was deleted, to start again.
	if d, ok := st.(*store.Dir); ok && !inVault(d.Root) {
		if _, err := os.Stat(filepath.Join(d.Root, "v1")); err != nil && loadState(statePath()).any() {
			return nil, fmt.Errorf("the storage folder is gone, or empty: %w. If its disk isn't mounted, mount it; "+
				"to start again there, run sesh init -store %s%s", err, storeURL(), vaultArg())
		}
	}
	return st, nil
}

// inVault reports whether dir is in the vault's folder, and no link to
// another place.
func inVault(dir string) bool {
	fi, err := os.Lstat(dir)
	link := err == nil && fi.Mode()&os.ModeSymlink != 0
	return !link && strings.HasPrefix(dir, vaultDir()+string(filepath.Separator))
}

// openStoreOf opens the store that settings describe.
func openStoreOf(ctx context.Context, setting func(key string) string) (store.Store, error) {
	st, err := store.Open(setting("store"), s3Config(setting))
	if err != nil {
		return nil, err
	}
	// An AWS bucket must not be public, which may have changed since init.
	// Other S3-compatible stores have no Block Public Access to ask about.
	if s, ok := st.(*store.S3); ok && (setting("aws_endpoint_url_s3") == "" || checkAllBuckets) {
		if err := checkPrivate(ctx, s, setting("store")); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func tokenDir() string { return filepath.Join(vaultDir(), "tokens") }

func cacheDir() string { return cacheDirOf(setting) }

// cacheDirOf is the cache of the store that settings describe.
func cacheDirOf(setting func(key string) string) string {
	return filepath.Join(vaultDir(), "cache", storeIDOf(setting))
}

// storeID names the vault's place in the current store. What this device
// remembers of a store is kept by it, so that after a change of store or key
// sync saves every session there, and lists show only what is there.
func storeID() string { return storeIDOf(setting) }

func storeIDOf(setting func(key string) string) string {
	id := ""
	if v, _ := loadVault(); v != nil {
		id = v.ID()
	}
	sum := sha256.Sum256([]byte(setting("store") + "\n" + setting("aws_endpoint_url_s3") + "\n" + id))
	return hex.EncodeToString(sum[:8])
}

// writePrivate replaces a file at once, readable only by its owner, so that
// neither a crash nor another process writing it leaves a broken one.
func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// keepSecrets reports whether saves keep secrets as they are, instead of
// replacing them with placeholders: SESH_REDACT=off, or redact=off in the
// config file.
func keepSecrets() bool { return setting("redact") == "off" }

// scanCache returns the file remembering what of a session was scanned for
// secrets. It's named by a hash of the session id, which may hold characters
// a file name can't, such as : on Windows.
func scanCache(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(vaultDir(), "scanned", hex.EncodeToString(sum[:16]))
}

func budget() int {
	if n, err := strconv.Atoi(os.Getenv("SESH_BUDGET")); err == nil && n > 0 {
		return n
	}
	return sesh.DefaultBudget
}

// inClaude reports whether sesh runs inside a Claude Code session, where
// anything it prints can end up in the session's transcript.
func inClaude() bool { return os.Getenv("CLAUDECODE") != "" }

// inCloud reports whether sesh runs in a Claude Code cloud session, whose
// files don't outlast it.
func inCloud() bool { return os.Getenv("CLAUDE_CODE_REMOTE") == "true" }

// hostLabel names this device in the catalog.
func hostLabel() string {
	if inCloud() {
		return "claude-cloud"
	}
	h, _ := os.Hostname()
	return h
}

func claudeHome() string {
	home, _ := os.UserHomeDir()
	return home
}
