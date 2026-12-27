package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

// sdkAdminAt returns an sdkAdmin whose requests go to handler.
func sdkAdminAt(t *testing.T, region string, handler http.HandlerFunc) *sdkAdmin {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &sdkAdmin{pathStyle: true, cfg: aws.Config{
		Region:       region,
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
		BaseEndpoint: aws.String(srv.URL),
	}}
}

// The region of a bucket comes from S3's answer to HEAD: a 301, or a 400 for
// regions launched after March 20, 2019, names it, and is asked again there;
// 404 means there is no bucket; 403 that it is someone else's.
func TestSDKBucketRegion(t *testing.T) {
	ctx := context.Background()
	// Each request's region is in its signature's credential scope.
	signed := func(r *http.Request) string {
		_, after, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
		parts := strings.Split(after, "/")
		if len(parts) < 3 {
			return ""
		}
		return parts[2]
	}
	var asked []string
	a := sdkAdminAt(t, "", func(w http.ResponseWriter, r *http.Request) {
		region := signed(r)
		asked = append(asked, r.URL.Path+"@"+region)
		if r.Header.Get("X-Amz-Expected-Bucket-Owner") != "111122223333" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/elsewhere":
			w.Header().Set("X-Amz-Bucket-Region", "ap-south-1")
			if region != "ap-south-1" {
				w.WriteHeader(http.StatusMovedPermanently)
			}
		case "/newer":
			w.Header().Set("X-Amz-Bucket-Region", "eu-south-1")
			if region != "eu-south-1" {
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/newer-theirs":
			w.Header().Set("X-Amz-Bucket-Region", "eu-south-1")
			w.WriteHeader(map[bool]int{true: http.StatusForbidden, false: http.StatusBadRequest}[region == "eu-south-1"])
		case "/here":
			w.Header().Set("X-Amz-Bucket-Region", "us-east-1")
		case "/theirs":
			w.Header().Set("X-Amz-Bucket-Region", "us-east-1")
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for _, c := range []struct{ bucket, want, err string }{
		{"elsewhere", "ap-south-1", ""},
		{"newer", "eu-south-1", ""},
		{"newer-theirs", "", "not in your AWS account 111122223333"},
		{"here", "us-east-1", ""},
		{"none", "", ""},
		{"theirs", "", "not in your AWS account 111122223333"},
	} {
		got, err := a.BucketRegion(ctx, c.bucket, "111122223333")
		if got != c.want || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("BucketRegion(%s) = %q, %v; want %q, %q", c.bucket, got, err, c.want, c.err)
		}
	}
	if strings.Join(asked[:2], " ") != "/elsewhere@us-east-1 /elsewhere@ap-south-1" {
		t.Errorf("asked %v", asked)
	}
}

func TestSDKCreateBucket(t *testing.T) {
	var bodies, namespaces []string
	a := sdkAdminAt(t, "us-east-1", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(b))
		namespaces = append(namespaces, r.Header.Get("X-Amz-Bucket-Namespace"))
	})
	ctx := context.Background()
	if err := a.CreateBucket(ctx, "b1", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateBucket(ctx, "b2", "eu-west-1"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bodies[0], "LocationConstraint") || !strings.HasPrefix(bodies[0], "PUT /b1") {
		t.Errorf("us-east-1: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], "<LocationConstraint>eu-west-1</LocationConstraint>") {
		t.Errorf("eu-west-1: %s", bodies[1])
	}
	// A name in the account's regional namespace ends in -an, and is made
	// there only.
	if err := a.CreateBucket(ctx, "b3-111122223333-us-east-1-an", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(namespaces, ","); got != ",,account-regional" {
		t.Errorf("bucket namespaces asked for: %q", got)
	}
}

// The vaults in a place are those that sesh init -aws marked there, or that
// hold sessions.
func TestSDKVaults(t *testing.T) {
	f := setupFakeAWS(t, 0)
	f.addBucket("b", "us-east-1", f.account, true)
	for _, key := range []string{"x/v1/check/aaaa", "x/v1/c/aaaa/1", "x/v1/c/bbbb/1", "x/v1/c/bbbb/2", "x/v1/s/cccc", "x/y/v1/c/dddd/1", "v1/check/eeee"} {
		if _, err := f.backend.PutObject("b", key, nil, strings.NewReader(""), 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	for keys, want := range map[string]string{"x": "aaaa aaaa bbbb", "x/y": "dddd", "z": ""} {
		ids, err := f.sdk().Vaults(context.Background(), "b", "us-east-1", f.account, keys)
		if got := strings.Join(ids, " "); err != nil || got != want {
			t.Errorf("vaults at %s: %q, %v; want %q", keys, got, err, want)
		}
	}
	if _, err := f.sdk().Vaults(context.Background(), "b", "us-east-1", "444455556666", "x"); err == nil {
		t.Error("listed a bucket of another account")
	}
}

// An IAM user that exists already is fine; the access key comes back.
func TestSDKIAM(t *testing.T) {
	var actions []string
	a := sdkAdminAt(t, "", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		act := r.Form.Get("Action")
		actions = append(actions, act+":"+r.Form.Get("UserName")+":"+r.Form.Get("Path"))
		w.Header().Set("Content-Type", "text/xml")
		switch act {
		case "CreateUser":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `<ErrorResponse><Error><Type>Sender</Type><Code>EntityAlreadyExists</Code><Message>exists</Message></Error><RequestId>1</RequestId></ErrorResponse>`)
		case "PutUserPolicy":
			if doc, _ := url.QueryUnescape(r.Form.Get("PolicyDocument")); !strings.Contains(doc, "s3:GetObject") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, `<PutUserPolicyResponse><ResponseMetadata><RequestId>2</RequestId></ResponseMetadata></PutUserPolicyResponse>`)
		case "ListAccessKeys":
			io.WriteString(w, `<ListAccessKeysResponse><ListAccessKeysResult><IsTruncated>false</IsTruncated><AccessKeyMetadata>`+
				`<member><UserName>u</UserName><AccessKeyId>off-id</AccessKeyId><Status>Inactive</Status></member>`+
				`<member><UserName>u</UserName><AccessKeyId>made-id</AccessKeyId><Status>Active</Status></member>`+
				`</AccessKeyMetadata></ListAccessKeysResult></ListAccessKeysResponse>`)
		case "CreateAccessKey":
			if r.Form.Get("UserName") == "full" {
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `<ErrorResponse><Error><Type>Sender</Type><Code>LimitExceeded</Code><Message>Cannot exceed quota for AccessKeysPerUser: 2</Message></Error><RequestId>3</RequestId></ErrorResponse>`)
				return
			}
			io.WriteString(w, `<CreateAccessKeyResponse><CreateAccessKeyResult><AccessKey><UserName>u</UserName><AccessKeyId>made-id</AccessKeyId><Status>Active</Status><SecretAccessKey>made-secret</SecretAccessKey></AccessKey></CreateAccessKeyResult></CreateAccessKeyResponse>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	ctx := context.Background()
	if err := a.EnsureUser(ctx, "sesh-b-v"); err != nil {
		t.Fatalf("EnsureUser of an existing user: %v", err)
	}
	if err := a.PutUserPolicy(ctx, "sesh-b-v", "sesh", awsTarget{bucket: "b", keys: "v"}.policy("aws")); err != nil {
		t.Fatal(err)
	}
	id, secret, err := a.CreateAccessKey(ctx, "sesh-b-v")
	if err != nil || id != "made-id" || secret != "made-secret" {
		t.Fatalf("CreateAccessKey = %q, %q, %v", id, secret, err)
	}
	if strings.Join(actions, " ") != "CreateUser:sesh-b-v:/sesh/ PutUserPolicy:sesh-b-v: CreateAccessKey:sesh-b-v:" {
		t.Errorf("actions %v", actions)
	}
	for key, want := range map[string]bool{"made-id": true, "off-id": false, "deleted-id": false} {
		if got, err := a.HasAccessKey(ctx, "sesh-b-v", key); err != nil || got != want {
			t.Errorf("HasAccessKey(%s) = %v, %v; want %v", key, got, err, want)
		}
	}
	var limit *iamtypes.LimitExceededException
	if _, _, err := a.CreateAccessKey(ctx, "full"); !errors.As(err, &limit) {
		t.Errorf("CreateAccessKey past the limit: %v", err)
	}
}

func TestSDKBlockPublicAccess(t *testing.T) {
	var got string
	a := sdkAdminAt(t, "us-east-1", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.String() + " " + r.Header.Get("X-Amz-Expected-Bucket-Owner") + " " + string(b)
	})
	if err := a.BlockPublicAccess(context.Background(), "b1", "us-east-1", "111122223333"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PUT /b1?publicAccessBlock", " 111122223333 ",
		"<BlockPublicAcls>true</BlockPublicAcls>", "<IgnorePublicAcls>true</IgnorePublicAcls>",
		"<BlockPublicPolicy>true</BlockPublicPolicy>", "<RestrictPublicBuckets>true</RestrictPublicBuckets>"} {
		if !strings.Contains(got, want) {
			t.Errorf("request lacks %q:\n%s", want, got)
		}
	}
}

func TestSDKAccount(t *testing.T) {
	a := sdkAdminAt(t, "", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("Action") != "GetCallerIdentity" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		io.WriteString(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws-us-gov:iam::111122223333:user/admin</Arn><UserId>X</UserId><Account>111122223333</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	})
	if id, partition, err := a.Account(context.Background()); err != nil || id != "111122223333" || partition != "aws-us-gov" {
		t.Errorf("Account = %q, %q, %v", id, partition, err)
	}
	if doc := (awsTarget{bucket: "b", keys: "v"}).policy("aws-us-gov"); strings.Contains(doc, "arn:aws:") || strings.Count(doc, `"arn:aws-us-gov:s3:::b`) != 3 {
		t.Errorf("policy in another partition: %s", doc)
	}
}

// Without AWS credentials init says so, and what to set.
func TestInitAWSWithoutCredentials(t *testing.T) {
	setupHome(t)
	none := filepath.Join(t.TempDir(), "none")
	for k, v := range map[string]string{
		"AWS_CONFIG_FILE": none, "AWS_SHARED_CREDENTIALS_FILE": none, "AWS_PROFILE": "", "AWS_EC2_METADATA_DISABLED": "true",
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "AWS_WEB_IDENTITY_TOKEN_FILE": "",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "", "AWS_CONTAINER_CREDENTIALS_FULL_URI": "",
	} {
		t.Setenv(k, v)
	}
	if _, _, err := runCmd(t, "init", "-aws", "my-bucket"); err == nil || !strings.Contains(err.Error(), "no AWS credentials to use. Set AWS_PROFILE") {
		t.Errorf("init -aws without AWS credentials: %v", err)
	}
}

// An AWS profile that assumes a role with an MFA device works: init asks for
// the code.
func TestAWSProfileWithMFA(t *testing.T) {
	var asked url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		w.Header().Set("Content-Type", "text/xml")
		if r.Form.Get("Action") == "AssumeRole" {
			asked = r.Form
			io.WriteString(w, `<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>role-id</AccessKeyId><SecretAccessKey>role-secret</SecretAccessKey>`+
				`<SessionToken>role-token</SessionToken><Expiration>2100-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=role-id/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		io.WriteString(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:sts::111122223333:assumed-role/admin/x</Arn><UserId>X</UserId><Account>111122223333</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	conf, creds := filepath.Join(dir, "config"), filepath.Join(dir, "credentials")
	write(t, conf, "[profile admin]\nrole_arn = arn:aws:iam::111122223333:role/admin\nsource_profile = me\n"+
		"mfa_serial = arn:aws:iam::111122223333:mfa/phone\nregion = eu-west-1\n")
	write(t, creds, "[me]\naws_access_key_id = my-id\naws_secret_access_key = my-secret\n")
	for k, v := range map[string]string{
		"AWS_CONFIG_FILE": conf, "AWS_SHARED_CREDENTIALS_FILE": creds, "AWS_PROFILE": "admin", "AWS_ENDPOINT_URL_STS": srv.URL,
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_ENDPOINT_URL": "",
	} {
		t.Setenv(k, v)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, "123456\n")
	w.Close()
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	defer func(in, out *os.File) { os.Stdin, os.Stdout = in, out }(os.Stdin, os.Stdout)
	os.Stdin, os.Stdout = r, null

	a, err := newAWSAdmin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := a.Account(context.Background())
	if err != nil || id != "111122223333" || a.Region() != "eu-west-1" {
		t.Errorf("Account = %q, %v; region %q", id, err, a.Region())
	}
	if asked.Get("TokenCode") != "123456" || asked.Get("SerialNumber") != "arn:aws:iam::111122223333:mfa/phone" {
		t.Errorf("the role was asked for with %v", asked)
	}
}
