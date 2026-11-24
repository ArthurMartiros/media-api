// Package s3 implements objectstore.Store on Amazon S3 with the AWS SDK for
// Go v2: presigned PUT uploads and HeadObject. It needs only s3:PutObject
// (for the presigned upload) and s3:GetObject (for HeadObject) on the
// upload prefix; it never deletes objects or changes ACLs or policies.
//
// Credentials:
//   - Without S3_ENDPOINT_URL, the SDK's default credential chain is used
//     and every configured endpoint override (AWS_ENDPOINT_URL,
//     AWS_ENDPOINT_URL_S3, endpoint_url in shared config) is discarded, so
//     real credentials are only ever sent to AWS.
//   - With S3_ENDPOINT_URL (local emulators only), the default chain is never
//     consulted: requests are signed with fixed dummy credentials, so no
//     real access key ID or session token can reach the custom endpoint.
package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"media-api/internal/config"
	"media-api/internal/objectstore"
)

// Dummy credentials used exclusively with a custom endpoint (S3_ENDPOINT_URL,
// APP_ENV=local). They are not secrets and grant nothing on AWS.
const (
	DummyAccessKeyID = "MEDIAAPILOCALEMULATOR"
	// #nosec G101 -- fixed placeholder for local S3 emulators, not a credential.
	dummySecretAccessKey = "media-api-local-emulator-not-a-secret"
)

// HeadAPI is the subset of the S3 client used by Store.
type HeadAPI interface {
	HeadObject(ctx context.Context, in *awss3.HeadObjectInput, optFns ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error)
}

// PresignAPI is the subset of the S3 presign client used by Store.
type PresignAPI interface {
	PresignPutObject(ctx context.Context, in *awss3.PutObjectInput, optFns ...func(*awss3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

// requiredSignedHeaders must appear in X-Amz-SignedHeaders of every URL
// returned by PresignPut; otherwise the URL is refused rather than
// silently weakening the binding.
var requiredSignedHeaders = []string{"content-length", "content-type", "host"}

// Bucket identifies the target bucket. ExpectedOwner, when set, is the
// 12-digit AWS account ID that must own it: it is sent as
// ExpectedBucketOwner on HeadObject and signed into every presigned PUT,
// so S3 refuses the request if the bucket belongs to another account.
type Bucket struct {
	Name          string
	ExpectedOwner string
}

// expectedOwnerQueryKey is how the SDK presigner carries
// ExpectedBucketOwner: hoisted into the signed query string, lower-cased
// because S3 only recognises that spelling (aws-sdk-go-v2 #2508).
const expectedOwnerQueryKey = "x-amz-expected-bucket-owner"

// Store is an objectstore.Store backed by S3.
type Store struct {
	head    HeadAPI
	presign PresignAPI
	bucket  Bucket
	policy  objectstore.Policy
}

var _ objectstore.Store = (*Store)(nil)

// New builds the Store from the complete application configuration. It is
// the only exported constructor that talks to AWS: it re-validates cfg,
// requires uploads to be enabled, builds the policy with
// objectstore.PolicyFromConfig (upload settings plus the configured
// CloudFront media prefix) and uses the configured bucket, region,
// endpoint and expected bucket owner.
func New(ctx context.Context, cfg *config.Config) (*Store, error) {
	policy, err := objectstore.PolicyFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	return newStore(ctx, cfg.ObjectStore.S3, policy)
}

// newStore builds a Store for S3 settings and an already validated policy.
func newStore(ctx context.Context, cfg config.S3Config, policy objectstore.Policy) (*Store, error) {
	awsCfg, optFns, err := clientConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	client := awss3.NewFromConfig(awsCfg, optFns...)
	return newWithClients(client, awss3.NewPresignClient(client), Bucket{Name: cfg.Bucket, ExpectedOwner: cfg.ExpectedBucketOwner}, policy)
}

// clientConfig returns the SDK configuration and S3 client options for cfg.
// It is the single place where credentials and endpoints are chosen.
func clientConfig(ctx context.Context, cfg config.S3Config) (aws.Config, []func(*awss3.Options), error) {
	if cfg.Region == "" {
		return aws.Config{}, nil, errors.New("objectstore/s3: region is required")
	}
	common := func(o *awss3.Options) {
		// Only send checksums when an operation requires them: presigned
		// URLs must not carry checksum parameters the client cannot match.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}

	if cfg.EndpointURL != "" {
		// Custom endpoint: build the configuration by hand so that neither
		// the default credential chain nor shared config/environment is
		// ever read.
		endpoint := cfg.EndpointURL
		awsCfg := aws.Config{
			Region:      cfg.Region,
			Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(DummyAccessKeyID, dummySecretAccessKey, "")),
		}
		return awsCfg, []func(*awss3.Options){common, func(o *awss3.Options) {
			o.BaseEndpoint = &endpoint
			o.UsePathStyle = true // emulators rarely support virtual-hosted buckets
		}}, nil
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
	if err != nil {
		return aws.Config{}, nil, fmt.Errorf("objectstore/s3: load AWS configuration: %w", err)
	}
	awsCfg.BaseEndpoint = nil
	return awsCfg, []func(*awss3.Options){common, func(o *awss3.Options) {
		// Real credentials go to AWS only: discard endpoint overrides from
		// AWS_ENDPOINT_URL(_S3) or shared config, which NewFromConfig
		// applies before these options run.
		o.BaseEndpoint = nil
		o.UsePathStyle = false
	}}, nil
}

// newWithClients wraps SDK clients for the bucket and policy chosen by
// New. It is deliberately unexported: the only way to obtain a Store from
// another package is New(ctx, cfg), which takes the bucket, region,
// endpoint and expected owner from validated configuration. Package tests
// use it to substitute fake clients.
func newWithClients(head HeadAPI, presign PresignAPI, bucket Bucket, policy objectstore.Policy) (*Store, error) {
	if head == nil || presign == nil {
		return nil, errors.New("objectstore/s3: clients are required")
	}
	if bucket.Name == "" || strings.ContainsAny(bucket.Name, "/?#") {
		return nil, errors.New("objectstore/s3: invalid bucket")
	}
	if bucket.ExpectedOwner != "" && !config.ValidAccountID(bucket.ExpectedOwner) {
		return nil, errors.New("objectstore/s3: expected bucket owner must be a 12-digit AWS account ID")
	}
	if policy.Prefix() == "" {
		return nil, fmt.Errorf("%w: policy is not initialized", objectstore.ErrInvalidPolicy)
	}
	return &Store{head: head, presign: presign, bucket: bucket, policy: policy}, nil
}

// Policy implements objectstore.Store.
func (s *Store) Policy() objectstore.Policy { return s.policy }

// PresignPut implements objectstore.Store. The signature covers the bucket,
// key, Content-Type and Content-Length; S3 rejects a PUT whose headers or
// body length differ. Errors never include the URL.
func (s *Store) PresignPut(ctx context.Context, req objectstore.PutRequest) (objectstore.PresignedPut, error) {
	if err := ctx.Err(); err != nil {
		return objectstore.PresignedPut{}, err
	}
	if err := s.policy.CheckPut(req); err != nil {
		return objectstore.PresignedPut{}, err
	}
	ttl := s.policy.URLTTL()
	out, err := s.presign.PresignPutObject(ctx, &awss3.PutObjectInput{
		Bucket:              aws.String(s.bucket.Name),
		Key:                 aws.String(req.Key),
		ContentType:         aws.String(req.ContentType),
		ContentLength:       aws.Int64(req.ContentLength),
		ExpectedBucketOwner: optional(s.bucket.ExpectedOwner),
	}, func(o *awss3.PresignOptions) { o.Expires = ttl })
	if err != nil {
		return objectstore.PresignedPut{}, fmt.Errorf("objectstore/s3: presign upload: %w", err)
	}
	return s.checkPresigned(out, req, ttl)
}

// checkPresigned verifies the SDK output before it is handed out: method,
// target object, signed headers and expiry must be exactly as requested.
func (s *Store) checkPresigned(out *v4.PresignedHTTPRequest, req objectstore.PutRequest, ttl time.Duration) (objectstore.PresignedPut, error) {
	fail := func(why string) (objectstore.PresignedPut, error) {
		return objectstore.PresignedPut{}, fmt.Errorf("objectstore/s3: presigned request rejected: %s", why)
	}
	if out == nil || out.Method != http.MethodPut {
		return fail("unexpected method")
	}
	u, err := url.Parse(out.URL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fail("malformed URL")
	}
	path := u.Path
	if !strings.HasSuffix(path, "/"+req.Key) || !(path == "/"+req.Key || path == "/"+s.bucket.Name+"/"+req.Key) {
		return fail("URL does not target the requested object")
	}
	q := u.Query()
	signed := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	for _, h := range requiredSignedHeaders {
		if !contains(signed, h) {
			return fail("required header " + h + " is not signed")
		}
	}
	if out.SignedHeader.Get("Content-Type") != req.ContentType ||
		out.SignedHeader.Get("Content-Length") != strconv.FormatInt(req.ContentLength, 10) {
		return fail("signed header values differ from the request")
	}
	// The expected owner must be bound exactly when configured: as a signed
	// query parameter (current SDK behaviour) or as a signed header.
	ownerQuery, ownerHeader := q.Get(expectedOwnerQueryKey), out.SignedHeader.Get(expectedOwnerQueryKey)
	switch owner := s.bucket.ExpectedOwner; {
	case owner == "" && (ownerQuery != "" || ownerHeader != ""):
		return fail("unexpected bucket owner condition")
	case owner != "" && ownerQuery != owner && !(ownerHeader == owner && contains(signed, expectedOwnerQueryKey)):
		return fail("expected bucket owner is not bound")
	}
	if q.Get("X-Amz-Expires") != strconv.Itoa(int(ttl.Seconds())) {
		return fail("unexpected expiry")
	}
	signedAt, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err != nil {
		return fail("missing signing time")
	}

	headers := make(map[string]string, len(out.SignedHeader))
	for k, v := range out.SignedHeader {
		switch http.CanonicalHeaderKey(k) {
		case "Host", "Content-Length":
			continue // set by the HTTP client itself
		}
		headers[http.CanonicalHeaderKey(k)] = strings.Join(v, ",")
	}
	return objectstore.PresignedPut{
		URL:           out.URL,
		Method:        http.MethodPut,
		Headers:       headers,
		ContentLength: req.ContentLength,
		ExpiresAt:     signedAt.Add(ttl).UTC(),
	}, nil
}

// Head implements objectstore.Store.
func (s *Store) Head(ctx context.Context, key string) (objectstore.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return objectstore.ObjectInfo{}, err
	}
	if _, _, err := s.policy.ParseSourceKey(key); err != nil {
		return objectstore.ObjectInfo{}, err
	}
	out, err := s.head.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket:              aws.String(s.bucket.Name),
		Key:                 aws.String(key),
		ExpectedBucketOwner: optional(s.bucket.ExpectedOwner),
	})
	if err != nil {
		return objectstore.ObjectInfo{}, mapHeadErr(ctx, err)
	}
	if out == nil || out.ContentLength == nil {
		return objectstore.ObjectInfo{}, errors.New("objectstore/s3: head object: response has no content length")
	}
	info := objectstore.ObjectInfo{
		Key:         key,
		Size:        *out.ContentLength,
		ContentType: aws.ToString(out.ContentType),
		ETag:        aws.ToString(out.ETag),
		VersionID:   aws.ToString(out.VersionId),
	}
	if info.VersionID == "null" { // S3's version ID for objects in unversioned buckets
		info.VersionID = ""
	}
	if out.LastModified != nil {
		info.LastModified = out.LastModified.UTC()
	}
	return info, nil
}

func mapHeadErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return ctxErr
	}
	var notFound *types.NotFound
	if errors.As(err, &notFound) {
		return objectstore.ErrNotFound
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		switch re.HTTPStatusCode() {
		case http.StatusNotFound:
			return objectstore.ErrNotFound
		case http.StatusForbidden:
			return objectstore.ErrAccessDenied
		}
		return fmt.Errorf("objectstore/s3: head object failed with HTTP status %d", re.HTTPStatusCode())
	}
	return fmt.Errorf("objectstore/s3: head object: %w", err)
}

func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
