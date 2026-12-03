package s3

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/storage"
)

var _ storage.UploadSigner = (*Store)(nil)

const (
	defaultUploadTTL = 15 * time.Minute
	maxObjectSize    = 5 << 40
)

var errSizeRange = errors.New("s3: a presigned PUT can only enforce an exact size (MinSize == MaxSize); use PresignPost for a size range")

func (s *Store) uploadSetup(ctx context.Context, key string, opts storage.UploadSignOptions) (string, AWSCredentials, time.Duration, string, error) {
	if err := ctx.Err(); err != nil {
		return "", AWSCredentials{}, 0, "", err
	}
	key, err := storage.ValidateKey(key)
	if err != nil {
		return "", AWSCredentials{}, 0, "", err
	}
	ttl := opts.Expires
	if ttl == 0 {
		ttl = defaultUploadTTL
	}
	if ttl < 0 || ttl > maxPresign {
		return "", AWSCredentials{}, 0, "", errors.New("s3: expiry must be between 1s and 7 days")
	}
	if opts.MinSize < 0 || opts.MaxSize < 0 || (opts.MaxSize > 0 && opts.MinSize > opts.MaxSize) {
		return "", AWSCredentials{}, 0, "", errors.New("s3: invalid size range")
	}
	cred, err := s.provider.Retrieve(ctx)
	if err != nil {
		return "", AWSCredentials{}, 0, "", err
	}
	kms := opts.SSEKMSKeyID
	if kms == "" {
		kms = s.kmsKeyID
	}
	return s.objectKey(key), cred, ttl, kms, nil
}

// PresignPut returns a presigned PUT URL. The client must send the returned
// Headers. Only an exact size (MinSize == MaxSize > 0) can be enforced on a
// PUT; ask for a size range with PresignPost.
func (s *Store) PresignPut(ctx context.Context, key string, opts storage.UploadSignOptions) (storage.PresignedUpload, error) {
	full, cred, ttl, kms, err := s.uploadSetup(ctx, key, opts)
	if err != nil {
		return storage.PresignedUpload{}, err
	}
	signed := http.Header{}
	headers := map[string]string{}
	if opts.ContentType != "" {
		signed.Set("Content-Type", opts.ContentType)
		headers["Content-Type"] = opts.ContentType
	}
	if kms != "" {
		signed.Set("X-Amz-Server-Side-Encryption", "aws:kms")
		signed.Set("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", kms)
		headers["x-amz-server-side-encryption"] = "aws:kms"
		headers["x-amz-server-side-encryption-aws-kms-key-id"] = kms
	}
	switch {
	case opts.MaxSize == 0 && opts.MinSize == 0:
	case opts.MinSize == opts.MaxSize:
		signed.Set("Content-Length", strconv.FormatInt(opts.MaxSize, 10))
	default:
		return storage.PresignedUpload{}, errSizeRange
	}
	u, err := s.target(full, nil)
	if err != nil {
		return storage.PresignedUpload{}, err
	}
	now := s.now()
	secs := int((ttl + time.Second - 1) / time.Second)
	out := storage.PresignedUpload{
		URL:     presign(http.MethodPut, u, cred, s.region, secs, now, signed),
		Method:  http.MethodPut,
		Expires: now.UTC().Add(time.Duration(secs) * time.Second),
	}
	if len(headers) > 0 {
		out.Headers = headers
	}
	return out, nil
}

// PresignPost returns the URL and form fields for a browser POST upload. The
// signed policy pins the key, the size range, the Content-Type, and SSE-KMS.
func (s *Store) PresignPost(ctx context.Context, key string, opts storage.UploadSignOptions) (storage.PresignedPost, error) {
	full, cred, ttl, kms, err := s.uploadSetup(ctx, key, opts)
	if err != nil {
		return storage.PresignedPost{}, err
	}
	u, err := s.target("", nil)
	if err != nil {
		return storage.PresignedPost{}, err
	}
	now := s.now().UTC()
	expires := now.Add(ttl)
	credential := cred.AccessKeyID + "/" + now.Format(dateFormat) + "/" + s.region + "/s3/aws4_request"

	fields := map[string]string{
		"key":              full,
		"x-amz-algorithm":  algorithm,
		"x-amz-credential": credential,
		"x-amz-date":       now.Format(timeFormat),
	}
	if cred.SessionToken != "" {
		fields["x-amz-security-token"] = cred.SessionToken
	}
	if opts.ContentType != "" {
		fields["Content-Type"] = opts.ContentType
	}
	if kms != "" {
		fields["x-amz-server-side-encryption"] = "aws:kms"
		fields["x-amz-server-side-encryption-aws-kms-key-id"] = kms
	}

	conds := []any{map[string]string{"bucket": s.bucket}, []any{"eq", "$key", full}}
	if opts.ContentType != "" {
		conds = append(conds, []any{"eq", "$Content-Type", opts.ContentType})
	}
	if opts.MinSize > 0 || opts.MaxSize > 0 {
		hi := opts.MaxSize
		if hi == 0 {
			hi = maxObjectSize
		}
		conds = append(conds, []any{"content-length-range", opts.MinSize, hi})
	}
	for _, k := range []string{"x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-security-token", "x-amz-server-side-encryption", "x-amz-server-side-encryption-aws-kms-key-id"} {
		if v, ok := fields[k]; ok {
			conds = append(conds, map[string]string{k: v})
		}
	}
	policy, err := json.Marshal(map[string]any{
		"expiration": expires.Format("2006-01-02T15:04:05.000Z"),
		"conditions": conds,
	})
	if err != nil {
		return storage.PresignedPost{}, err
	}
	b64 := base64.StdEncoding.EncodeToString(policy)
	fields["policy"] = b64
	fields["x-amz-signature"] = hmacHex(signingKey(cred.SecretAccessKey, now.Format(dateFormat), s.region), b64)
	return storage.PresignedPost{URL: u.String(), Fields: fields, Expires: expires}, nil
}
