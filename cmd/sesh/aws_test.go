package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

// fakeAWS records what sesh init -aws asks of AWS, and keeps buckets in a
// gofakes3 backend.
type fakeAWS struct {
	region   string
	account  string
	backend  *s3mem.Backend
	buckets  map[string]string // bucket → region
	owners   map[string]string // bucket → account
	private  map[string]bool   // bucket → all four Block Public Access settings on
	public   map[string]bool   // bucket → no Block Public Access settings at all
	checks   atomic.Int32      // GetPublicAccessBlock requests
	users    map[string]bool
	policies map[string]string                                             // user → policy document
	keys     map[string]int                                                // user → access keys made
	dead     map[string]bool                                               // access keys deleted or turned off
	listing  error                                                         // what listing access keys fails with, if anything
	unknown  map[string]int                                                // operation → how often it still fails, not knowing what was just made
	objects  func(w http.ResponseWriter, r *http.Request, admin bool) bool // answers an S3 request itself, if set and true
}

func (f *fakeAWS) Region() string { return f.region }

func (f *fakeAWS) Account(context.Context) (string, string, error) { return f.account, "aws", nil }

// sdk is the real thing, asking the fake S3 server.
func (f *fakeAWS) sdk() *sdkAdmin {
	return &sdkAdmin{pathStyle: true, cfg: aws.Config{Region: "auto", BaseEndpoint: aws.String(awsCheckEndpoint),
		Credentials: credentials.NewStaticCredentialsProvider("admin", "admin", "")}}
}

// early returns the error AWS gives for a bucket or user it doesn't know yet,
// as often as f.unknown says.
func (f *fakeAWS) early(operation, code string) error {
	if f.unknown[operation] == 0 {
		return nil
	}
	f.unknown[operation]--
	return &smithy.GenericAPIError{Code: code, Message: "not there yet"}
}

func (f *fakeAWS) BucketRegion(_ context.Context, b, owner string) (string, error) {
	if f.buckets[b] != "" && f.owners[b] != owner {
		return "", errors.New("another account's bucket")
	}
	return f.buckets[b], nil
}

func (f *fakeAWS) CreateBucket(_ context.Context, b, region string) error {
	f.buckets[b], f.owners[b] = region, f.account
	return f.backend.CreateBucket(b)
}

func (f *fakeAWS) BlockPublicAccess(_ context.Context, b, _, owner string) error {
	if err := f.early("BlockPublicAccess", "NoSuchBucket"); err != nil {
		return err
	}
	if f.owners[b] != owner {
		return errors.New("access denied")
	}
	f.private[b], f.public[b] = true, false
	return nil
}

func (f *fakeAWS) CheckPrivate(ctx context.Context, b, region, owner string) error {
	if err := f.early("CheckPrivate", "NoSuchBucket"); err != nil {
		return err
	}
	return f.sdk().CheckPrivate(ctx, b, region, owner)
}

func (f *fakeAWS) Vaults(ctx context.Context, b, region, owner, keys string) ([]string, error) {
	return f.sdk().Vaults(ctx, b, region, owner, keys)
}

// addBucket adds a bucket of account, private or not.
func (f *fakeAWS) addBucket(b, region, account string, private bool) {
	f.buckets[b], f.owners[b], f.private[b] = region, account, private
	f.backend.CreateBucket(b)
}

func (f *fakeAWS) EnsureUser(_ context.Context, name string) error {
	f.users[name] = true
	return nil
}

func (f *fakeAWS) PutUserPolicy(_ context.Context, user, name, doc string) error {
	if err := f.early("PutUserPolicy", "NoSuchEntity"); err != nil {
		return err
	}
	if !f.users[user] || name != "sesh" {
		return errors.New("no such user")
	}
	f.policies[user] = doc
	return nil
}

func (f *fakeAWS) HasAccessKey(_ context.Context, user, id string) (bool, error) {
	if f.listing != nil {
		return false, f.listing
	}
	return f.keys[user] > 0 && !f.dead[id], nil
}

func (f *fakeAWS) CreateAccessKey(_ context.Context, user string) (string, string, error) {
	if err := f.early("CreateAccessKey", "NoSuchEntity"); err != nil {
		return "", "", err
	}
	if f.keys[user] == 2 {
		return "", "", &iamtypes.LimitExceededException{Message: aws.String("Cannot exceed quota for AccessKeysPerUser: 2")}
	}
	f.keys[user]++
	// Made at run time, so no credential-shaped string sits in the source.
	return fmt.Sprintf("FAKEKEYID%s%d", strings.ToUpper(user[len(user)-3:]), f.keys[user]),
		fmt.Sprintf("fake-secret-%d-%d", time.Now().UnixNano(), f.keys[user]), nil
}

// setupFakeAWS replaces AWS with a fake whose S3 refuses the first
// refusals requests, as S3 does while new IAM credentials propagate. Its S3
// also checks the expected bucket owner, and answers for each bucket's
// Block Public Access settings, which gofakes3 doesn't.
func setupFakeAWS(t *testing.T, refusals int32) *fakeAWS {
	t.Helper()
	f := &fakeAWS{region: "eu-west-1", account: "111122223333", backend: s3mem.New(),
		buckets: map[string]string{}, owners: map[string]string{}, private: map[string]bool{}, public: map[string]bool{},
		users: map[string]bool{}, policies: map[string]string{}, keys: map[string]int{}, dead: map[string]bool{}, unknown: map[string]int{}}
	fake := gofakes3.New(f.backend).Server()
	var n atomic.Int32
	s3err := func(w http.ResponseWriter, status int, code string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the new access key is refused; the admin's works at once.
		admin := strings.Contains(r.Header.Get("Authorization"), "Credential=admin/")
		if !admin && n.Add(1) <= refusals {
			s3err(w, http.StatusForbidden, "InvalidAccessKeyId")
			return
		}
		if f.objects != nil && f.objects(w, r, admin) {
			return
		}
		bucket, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if o := r.Header.Get("X-Amz-Expected-Bucket-Owner"); o != "" && o != f.owners[bucket] {
			s3err(w, http.StatusForbidden, "AccessDenied")
			return
		}
		if _, ok := r.URL.Query()["publicAccessBlock"]; ok && r.Method == http.MethodGet {
			f.checks.Add(1)
			if f.public[bucket] {
				s3err(w, http.StatusNotFound, "NoSuchPublicAccessBlockConfiguration")
				return
			}
			p := f.private[bucket]
			fmt.Fprintf(w, `<PublicAccessBlockConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
				`<BlockPublicAcls>true</BlockPublicAcls><IgnorePublicAcls>%v</IgnorePublicAcls>`+
				`<BlockPublicPolicy>true</BlockPublicPolicy><RestrictPublicBuckets>%v</RestrictPublicBuckets>`+
				`</PublicAccessBlockConfiguration>`, p, p)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	oldAdmin, oldEndpoint, oldRetry := newAWSAdmin, awsCheckEndpoint, awsRetry
	t.Cleanup(func() { newAWSAdmin, awsCheckEndpoint, awsRetry = oldAdmin, oldEndpoint, oldRetry })
	newAWSAdmin = func(context.Context) (awsAdmin, error) { return f, nil }
	awsCheckEndpoint = srv.URL
	checkAllBuckets = true
	t.Cleanup(func() { checkAllBuckets = false })
	awsRetry.every, awsRetry.limit = time.Millisecond, 5*time.Second
	for _, k := range configKeys {
		t.Setenv(k.env, "")
	}
	t.Setenv("SESH_KEY", "")
	t.Setenv("SESH_VAULT", "")
	t.Setenv("SESH_HOME", t.TempDir())
	return f
}

func TestInitAWS(t *testing.T) {
	f := setupFakeAWS(t, 2)
	claudeEnv(t, false, false)
	out, _, err := runCmd(t, "init", "-aws", "my-bucket/team/x", "vault01")
	if err != nil {
		t.Fatal(err)
	}
	if f.buckets["my-bucket"] != "eu-west-1" {
		t.Errorf("bucket made in %q, want the configured region eu-west-1", f.buckets["my-bucket"])
	}
	user := awsTarget{bucket: "my-bucket", keys: "team/x/vault01"}.userName()
	if !f.users[user] || f.keys[user] != 1 {
		t.Fatalf("users %v, keys %v", f.users, f.keys)
	}
	var doc struct {
		Statement []struct {
			Action    []string
			Resource  string
			Condition map[string]map[string]string
		}
	}
	if err := json.Unmarshal([]byte(f.policies[user]), &doc); err != nil || len(doc.Statement) != 3 {
		t.Fatalf("policy %s: %v", f.policies[user], err)
	}
	if s := doc.Statement[0]; strings.Join(s.Action, ",") != "s3:GetObject,s3:PutObject" || s.Resource != "arn:aws:s3:::my-bucket/team/x/vault01/v1/*" {
		t.Errorf("object statement %+v", s)
	}
	if s := doc.Statement[1]; strings.Join(s.Action, ",") != "s3:ListBucket" || s.Resource != "arn:aws:s3:::my-bucket" ||
		s.Condition["StringLike"]["s3:prefix"] != "team/x/vault01/v1/*" {
		t.Errorf("list statement %+v", s)
	}
	if s := doc.Statement[2]; strings.Join(s.Action, ",") != "s3:GetBucketPublicAccessBlock" || s.Resource != "arn:aws:s3:::my-bucket" || s.Condition != nil {
		t.Errorf("check statement %+v", s)
	}
	if !f.private["my-bucket"] {
		t.Error("a new bucket's public access isn't blocked")
	}

	dir := filepath.Join(os.Getenv("SESH_HOME"), "vault01")
	if _, err := os.Stat(filepath.Join(dir, "key")); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "config")
	if fi, err := os.Stat(cfgFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("config: %v %v", fi, err)
	}
	t.Setenv("SESH_VAULT", "vault01")
	cfg := readConfig()
	if cfg["store"] != "s3://my-bucket/team/x/vault01" || cfg["aws_region"] != "eu-west-1" || cfg["aws_account_id"] != f.account || cfg["aws_access_key_id"] == "" || cfg["aws_secret_access_key"] == "" {
		t.Errorf("config %v", redactedCfg(cfg))
	}
	if !strings.Contains(out, cfg["store"]) {
		t.Errorf("output:\n%s", out)
	}

	// The vault's store keeps its objects under the vault's prefix.
	awsCheckEndpointForStore(t)
	st, err := openStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const obj = "v1/s/0123456789abcdef0123456789abcdef"
	if err := st.Put(context.Background(), obj, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backend.HeadObject("my-bucket", "team/x/vault01/"+obj); err != nil {
		t.Errorf("object not under the vault's prefix: %v", err)
	}

	// A pass is trusted for an hour: within it, opening the store asks
	// nothing.
	clock := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	oldNow := now
	t.Cleanup(func() { now = oldNow })
	now = func() time.Time { return clock }
	f.checks.Store(0)
	for range 3 {
		if _, err := openStore(context.Background()); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(10 * time.Minute)
	}
	if n := f.checks.Load(); n != 1 {
		t.Errorf("3 opens within the hour checked %d times, want 1", n)
	}

	// A bucket made public since is refused once the hour is up, as is one
	// that changed hands.
	f.private["my-bucket"] = false
	if _, err := openStore(context.Background()); err != nil {
		t.Errorf("openStore within the hour: %v", err)
	}
	clock = clock.Add(time.Hour)
	if _, err := openStore(context.Background()); err == nil || !strings.Contains(err.Error(), "IgnorePublicAcls, RestrictPublicBuckets off") {
		t.Errorf("openStore of a public bucket: %v", err)
	}
	// A refusal isn't remembered: fixed, the bucket passes at once.
	f.private["my-bucket"] = true
	if _, err := openStore(context.Background()); err != nil {
		t.Errorf("openStore of the fixed bucket: %v", err)
	}
	f.public["my-bucket"] = true
	clock = clock.Add(time.Hour)
	if _, err := openStore(context.Background()); err == nil || !strings.Contains(err.Error(), "no Block Public Access settings") {
		t.Errorf("openStore of a bucket without Block Public Access: %v", err)
	}
	f.private["my-bucket"], f.public["my-bucket"] = true, false
	f.owners["my-bucket"] = "444455556666"
	clock = clock.Add(time.Hour)
	if _, err := openStore(context.Background()); err == nil || !strings.Contains(err.Error(), "must belong to AWS account "+f.account) {
		t.Errorf("openStore of another account's bucket: %v", err)
	}
	if err := st.Put(context.Background(), obj, []byte("y")); err == nil {
		t.Error("Put to another account's bucket succeeded")
	}
	f.owners["my-bucket"] = f.account

	// Again, with the same store: the policy is set again, and the
	// access key kept.
	if _, _, err := runCmd(t, "init", "vault01", "-aws", "s3://my-bucket/team/x/"); err != nil {
		t.Fatal(err)
	}
	if f.keys[user] != 1 {
		t.Errorf("a second init made another access key: %d", f.keys[user])
	}

	// The default vault, in the same bucket, gets its own user.
	t.Setenv("SESH_VAULT", "")
	claudeEnv(t, true, false)
	out, _, err = runCmd(t, "init", "-aws", "my-bucket")
	if err != nil {
		t.Fatal(err)
	}
	if !f.users[awsTarget{bucket: "my-bucket", keys: "default"}.userName()] || readConfig()["store"] != "s3://my-bucket/default" {
		t.Errorf("default vault: users %v, store %q", f.users, readConfig()["store"])
	}
	for _, v := range readConfig() {
		if len(v) > 8 && strings.Contains(out, v) && !strings.HasPrefix(v, "s3://") && v != "eu-west-1" {
			t.Errorf("init inside Claude Code printed a setting:\n%s", out)
		}
	}
	key, _ := os.ReadFile(filepath.Join(os.Getenv("SESH_HOME"), "default", "key"))
	if strings.Contains(out, strings.TrimSpace(string(key))) {
		t.Error("init inside Claude Code printed the key")
	}
}

// awsCheckEndpointForStore points the vault's store at the fake S3 too.
func awsCheckEndpointForStore(t *testing.T) {
	t.Setenv("SESH_AWS_ENDPOINT_URL_S3", awsCheckEndpoint)
	t.Setenv("SESH_S3_PATH_STYLE", "1")
}

func redactedCfg(cfg map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range cfg {
		if strings.Contains(k, "secret") {
			v = "…"
		}
		out[k] = v
	}
	return out
}

func TestInitAWSRefusals(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	f.addBucket("theirs", "us-west-2", f.account, true)
	f.addBucket("public", "us-west-2", f.account, false)
	f.addBucket("other-account", "us-west-2", "444455556666", true)
	for _, args := range [][]string{
		{"init", "-aws", "theirs", "-region", "eu-central-1"}, // in another region
		{"init", "-aws", "public"},
		{"init", "-aws", "other-account"},
		{"init", "-aws", "Bad_Bucket"},
		{"init", "-aws", "ok-bucket/../x"},
		{"init", "-aws", "ok-bucket/a/./x"},
		{"init", "-aws", "ok-bucket/default/v1"}, // where the vault default keeps its objects
		{"init", "-aws", "ok-bucket", "v1"},
		{"init", "-aws", "ok-bucket", "-store", "file:///tmp/x"},
		{"init", "-region", "us-west-2"},
		{"init", "Vault"},
		{"init", "a", "b"[:1] + "/"},
	} {
		if _, _, err := runCmd(t, args...); err == nil {
			t.Errorf("sesh %s succeeded", strings.Join(args, " "))
		}
	}
	if len(f.users) != 0 {
		t.Errorf("a refused init made users: %v", f.users)
	}

	// An existing bucket keeps its region.
	if _, _, err := runCmd(t, "init", "-aws", "theirs"); err != nil {
		t.Fatal(err)
	}
	if readConfig()["aws_region"] != "us-west-2" {
		t.Errorf("region %q, want the bucket's", readConfig()["aws_region"])
	}

	// Nothing is made in AWS for a vault whose key can't be kept here.
	f1 := setupFakeAWS(t, 0)
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone", "vault"), vaultDir()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket"); err == nil || !strings.Contains(err.Error(), "can't write the vault's settings") {
		t.Errorf("init with a folder it can't write: %v", err)
	}
	if len(f1.buckets)+len(f1.users) != 0 {
		t.Errorf("it made buckets %v and users %v", f1.buckets, f1.users)
	}
	if _, err := os.Lstat(vaultDir()); err != nil {
		t.Errorf("it removed the vault's folder: %v", err)
	}

	// S3 that never accepts the new credentials fails init, but keeps them.
	f2 := setupFakeAWS(t, 1<<30)
	awsRetry.limit = 20 * time.Millisecond
	_, _, err := runCmd(t, "init", "-aws", "slow-bucket")
	if err == nil || !strings.Contains(err.Error(), "credentials can't use s3://slow-bucket/default") {
		t.Fatalf("init with refused credentials: %v", err)
	}
	if readSettings(newConfigPath())["aws_access_key_id"] == "" || f2.keys[awsTarget{bucket: "slow-bucket", keys: "default"}.userName()] != 1 {
		t.Error("credentials lost after a failed check")
	}

	// So does a bucket whose public access settings they may not read: every
	// command would refuse it.
	f3 := setupFakeAWS(t, 0)
	awsRetry.limit = 20 * time.Millisecond
	f3.objects = func(w http.ResponseWriter, r *http.Request, admin bool) bool {
		if admin || !r.URL.Query().Has("publicAccessBlock") {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
		return true
	}
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket"); err == nil || !strings.Contains(err.Error(), "can't check that bucket my-bucket") {
		t.Errorf("init with a bucket the vault's user can't check: %v", err)
	}
}

// A vault keeps the storage it has until its new one passes the check, and the
// next run there uses the access key that the failed one made.
func TestInitAWSKeepsStorageUntilChecked(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	broken := true
	f.objects = func(w http.ResponseWriter, r *http.Request, admin bool) bool {
		if admin || !broken || r.Method != http.MethodPut {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>not authorized to perform: kms:GenerateDataKey</Message></Error>`)
		return true
	}
	fails := func() string {
		t.Helper()
		_, _, err := runCmd(t, "init", "-aws", "corp")
		if err == nil {
			t.Fatal("init succeeded with a KMS key that the vault may not use")
		}
		return err.Error()
	}
	user := awsTarget{bucket: "corp", keys: "default"}.userName()

	// A first setup that fails leaves no storage behind.
	if err := fails(); strings.Contains(err, "still uses") {
		t.Errorf("a vault without storage: %s", err)
	}
	if out := mustInit(t); !strings.Contains(out, "This storage is a folder") {
		t.Errorf("plain init after a failed init -aws printed:\n%s", out)
	}

	before := readConfig()
	before["redact"] = "off"
	if err := writeConfig(before); err != nil {
		t.Fatal(err)
	}
	if err := fails(); !strings.Contains(err, "The vault still uses "+before["store"]) {
		t.Errorf("a vault with storage: %s", err)
	}
	if cfg := readConfig(); !maps.Equal(cfg, before) {
		t.Errorf("a failed init changed the config to %v", redactedCfg(cfg))
	}

	broken = false
	if out := mustInit(t, "-aws", "corp"); !strings.Contains(out, "they stay in "+before["store"]) {
		t.Errorf("init doesn't say where the sessions are:\n%s", out)
	}
	cfg := readConfig()
	if cfg["store"] != "s3://corp/default" || cfg["redact"] != "off" || f.keys[user] != 1 {
		t.Errorf("once the bucket worked: config %v, %d access keys", redactedCfg(cfg), f.keys[user])
	}
	if _, err := os.Stat(newConfigPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the new settings are still in %s", newConfigPath())
	}

	// The key that replaces a dead one isn't lost either.
	f.dead[cfg["aws_access_key_id"]], broken = true, true
	for range 2 {
		if err := fails(); strings.Contains(err, "still uses") {
			t.Errorf("init of the storage it has: %s", err)
		}
	}
	broken = false
	mustInit(t, "-aws", "corp")
	if f.keys[user] != 2 || readConfig()["aws_access_key_id"] == cfg["aws_access_key_id"] {
		t.Errorf("after a dead key was replaced: %d access keys made, want 2", f.keys[user])
	}

	// What failed elsewhere doesn't cost the vault the key it has here.
	broken = true
	if _, _, err := runCmd(t, "init", "-aws", "other"); err == nil {
		t.Fatal("init succeeded with a KMS key that the vault may not use")
	}
	broken = false
	mustInit(t, "-aws", "corp")
	if f.keys[user] != 2 {
		t.Errorf("after a failed init elsewhere: %d access keys made, want 2", f.keys[user])
	}
}

// Opening a store ends with its context: the hook holds a lock meanwhile,
// and an S3 that never answers the public access check would keep it.
func TestOpenStoreEndsWithItsContext(t *testing.T) {
	setupFakeAWS(t, 0)
	ended := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-ended }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(ended) })
	t.Setenv("SESH_STORE", "s3://my-bucket/default")
	t.Setenv("SESH_AWS_ACCESS_KEY_ID", "id")
	t.Setenv("SESH_AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("SESH_AWS_ENDPOINT_URL_S3", srv.URL)
	t.Setenv("SESH_S3_PATH_STYLE", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := openStore(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("openStore: %v, want its deadline", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("openStore ran on past its context")
	}
}

// The vault's name ends its place in the bucket, once: the storage that sesh
// status shows means that place too.
func TestParseAWSTarget(t *testing.T) {
	for _, c := range []struct{ arg, vault, want string }{
		{"notes", "default", "s3://notes/default"},
		{"notes/team", "default", "s3://notes/team/default"},
		{"s3://notes/default", "default", "s3://notes/default"},
		{"s3://notes/team/default/", "default", "s3://notes/team/default"},
		{"notes/default", "work", "s3://notes/default/work"},
		{"notes/my-default", "default", "s3://notes/my-default/default"},
		{"s3://notes/old", "renamed", "s3://notes/old"}, // where the vault is now
	} {
		if got, err := parseAWSTarget(c.arg, c.vault, "s3://notes/old"); err != nil || got.storeURL() != c.want {
			t.Errorf("-aws %s %s: %s, %v; want %s", c.arg, c.vault, got.storeURL(), err, c.want)
		}
	}
}

// Every vault has its own IAM user, also where bucket, prefix and vault read
// the same once joined, or differ only in case, which IAM ignores.
func TestAWSUserName(t *testing.T) {
	seen := map[string]awsTarget{}
	for _, v := range []awsTarget{
		{bucket: strings.Repeat("b", 63), keys: "some/prefix/" + strings.Repeat("v", 32)},
		{bucket: "team", keys: "notes/default"},
		{bucket: "team-notes", keys: "default"},
		{bucket: "team", keys: "Notes/default"},
		{bucket: "team", keys: "x/a-b"},
		{bucket: "team", keys: "x-a/b"},
	} {
		n := v.userName()
		if len(n) > 64 || !strings.HasPrefix(n, "sesh-"+v.keys[strings.LastIndex(v.keys, "/")+1:]+"-") {
			t.Errorf("%+v: user name %q (%d)", v, n, len(n))
		}
		if o, dup := seen[strings.ToLower(n)]; dup {
			t.Errorf("%+v and %+v share the IAM user %s", v, o, n)
		}
		seen[strings.ToLower(n)] = v
	}
}

// A second device that runs init -aws, instead of copying the vault's folder,
// has a key of its own. It is refused, also while the vault is still empty,
// and nothing changes: there would be two vaults in one place, each hidden
// from the other's device.
func TestInitAWSSecondDevice(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket"); err != nil {
		t.Fatal(err)
	}
	first, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	mark := "default/" + setupMark + first.ID()
	if _, err := f.backend.HeadObject("my-bucket", mark); err != nil {
		t.Errorf("init left no mark: %v", err)
	}
	user := awsTarget{bucket: "my-bucket", keys: "default"}.userName()

	second := t.TempDir()
	t.Setenv("SESH_HOME", second)
	refused := func(when string) {
		t.Helper()
		f.policies[user] = "as it was"
		_, _, err := runCmd(t, "init", "-aws", "my-bucket")
		if err == nil || !strings.Contains(err.Error(), "already is a vault") || !strings.Contains(err.Error(), "copy the folder "+vaultDir()) ||
			strings.Contains(err.Error(), "its own") {
			t.Errorf("init on a second device, %s: %v", when, err)
		}
		if left, _ := os.ReadDir(second); len(left) != 0 {
			t.Errorf("a refused init, %s, left %v", when, left)
		}
		if f.keys[user] != 1 || f.policies[user] != "as it was" {
			t.Errorf("a refused init, %s, changed the vault's user", when)
		}
	}
	refused("with the vault empty")
	// Sessions show it too, without the mark of a first init that failed late.
	if _, err := f.backend.DeleteObject("my-bucket", mark); err != nil {
		t.Fatal(err)
	}
	entry := first.EntryName("some-session")
	if _, err := f.backend.PutObject("my-bucket", "default/"+entry, nil, strings.NewReader("x"), 1, nil); err != nil {
		t.Fatal(err)
	}
	refused("with a session saved")

	// A device with a vault of its own must not copy that folder over it.
	t.Setenv("SESH_HOME", t.TempDir())
	mustInit(t)
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket"); err == nil || !strings.Contains(err.Error(), "already is a vault") ||
		!strings.Contains(err.Error(), "a vault of its own in "+vaultDir()+". Move that folder away first") {
		t.Errorf("init on a second device with its own vault: %v", err)
	}
	t.Setenv("SESH_HOME", second)

	// The vault's place, given without its name, isn't where a new one goes.
	if _, _, err := runCmd(t, "init", "-aws", "s3://my-bucket/default", "-key", first.Key.String(), "laptop"); err == nil ||
		!strings.Contains(err.Error(), "s3://my-bucket/default already is a vault. To use it here, add its name, default,") {
		t.Errorf("init in the place of a vault with another name: %v", err)
	}

	// What the refusal suggests works: the vault's key, or another name.
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket", "-key", first.Key.String()); err != nil {
		t.Errorf("init -key on a second device: %v", err)
	}
	if v, _ := loadVault(); v == nil || v.Key != first.Key {
		t.Error("init -key didn't keep the key")
	}
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket", "laptop"); err != nil {
		t.Errorf("init of another vault in the bucket: %v", err)
	}
}

// An access key deleted or turned off in IAM is replaced.
func TestInitAWSReplacesDeadKey(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	run := func() (key, out string) {
		t.Helper()
		out, _, err := runCmd(t, "init", "-aws", "my-bucket")
		if err != nil {
			t.Fatal(err)
		}
		return readConfig()["aws_access_key_id"], out
	}
	first, _ := run()
	// Credentials that may not list keys can't tell, and the key stays.
	f.dead[first], f.listing = true, errors.New("access denied")
	if same, _ := run(); same != first {
		t.Error("init replaced a key it couldn't check")
	}
	f.listing = nil
	next, out := run()
	if next == first || !strings.Contains(out, "gets a new one") || !strings.Contains(out, "sesh env again") {
		t.Errorf("init with a dead access key: kept %v, printed\n%s", next == first, out)
	}
	if same, out := run(); same != next || strings.Contains(out, "gets a new one") {
		t.Error("init replaced a key that works")
	}
}

// A vault in a bucket made by hand gets an IAM user of its own, and stays
// where it is, however its place was written.
func TestInitAWSInPlace(t *testing.T) {
	for _, slash := range []string{"", "/"} {
		f := setupFakeAWS(t, 0)
		claudeEnv(t, false, false)
		f.addBucket("mine", f.region, f.account, true)
		byHand := map[string]string{
			"SESH_AWS_ACCESS_KEY_ID": "id", "SESH_AWS_SECRET_ACCESS_KEY": "made-up", "SESH_AWS_REGION": f.region,
			"SESH_AWS_ENDPOINT_URL_S3": awsCheckEndpoint, "SESH_S3_PATH_STYLE": "1",
		}
		for k, v := range byHand {
			t.Setenv(k, v)
		}
		mustInit(t, "-store", "s3://mine/team"+slash)
		for k := range byHand {
			t.Setenv(k, "")
		}
		out := mustInit(t, "-aws", "mine/team")
		if storeURL() != "s3://mine/team" || strings.Contains(out, "gets a new one") || strings.Contains(out, "Sessions saved so far") {
			t.Errorf("init -aws for s3://mine/team%s: store %s, printed\n%s", slash, storeURL(), out)
		}
	}
}

// AWS allows a user two access keys. A third device that asks for one is told
// what to do, and nothing is left on it.
func TestInitAWSKeyLimit(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket"); err != nil {
		t.Fatal(err)
	}
	v, _ := loadVault()
	for device, wantErr := range []string{"", "already has two access keys"} {
		home := t.TempDir()
		t.Setenv("SESH_HOME", home)
		_, _, err := runCmd(t, "init", "-aws", "my-bucket", "-key", v.Key.String())
		if wantErr == "" {
			if err != nil {
				t.Fatalf("device %d: %v", device+2, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), wantErr) || !strings.Contains(err.Error(), vaultDir()) {
			t.Errorf("device %d: %v", device+2, err)
		}
		if _, err := os.Stat(keyPath()); err == nil {
			t.Error("a failed init left a key")
		}
	}
	if n := f.keys[awsTarget{bucket: "my-bucket", keys: "default"}.userName()]; n != 2 {
		t.Errorf("%d access keys", n)
	}
}

// AWS may not know a bucket or user it made a moment before: init asks again.
func TestInitAWSWaitsForWhatItMade(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	f.unknown = map[string]int{"BlockPublicAccess": 2, "CheckPrivate": 2, "PutUserPolicy": 2, "CreateAccessKey": 2}
	out, _, err := runCmd(t, "init", "-aws", "my-bucket")
	if err != nil {
		t.Fatal(err)
	}
	for op, left := range f.unknown {
		if left != 0 {
			t.Errorf("%s was asked too rarely", op)
		}
	}
	if n := strings.Count(out, "Waiting up to 5s for AWS to know bucket my-bucket everywhere."); n != 2 {
		t.Errorf("init said %d times that it waits for the bucket, want once for each of 2 requests:\n%s", n, out)
	}
	// The last message on access comes once it was checked.
	if !strings.Contains(out, "can read and write s3://my-bucket/default") {
		t.Errorf("init printed:\n%s", out)
	}

	setupFakeAWS(t, 1<<30)
	awsRetry.limit = 20 * time.Millisecond
	if out, _, err := runCmd(t, "init", "-aws", "slow-bucket"); err == nil || strings.Contains(out, "can read and write") {
		t.Errorf("init with an access key that never works: %v, printed\n%s", err, out)
	}
}

// A bucket whose KMS key the vault's user may not use lists fine, but takes
// no object. init finds out, and says which permission is missing at once.
func TestInitAWSWithoutKMSPermission(t *testing.T) {
	f := setupFakeAWS(t, 0)
	claudeEnv(t, false, false)
	f.objects = func(w http.ResponseWriter, r *http.Request, admin bool) bool {
		if admin || r.Method != http.MethodPut {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>User: x is not authorized to perform: kms:GenerateDataKey on resource: y</Message></Error>`)
		return true
	}
	awsRetry.every, awsRetry.limit = 3*time.Second, 3*time.Second
	start := time.Now()
	_, _, err := runCmd(t, "init", "-aws", "my-bucket")
	if d := time.Since(start); d >= awsRetry.every {
		t.Errorf("init waited %v for a permission that waiting doesn't give", d)
	}
	if err == nil || !strings.Contains(err.Error(), "KMS key") || !strings.Contains(err.Error(), "kms:Decrypt") ||
		!strings.Contains(err.Error(), awsTarget{bucket: "my-bucket", keys: "default"}.userName()) {
		t.Errorf("init with a KMS key the vault's user may not use: %v", err)
	}
}
