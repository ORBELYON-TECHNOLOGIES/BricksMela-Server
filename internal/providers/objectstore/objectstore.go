// Package objectstore talks to Cloudflare R2 (S3-compatible) with AWS
// Signature Version 4: presigned upload URLs locked to one object, content
// type and exact size (SEC-10), short-lived signed download URLs (SEC-15,
// 10 minutes), and server-side get, put and delete for the worker. Files are
// never kept on the server's disk (section 23).
package objectstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Store is the ObjectStore interface of section 23.
type Store interface {
	PresignPut(bucket, key, contentType string, size int64, ttl time.Duration) (string, error)
	PresignGet(bucket, key string, ttl time.Duration) (string, error)
	Get(ctx context.Context, bucket, key string, maxBytes int64) ([]byte, error)
	Put(ctx context.Context, bucket, key, contentType string, body []byte) error
	Delete(ctx context.Context, bucket, key string) error
}

// ErrNotFound is returned by Get for a missing object.
var ErrNotFound = errors.New("objectstore: not found")

// R2 implements Store.
type R2 struct {
	Endpoint  string // https://<account>.r2.cloudflarestorage.com
	AccessKey string
	SecretKey string
	// Region is "auto" for R2 (the default when empty).
	Region string
	Client *http.Client
	Now    func() time.Time
}

// NewR2 builds the client for an account (or an explicit endpoint in tests).
func NewR2(accountID, endpoint, accessKey, secretKey string) *R2 {
	if endpoint == "" && accountID != "" {
		endpoint = "https://" + accountID + ".r2.cloudflarestorage.com"
	}
	return &R2{Endpoint: strings.TrimRight(endpoint, "/"), AccessKey: accessKey, SecretKey: secretKey,
		Client: &http.Client{Timeout: 30 * time.Second}, Now: time.Now}
}

const service = "s3"

func (r *R2) region() string {
	if r.Region == "" {
		return "auto"
	}
	return r.Region
}

func (r *R2) configured() error {
	if r.Endpoint == "" || r.AccessKey == "" || r.SecretKey == "" {
		return errors.New("objectstore: not configured")
	}
	return nil
}

func (r *R2) objectURL(bucket, key string) (*url.URL, error) {
	path := "/" + escapePath(key)
	if bucket != "" {
		path = "/" + bucket + path
	}
	u, err := url.Parse(r.Endpoint + path)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// PresignPut returns a URL that accepts exactly one PUT of this object with
// this content type and this exact length before ttl.
func (r *R2) PresignPut(bucket, key, contentType string, size int64, ttl time.Duration) (string, error) {
	return r.presign(http.MethodPut, bucket, key, ttl, map[string]string{
		"content-length": strconv.FormatInt(size, 10),
		"content-type":   contentType,
	})
}

// PresignGet returns a download URL valid for ttl.
func (r *R2) PresignGet(bucket, key string, ttl time.Duration) (string, error) {
	return r.presign(http.MethodGet, bucket, key, ttl, nil)
}

func (r *R2) presign(method, bucket, key string, ttl time.Duration, signed map[string]string) (string, error) {
	if err := r.configured(); err != nil {
		return "", err
	}
	u, err := r.objectURL(bucket, key)
	if err != nil {
		return "", err
	}
	now := r.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	scope := date + "/" + r.region() + "/" + service + "/aws4_request"

	headers := map[string]string{"host": u.Host}
	for k, v := range signed {
		headers[k] = v
	}
	names := sortedKeys(headers)
	q := url.Values{}
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", r.AccessKey+"/"+scope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(ttl/time.Second)))
	q.Set("X-Amz-SignedHeaders", strings.Join(names, ";"))

	canonical := strings.Join([]string{
		method,
		u.EscapedPath(),
		canonicalQuery(q),
		canonicalHeaders(headers, names),
		strings.Join(names, ";"),
		"UNSIGNED-PAYLOAD",
	}, "\n")
	q.Set("X-Amz-Signature", r.signature(date, amzDate, scope, canonical))
	u.RawQuery = canonicalQuery(q)
	return u.String(), nil
}

// Get downloads an object of at most maxBytes.
func (r *R2) Get(ctx context.Context, bucket, key string, maxBytes int64) ([]byte, error) {
	res, err := r.do(ctx, http.MethodGet, bucket, key, "", nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("objectstore: get status %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, errors.New("objectstore: object too large")
	}
	return b, nil
}

// Put uploads an object.
func (r *R2) Put(ctx context.Context, bucket, key, contentType string, body []byte) error {
	res, err := r.do(ctx, http.MethodPut, bucket, key, contentType, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("objectstore: put status %d", res.StatusCode)
	}
	return nil
}

// Delete removes an object; a missing object is not an error.
func (r *R2) Delete(ctx context.Context, bucket, key string) error {
	res, err := r.do(ctx, http.MethodDelete, bucket, key, "", nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent && res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNotFound {
		return fmt.Errorf("objectstore: delete status %d", res.StatusCode)
	}
	return nil
}

func (r *R2) do(ctx context.Context, method, bucket, key, contentType string, body []byte) (*http.Response, error) {
	if err := r.configured(); err != nil {
		return nil, err
	}
	u, err := r.objectURL(bucket, key)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	now := r.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	scope := date + "/" + r.region() + "/" + service + "/aws4_request"

	headers := map[string]string{
		"host":                 u.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if contentType != "" {
		headers["content-type"] = contentType
	}
	names := sortedKeys(headers)
	canonical := strings.Join([]string{
		method, u.EscapedPath(), "", canonicalHeaders(headers, names), strings.Join(names, ";"), payloadHash,
	}, "\n")
	sig := r.signature(date, amzDate, scope, canonical)
	for k, v := range headers {
		if k != "host" {
			req.Header.Set(k, v)
		}
	}
	req.ContentLength = int64(len(body))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		r.AccessKey, scope, strings.Join(names, ";"), sig))
	return r.Client.Do(req)
}

func (r *R2) signature(date, amzDate, scope, canonical string) string {
	h := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA256([]byte("AWS4"+r.SecretKey), date)
	k = hmacSHA256(k, r.region())
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	return hex.EncodeToString(hmacSHA256(k, toSign))
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func canonicalHeaders(h map[string]string, names []string) string {
	var b strings.Builder
	for _, n := range names {
		b.WriteString(n + ":" + strings.TrimSpace(h[n]) + "\n")
	}
	return b.String()
}

// canonicalQuery encodes the query as SigV4 requires: sorted, with spaces as
// %20 and every reserved character escaped.
func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		for _, v := range q[k] {
			parts = append(parts, awsEscape(k)+"="+awsEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func escapePath(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = awsEscape(s)
	}
	return strings.Join(segs, "/")
}
