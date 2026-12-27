package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/bfulton/sesh/internal/store"
	"github.com/bfulton/sesh/internal/vault"
)

// awsAdmin is what sesh init -aws asks of AWS, with the credentials of
// whoever runs it: those other AWS tools use, such as AWS_PROFILE or
// ~/.aws/credentials. Tests replace it.
type awsAdmin interface {
	// Region is the region the credentials' configuration names, if any.
	Region() string
	// Account is the AWS account of the credentials, and its partition: aws,
	// or one that is apart from it, such as aws-us-gov.
	Account(ctx context.Context) (id, partition string, err error)
	// BucketRegion returns the region of a bucket the account owns, or ""
	// if there is no such bucket.
	BucketRegion(ctx context.Context, bucket, owner string) (string, error)
	CreateBucket(ctx context.Context, bucket, region string) error
	// BlockPublicAccess turns on all four Block Public Access settings.
	BlockPublicAccess(ctx context.Context, bucket, region, owner string) error
	// CheckPrivate is store.CheckPrivate.
	CheckPrivate(ctx context.Context, bucket, region, owner string) error
	// Vaults returns the ids of the vaults that were set up or hold sessions
	// under the key prefix keys.
	Vaults(ctx context.Context, bucket, region, owner, keys string) ([]string, error)
	// EnsureUser creates an IAM user, unless it exists.
	EnsureUser(ctx context.Context, name string) error
	PutUserPolicy(ctx context.Context, user, name, doc string) error
	// HasAccessKey reports whether id is an active access key of the user.
	HasAccessKey(ctx context.Context, user, id string) (bool, error)
	CreateAccessKey(ctx context.Context, user string) (id, secret string, err error)
}

var newAWSAdmin = func(ctx context.Context) (awsAdmin, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithAssumeRoleCredentialOptions(func(o *stscreds.AssumeRoleOptions) {
		o.TokenProvider = stscreds.StdinTokenProvider // asks for the code of a profile with mfa_serial
	}))
	if err != nil {
		return nil, fmt.Errorf("loading your AWS configuration: %w", err)
	}
	return &sdkAdmin{cfg: cfg}, nil
}

// awsRetry is how often, and for how long, setup tries what it just made: AWS
// takes a few seconds to know a new bucket, user or access key everywhere.
var awsRetry = struct{ every, limit time.Duration }{2 * time.Second, 90 * time.Second}

// retry runs f until it succeeds, fails with an error that waiting doesn't
// help, or awsRetry.limit is over. It says once that it waits, and for what.
func retry(ctx context.Context, what string, f func() error, waitingHelps func(error) bool) error {
	deadline := time.Now().Add(awsRetry.limit)
	for first := true; ; first = false {
		err := f()
		if err == nil || !waitingHelps(err) || time.Now().After(deadline) {
			return err
		}
		if first {
			fmt.Printf("Waiting up to %v for AWS to know %s everywhere.\n", awsRetry.limit, what)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(awsRetry.every):
		}
	}
}

// justMade reports whether err is AWS not knowing yet the bucket or user that
// setup made a moment before.
func justMade(err error) bool {
	var ae smithy.APIError
	return errors.As(err, &ae) && (ae.ErrorCode() == "NoSuchBucket" || ae.ErrorCode() == "NoSuchEntity")
}

type sdkAdmin struct {
	cfg       aws.Config
	pathStyle bool // for tests
}

func (a *sdkAdmin) Region() string { return a.cfg.Region }

func (a *sdkAdmin) s3(region string) *s3.Client {
	return s3.NewFromConfig(a.cfg, func(o *s3.Options) {
		o.Region = region
		o.UsePathStyle = a.pathStyle
	})
}

func (a *sdkAdmin) Account(ctx context.Context) (string, string, error) {
	// Asked for on their own, since the error of a call without credentials
	// is about the last place the SDK looks, an EC2 instance's role.
	if _, err := a.cfg.Credentials.Retrieve(ctx); err != nil {
		return "", "", fmt.Errorf("no AWS credentials to use. Set AWS_PROFILE to one of your profiles, and log in to it if it needs that: %w", err)
	}
	out, err := sts.NewFromConfig(a.cfg, func(o *sts.Options) {
		if o.Region == "" {
			o.Region = "us-east-1"
		}
	}).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", "", fmt.Errorf("finding your AWS account: %w", err)
	}
	caller, err := arn.Parse(aws.ToString(out.Arn))
	if err != nil {
		return "", "", fmt.Errorf("finding your AWS account: %w", err)
	}
	return aws.ToString(out.Account), caller.Partition, nil
}

func (a *sdkAdmin) BucketRegion(ctx context.Context, bucket, owner string) (string, error) {
	probe := a.cfg.Region
	if probe == "" {
		probe = "us-east-1"
	}
	region, status, err := a.headBucket(ctx, bucket, probe, owner)
	if status != http.StatusOK && region != "" && region != probe {
		// In another region: ask there, to learn whether these credentials
		// can reach it. The status is 301, or 400 if either region launched
		// after March 20, 2019.
		region, status, err = a.headBucket(ctx, bucket, region, owner)
	}
	switch {
	case status == http.StatusNotFound:
		return "", nil
	case status == http.StatusForbidden:
		return "", fmt.Errorf("bucket %s exists, but not in your AWS account %s, or your credentials can't reach it", bucket, owner)
	case err != nil:
		return "", fmt.Errorf("looking up bucket %s: %w", bucket, err)
	}
	return region, nil
}

// headBucket returns the bucket's region and the response status.
func (a *sdkAdmin) headBucket(ctx context.Context, bucket, region, owner string) (string, int, error) {
	out, err := a.s3(region).HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket:              aws.String(bucket),
		ExpectedBucketOwner: aws.String(owner),
	})
	if err == nil {
		if out.BucketRegion != nil {
			region = *out.BucketRegion
		}
		return region, http.StatusOK, nil
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && re.Response != nil {
		return re.Response.Header.Get("X-Amz-Bucket-Region"), re.HTTPStatusCode(), err
	}
	return "", 0, err
}

func (a *sdkAdmin) CreateBucket(ctx context.Context, bucket, region string) error {
	in := &s3.CreateBucketInput{Bucket: aws.String(bucket)}
	// S3 keeps names that end in -an for buckets in the account's regional
	// namespace, and makes them only when asked for one there.
	if strings.HasSuffix(bucket, "-an") {
		in.BucketNamespace = s3types.BucketNamespaceAccountRegional
	}
	if region != "us-east-1" {
		in.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(region),
		}
	}
	_, err := a.s3(region).CreateBucket(ctx, in)
	return err
}

func (a *sdkAdmin) BlockPublicAccess(ctx context.Context, bucket, region, owner string) error {
	_, err := a.s3(region).PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{
		Bucket:              aws.String(bucket),
		ExpectedBucketOwner: aws.String(owner),
		PublicAccessBlockConfiguration: &s3types.PublicAccessBlockConfiguration{
			BlockPublicAcls:       aws.Bool(true),
			IgnorePublicAcls:      aws.Bool(true),
			BlockPublicPolicy:     aws.Bool(true),
			RestrictPublicBuckets: aws.Bool(true),
		},
	})
	return err
}

func (a *sdkAdmin) CheckPrivate(ctx context.Context, bucket, region, owner string) error {
	return store.CheckPrivate(ctx, a.s3(region), bucket, owner)
}

func (a *sdkAdmin) Vaults(ctx context.Context, bucket, region, owner, keys string) ([]string, error) {
	var ids []string
	for _, base := range []string{keys + "/" + setupMark, keys + "/v1/c/"} {
		out, err := a.s3(region).ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:              aws.String(bucket),
			ExpectedBucketOwner: aws.String(owner),
			Prefix:              aws.String(base),
			Delimiter:           aws.String("/"),
		})
		if err != nil {
			return nil, err
		}
		for _, o := range out.Contents {
			ids = append(ids, strings.TrimPrefix(aws.ToString(o.Key), base))
		}
		for _, p := range out.CommonPrefixes {
			ids = append(ids, strings.Trim(strings.TrimPrefix(aws.ToString(p.Prefix), base), "/"))
		}
	}
	return ids, nil
}

func (a *sdkAdmin) iam() *iam.Client {
	return iam.NewFromConfig(a.cfg, func(o *iam.Options) {
		if o.Region == "" {
			o.Region = "us-east-1" // IAM is global
		}
	})
}

func (a *sdkAdmin) EnsureUser(ctx context.Context, name string) error {
	_, err := a.iam().CreateUser(ctx, &iam.CreateUserInput{
		UserName: aws.String(name),
		Path:     aws.String("/sesh/"),
	})
	var exists *iamtypes.EntityAlreadyExistsException
	if errors.As(err, &exists) {
		return nil
	}
	return err
}

func (a *sdkAdmin) PutUserPolicy(ctx context.Context, user, name, doc string) error {
	_, err := a.iam().PutUserPolicy(ctx, &iam.PutUserPolicyInput{
		UserName:       aws.String(user),
		PolicyName:     aws.String(name),
		PolicyDocument: aws.String(doc),
	})
	return err
}

func (a *sdkAdmin) HasAccessKey(ctx context.Context, user, id string) (bool, error) {
	out, err := a.iam().ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String(user)})
	if err != nil {
		return false, err
	}
	for _, k := range out.AccessKeyMetadata {
		if aws.ToString(k.AccessKeyId) == id {
			return k.Status == iamtypes.StatusTypeActive, nil
		}
	}
	return false, nil
}

func (a *sdkAdmin) CreateAccessKey(ctx context.Context, user string) (string, string, error) {
	out, err := a.iam().CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String(user)})
	if err != nil {
		return "", "", err
	}
	return aws.ToString(out.AccessKey.AccessKeyId), aws.ToString(out.AccessKey.SecretAccessKey), nil
}

// validBucket matches an S3 bucket name.
var validBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// validPrefix matches a key prefix: path segments of characters safe in a
// key, an IAM policy and a URL.
var validPrefix = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)

// awsTarget is where in S3 a vault lives.
type awsTarget struct {
	bucket string
	keys   string // the key prefix: the given prefix, then the vault name
	given  string // the given prefix, if the vault name was added to it
}

// parseAWSTarget returns where sesh init -aws arg puts the vault, whose store
// so far is current.
func parseAWSTarget(arg, vault, current string) (awsTarget, error) {
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(arg, "s3://"), "/")
	prefix = strings.Trim(prefix, "/")
	if !validBucket.MatchString(bucket) {
		return awsTarget{}, fmt.Errorf("bucket name %q: use 3 to 63 lowercase letters, digits, dots and hyphens", bucket)
	}
	if prefix != "" && (!validPrefix.MatchString(prefix) || strings.Contains("/"+prefix+"/", "/./") || strings.Contains("/"+prefix+"/", "/../")) {
		return awsTarget{}, fmt.Errorf("prefix %q: use letters, digits, ., - and _, in parts separated by /", prefix)
	}
	// The vault's own place, as sesh status shows it, has its name already, or
	// the name it had before its folder was renamed.
	keys, given := prefix, ""
	if !strings.HasSuffix("/"+prefix, "/"+vault) && current != "s3://"+bucket+"/"+prefix {
		keys, given = strings.TrimPrefix(prefix+"/"+vault, "/"), prefix
	}
	// The user of a vault at PREFIX may use the keys under PREFIX/v1, where a
	// vault keeps its objects, so no other vault goes there.
	if strings.Contains("/"+keys+"/", "/v1/") {
		return awsTarget{}, errors.New("neither the vault nor a part of the prefix can be named v1: a vault keeps its objects under that name")
	}
	return awsTarget{bucket, keys, given}, nil
}

func (t awsTarget) storeURL() string { return "s3://" + t.bucket + "/" + t.keys }

// userName is the IAM user of the vault: one per bucket, prefix and vault.
// The hash tells them apart: IAM user names have no / and at most 64
// characters, and IAM ignores their case.
func (t awsTarget) userName() string {
	sum := sha256.Sum256([]byte(t.bucket + "/" + t.keys))
	vault := t.keys[strings.LastIndexByte(t.keys, '/')+1:]
	return "sesh-" + vault + "-" + hex.EncodeToString(sum[:8])
}

// policy lets the vault's user read, write and list the vault's objects, and
// check that the bucket isn't public; nothing else. sesh never deletes.
func (t awsTarget) policy(partition string) string {
	bucket := "arn:" + partition + ":s3:::" + t.bucket
	type stmt struct {
		Effect    string
		Action    []string
		Resource  string
		Condition map[string]map[string]string `json:",omitempty"`
	}
	doc := struct {
		Version   string
		Statement []stmt
	}{"2012-10-17", []stmt{
		{Effect: "Allow", Action: []string{"s3:GetObject", "s3:PutObject"},
			Resource: bucket + "/" + t.keys + "/v1/*"},
		{Effect: "Allow", Action: []string{"s3:ListBucket"},
			Resource:  bucket,
			Condition: map[string]map[string]string{"StringLike": {"s3:prefix": t.keys + "/v1/*"}}},
		{Effect: "Allow", Action: []string{"s3:GetBucketPublicAccessBlock"},
			Resource: bucket},
	}}
	b, _ := json.Marshal(doc)
	return string(b)
}

// setupAWS makes the bucket if there is none, and checks that it blocks
// public access and holds no other vault in this place; then it makes the
// vault's IAM user, its policy and, unless cfg already has one that works, its
// access key. It sets cfg's store and aws_ settings.
func setupAWS(ctx context.Context, cfg map[string]string, t awsTarget, region, vaultID string) error {
	admin, err := newAWSAdmin(ctx)
	if err != nil {
		return err
	}
	account, partition, err := admin.Account(ctx)
	if err != nil {
		return err
	}
	have, err := admin.BucketRegion(ctx, t.bucket, account)
	if err != nil {
		return err
	}
	settle := func(what string, f func() error) error { return retry(ctx, what, f, justMade) }
	bucket := "bucket " + t.bucket
	switch {
	case have == "":
		if region == "" {
			region = admin.Region()
		}
		if region == "" {
			region = "us-east-1"
		}
		if err := admin.CreateBucket(ctx, t.bucket, region); err != nil {
			return fmt.Errorf("creating bucket %s: %w", t.bucket, err)
		}
		fmt.Printf("Created bucket %s in %s.\n", t.bucket, region)
		// New buckets block public access by default; this doesn't rely on it.
		if err := settle(bucket, func() error { return admin.BlockPublicAccess(ctx, t.bucket, region, account) }); err != nil {
			return fmt.Errorf("blocking public access to bucket %s: %w", t.bucket, err)
		}
	case region != "" && region != have:
		return fmt.Errorf("bucket %s is in %s, not %s", t.bucket, have, region)
	default:
		region = have
	}
	if err := settle(bucket, func() error { return admin.CheckPrivate(ctx, t.bucket, region, account) }); err != nil {
		return err
	}
	if have != "" {
		ids, err := admin.Vaults(ctx, t.bucket, region, account, t.keys)
		if err != nil {
			return fmt.Errorf("looking for a vault in %s: %w", t.storeURL(), err)
		}
		if len(ids) > 0 && !slices.Contains(ids, vaultID) {
			return anotherVault(t)
		}
		if len(ids) == 0 && t.given != "" { // the place of a vault, without its name?
			ids, err := admin.Vaults(ctx, t.bucket, region, account, t.given)
			if err != nil {
				return fmt.Errorf("looking for a vault in s3://%s/%s: %w", t.bucket, t.given, err)
			}
			if len(ids) > 0 {
				return fmt.Errorf("s3://%s/%s already is a vault. To use it here, add its name, %s, and -key with its key; for a new vault, use another prefix",
					t.bucket, t.given, t.given[strings.LastIndexByte(t.given, '/')+1:])
			}
		}
	}

	user := t.userName()
	if err := admin.EnsureUser(ctx, user); err != nil {
		return fmt.Errorf("creating IAM user %s: %w", user, err)
	}
	theUser := "IAM user " + user
	if err := settle(theUser, func() error { return admin.PutUserPolicy(ctx, user, "sesh", t.policy(partition)) }); err != nil {
		return fmt.Errorf("setting the policy of IAM user %s: %w", user, err)
	}
	reuse := cfg["store"] == t.storeURL() && cfg["aws_access_key_id"] != "" && cfg["aws_secret_access_key"] != ""
	if reuse {
		err := settle(theUser, func() (err error) {
			reuse, err = admin.HasAccessKey(ctx, user, cfg["aws_access_key_id"])
			return err
		})
		if err != nil {
			reuse = true // credentials that may not list keys can't tell
		}
		if !reuse && cfg["aws_account_id"] != "" { // else it was made by hand, for another user
			fmt.Printf("The vault's access key was deleted or turned off in IAM. It gets a new one, which your other devices\n"+
				"and cloud environments need too: copy %s again, and run sesh env%s again.\n", vaultDir(), vaultArg())
		}
	}
	if !reuse {
		var id, secret string
		err := settle(theUser, func() (err error) {
			id, secret, err = admin.CreateAccessKey(ctx, user)
			return err
		})
		if limit := (*iamtypes.LimitExceededException)(nil); errors.As(err, &limit) {
			return fmt.Errorf("IAM user %s already has two access keys, the most AWS allows. Copy the folder %s from a device that has it, "+
				"or delete a key in IAM that no device or cloud environment uses, and run this again", user, vaultDir())
		}
		if err != nil {
			return fmt.Errorf("creating an access key for IAM user %s: %w", user, err)
		}
		cfg["aws_access_key_id"], cfg["aws_secret_access_key"] = id, secret
	}
	cfg["store"] = t.storeURL()
	cfg["aws_region"] = region
	cfg["aws_account_id"] = account
	for _, k := range []string{"aws_session_token", "aws_endpoint_url_s3", "s3_path_style"} {
		delete(cfg, k)
	}
	return nil
}

// anotherVault is the error of setting up a vault where another one is. It
// comes from running sesh init again on a second device, with a new key.
func anotherVault(t awsTarget) error {
	own := ""
	if k, _ := fileKey(); k != nil {
		own = fmt.Sprintf("This device has a vault of its own in %s. Move that folder away first, and keep it: "+
			"only its key reads what that vault saved.\n", vaultDir())
	}
	return fmt.Errorf(`%s already is a vault, with another key.
To use that vault here, copy the folder %s from the device that has it, or add -key and its key, which sesh key%s prints there.
%sTo make a new vault, add another name for it.
If the key is lost, nothing can read what is there: delete everything under %s/ and run this again`,
		t.storeURL(), vaultDir(), vaultArg(), own, t.storeURL())
}

// awsCheckEndpoint is where checkS3 finds S3 in tests.
var awsCheckEndpoint string

// checkS3 waits until the vault's credentials can do all that sesh needs:
// list its objects, write and read one, and check that the bucket blocks
// public access.
func checkS3(ctx context.Context, cfg map[string]string, t awsTarget, v *vault.Vault) error {
	c := s3Config(func(key string) string { return cfg[key] })
	if awsCheckEndpoint != "" {
		c.Endpoint, c.PathStyle = awsCheckEndpoint, true
	}
	st, err := store.NewS3(t.bucket, t.keys, c)
	if err != nil {
		return err
	}
	// S3 names the KMS permission that is missing.
	kms := func(err error) bool { return strings.Contains(err.Error(), "kms:") }
	err = retry(ctx, "the vault's access key", func() error {
		if err := st.CheckPrivate(ctx); err != nil {
			return err
		}
		_, err := tryStore(ctx, st, v)
		return err
	}, func(err error) bool { return !kms(err) })
	switch {
	case err == nil:
		return nil
	case kms(err):
		return fmt.Errorf("bucket %s is encrypted with a KMS key that the vault's IAM user may not use. Let user %s use it, "+
			"with kms:GenerateDataKey and kms:Decrypt in the key's policy, and run this again, or use another bucket: %w", t.bucket, t.userName(), err)
	}
	return fmt.Errorf("the vault's credentials can't use %s: %w", t.storeURL(), err)
}
