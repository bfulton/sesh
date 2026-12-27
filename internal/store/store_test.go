package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

const name = "v1/s/0123456789abcdef0123456789abcdef"

// Exercise checks the behavior every Store must have.
func Exercise(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Get(ctx, name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get before Put: err = %v, want ErrNotFound", err)
	}
	for _, data := range [][]byte{[]byte("first"), bytes.Repeat([]byte{0, 255}, 1<<16)} {
		if err := s.Put(ctx, name, data); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("Get returned %d bytes, want %d", len(got), len(data))
		}
	}
	for _, n := range []string{"v1/c/aa/1", "v1/c/aa/2", "v1/c/bb/1"} {
		if err := s.Put(ctx, n, []byte(n)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.List(ctx, "v1/c/aa/")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"v1/c/aa/1", "v1/c/aa/2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("List = %v, want %v", got, want)
	}
	for _, bad := range []string{"../../etc/passwd", "v1/S/x", "/v1/x", "v1//x", ""} {
		if err := s.Put(ctx, bad, nil); err == nil {
			t.Errorf("Put accepted invalid name %q", bad)
		}
	}
}

func TestDir(t *testing.T) {
	Exercise(t, &Dir{Root: t.TempDir()})
	// The folder can be a link, such as to a bigger disk.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skip(err)
	}
	Exercise(t, &Dir{Root: link})

	// What else is in it doesn't matter, such as on a disk of its own.
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "lost+found"), 0)
	os.Mkdir(filepath.Join(root, "caf\xe9"), 0o755) // no UTF-8, which macOS doesn't take
	Exercise(t, &Dir{Root: root})
}

// What answers in place of a sesh server, such as the login page of a proxy in
// front of it, isn't taken for one: a save would look done.
func TestRemoteAnsweredByAnother(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case answer == "a redirect" && r.URL.Path != "/login":
			http.Redirect(w, r, "/login", http.StatusFound)
		case answer != "nothing":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, "<html>\nSign in\n</html>\n")
		}
	}))
	defer srv.Close()
	s, err := NewRemote(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for a, want := range map[string]string{
		"a page":     "no sesh server answers there",
		"a redirect": "302 Found to " + srv.URL + ": use the address where the server itself answers",
	} {
		answer = a
		_, getErr := s.Get(ctx, name)
		_, listErr := s.List(ctx, "v1/c/aa/")
		for what, err := range map[string]error{"Put": s.Put(ctx, name, []byte("x")), "Get": getErr, "List": listErr} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s answered by %s: %v, want %q", what, a, err, want)
			}
		}
	}
	answer = "nothing" // with status 200
	if err := s.Put(ctx, name, []byte("x")); err == nil {
		t.Error("Put answered by nothing succeeded")
	}
}

// Anyone may read an archive, and its server can be that of whoever shared it,
// so that request goes without the vault's token.
func TestRemoteToken(t *testing.T) {
	with := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		with[r.Method+" "+r.URL.Path] = r.Header.Get("Authorization") == "Bearer token"
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	s, err := NewRemote(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.Token = "token"
	ctx := t.Context()
	_, err1 := s.Get(ctx, name)
	_, err2 := s.Get(ctx, "v1/c/aa/1")
	_, err3 := s.List(ctx, "v1/c/aa/")
	if err := errors.Join(s.Put(ctx, name, nil), err1, err2, err3); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"PUT /v1/o/" + name: true, "GET /v1/o/" + name: false, "GET /v1/o/v1/c/aa/1": true, "GET /v1/list": true}
	if !reflect.DeepEqual(with, want) {
		t.Errorf("requests with the token: %v, want %v", with, want)
	}
	if s.Client.Timeout != 0 {
		t.Errorf("a request ends after %v, however large the archive", s.Client.Timeout)
	}
}

func TestS3(t *testing.T) {
	backend := s3mem.New()
	srv := httptest.NewServer(gofakes3.New(backend).Server())
	defer srv.Close()
	if err := backend.CreateBucket("sesh-test"); err != nil {
		t.Fatal(err)
	}
	client := s3.New(s3.Options{
		Region:       "auto",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
	})
	Exercise(t, &S3{Client: client, Bucket: "sesh-test", Prefix: "team"})
	if _, err := backend.HeadObject("sesh-test", "team/"+name); err != nil {
		t.Errorf("object not at expected key: %v", err)
	}
}

// S3 lists 1,000 objects at a time. List returns them all.
func TestS3ListsEveryPage(t *testing.T) {
	backend := s3mem.New()
	fake := gofakes3.New(backend).Server()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("list-type") {
			q.Set("max-keys", "2")
			r.URL.RawQuery = q.Encode()
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	if err := backend.CreateBucket("sesh-test"); err != nil {
		t.Fatal(err)
	}
	s, err := NewS3("sesh-test", "team", S3Config{AccessKeyID: "id", SecretAccessKey: "secret", Endpoint: srv.URL, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := s.Put(t.Context(), fmt.Sprintf("v1/c/aa/%d", i), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.List(t.Context(), "v1/c/aa/"); err != nil || len(got) != 5 {
		t.Errorf("List = %v, %v; want 5 names", got, err)
	}
}

// Every request names the account that must own the bucket, and temporary
// credentials go with their token.
func TestS3RequestsNameTheOwner(t *testing.T) {
	backend := s3mem.New()
	fake := gofakes3.New(backend).Server()
	asked := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		what := r.Method
		if r.URL.Query().Has("list-type") {
			what = "LIST"
		}
		asked[what] = true
		if owner := r.Header.Get("X-Amz-Expected-Bucket-Owner"); owner != "123456789012" {
			t.Errorf("%s names the owner %q", what, owner)
		}
		if r.Header.Get("X-Amz-Security-Token") != "session" {
			t.Errorf("%s goes without the session token", what)
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	if err := backend.CreateBucket("sesh-test"); err != nil {
		t.Fatal(err)
	}
	s, err := NewS3("sesh-test", "team", S3Config{AccessKeyID: "id", SecretAccessKey: "secret", SessionToken: "session",
		AccountID: "123456789012", Endpoint: srv.URL, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	Exercise(t, s)
	if len(asked) != 3 {
		t.Errorf("asked %v", asked)
	}
}

// S3 denies access to a missing object, instead of saying it is missing, to
// credentials that can't list the whole bucket, such as those of sesh init
// -aws. Get still tells a missing object from one it can't read.
func TestS3MissingObjectDenied(t *testing.T) {
	backend := s3mem.New()
	fake := gofakes3.New(backend).Server()
	const secret = "v1/s/ffffffffffffffffffffffffffffffff"
	var denyList bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := r.URL.Query().Has("list-type")
		_, missing := backend.HeadObject("sesh-test", strings.TrimPrefix(r.URL.Path, "/sesh-test/"))
		if list && denyList || r.Method == http.MethodGet && !list && (missing != nil || strings.HasSuffix(r.URL.Path, secret)) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>")
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	if err := backend.CreateBucket("sesh-test"); err != nil {
		t.Fatal(err)
	}
	s, err := NewS3("sesh-test", "team", S3Config{AccessKeyID: "id", SecretAccessKey: "secret", Endpoint: srv.URL, PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	Exercise(t, s)

	ctx := context.Background()
	if err := s.Put(ctx, secret, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, secret); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Get of an object it can't read: err = %v, want access denied", err)
	}
	denyList = true
	if _, err := s.Get(ctx, "v1/s/00000000000000000000000000000000"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Get with credentials that can't list: err = %v, want access denied", err)
	}
}

func TestOpen(t *testing.T) {
	for _, u := range []string{"file:///tmp/x", "file://localhost/tmp/x"} {
		if s, err := Open(u, S3Config{}); err != nil || s.(*Dir).Root != "/tmp/x" {
			t.Errorf("Open(%s): %v %v", u, s, err)
		}
	}
	if s, err := Open("https://sesh.example/", S3Config{}); err != nil || s.(*Remote).Base.Host != "sesh.example" {
		t.Errorf("https URL: %v %v", s, err)
	}
	for _, bad := range []string{"file://", "s3://", "ftp://x", "nope",
		// Each would be another folder than the one it seems to name.
		"file://~/sesh", "file://var/sesh", "file:///tmp/a#b", "file:///tmp/a?b", "file:sesh"} {
		if s, err := Open(bad, S3Config{}); err == nil {
			t.Errorf("Open(%q) = %+v", bad, s)
		}
	}
}

func TestFileURL(t *testing.T) {
	for _, dir := range []string{"/tmp/x", "/home/100% al#ice?/.sesh/default/store", "/ü/a b/@:"} {
		s, err := Open(FileURL(dir), S3Config{})
		if err != nil || s.(*Dir).Root != dir {
			t.Errorf("Open(FileURL(%q) = %q) = %+v, %v", dir, FileURL(dir), s, err)
		}
	}
}

// A store's URL can hold a password, which is never shown.
func TestURLsAreShownWithoutPasswords(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:pass@h.example/x": "https://…@h.example/x",
		"https://user:p@ss@h.example":   "https://…@h.example",
		"https://h.example/x@y":         "https://h.example/x@y",
		"s3://bucket/pre@fix":           "s3://bucket/pre@fix",
		"file:///home/me@work/store":    "file:///home/me@work/store",
		"nope":                          "nope",
	} {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"ftp://user:hunter2@h", "https://user:hunter2@h:port", "https://user:hunter2@h/%zz", "https://user:hunter2 @h"} {
		if _, err := Open(bad, S3Config{}); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Open(%q): %v", bad, err)
		}
	}
}

// An AWS bucket has a region, and there is no guessing it. Stores with an
// endpoint of their own often have none.
func TestS3Region(t *testing.T) {
	c := S3Config{AccessKeyID: "id", SecretAccessKey: "secret"}
	if _, err := NewS3("b", "", c); err == nil || !strings.Contains(err.Error(), "SESH_AWS_REGION") || !strings.Contains(err.Error(), "SESH_AWS_ENDPOINT_URL_S3") {
		t.Errorf("no region and no endpoint: %v", err)
	}
	c.Endpoint = "https://account.r2.cloudflarestorage.com"
	if s, err := NewS3("b", "", c); err != nil || s.Client.Options().Region != "auto" {
		t.Errorf("an endpoint and no region: %v", err)
	}
	c.Endpoint, c.Region = "", "eu-west-1"
	if s, err := NewS3("b", "", c); err != nil || s.Client.Options().Region != "eu-west-1" {
		t.Errorf("a region and no endpoint: %v", err)
	}
}

// NewS3 uses the config it is given, and none of the AWS_ variables and
// files other tools share.
func TestNewS3UsesItsConfig(t *testing.T) {
	backend := s3mem.New()
	srv := httptest.NewServer(gofakes3.New(backend).Server())
	defer srv.Close()
	if err := backend.CreateBucket("sesh-test"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "aws-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://aws.invalid")
	if _, err := NewS3("sesh-test", "team", S3Config{}); err == nil {
		t.Fatal("NewS3 used the AWS_ variables")
	}

	c := S3Config{AccessKeyID: "sesh-id", SecretAccessKey: "sesh-secret", Endpoint: srv.URL, PathStyle: true}
	s, err := NewS3("sesh-test", "/team/", c)
	if err != nil {
		t.Fatal(err)
	}
	o := s.Client.Options()
	creds, err := o.Credentials.Retrieve(context.Background())
	if err != nil || creds.AccessKeyID != "sesh-id" || creds.SecretAccessKey != "sesh-secret" {
		t.Errorf("credentials %q, %v; want sesh-id", creds.AccessKeyID, err)
	}
	if o.Region != "auto" || aws.ToString(o.BaseEndpoint) != srv.URL || !o.UsePathStyle {
		t.Errorf("region %q, endpoint %q, path style %v", o.Region, aws.ToString(o.BaseEndpoint), o.UsePathStyle)
	}
	Exercise(t, s)
	if _, err := backend.HeadObject("sesh-test", "team/"+name); err != nil {
		t.Errorf("object not at expected key: %v", err)
	}

	c.Region = "us-west-2"
	if s, _ := NewS3("sesh-test", "", c); s.Client.Options().Region != "us-west-2" {
		t.Errorf("Region ignored")
	}
	c.SecretAccessKey = ""
	if _, err := NewS3("sesh-test", "", c); err == nil {
		t.Error("NewS3 accepted an access key ID without its secret")
	}
}
