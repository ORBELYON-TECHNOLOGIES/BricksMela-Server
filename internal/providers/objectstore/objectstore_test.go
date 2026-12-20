package objectstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The signer reproduces AWS's published presigned-URL example (Amazon S3
// API reference, "Authenticating Requests: Using Query Parameters"): the same
// keys, time and object must give the documented signature.
func TestPresignMatchesAWSExample(t *testing.T) {
	r := &R2{Endpoint: "https://examplebucket.s3.amazonaws.com", AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1",
		Now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }}
	got, err := r.presign(http.MethodGet, "", "test.txt", 86400*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got)
	if sig := u.Query().Get("X-Amz-Signature"); sig != "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404" {
		t.Fatalf("signature %s\n%s", sig, got)
	}
}

func TestPresignedPutBindsTypeAndSize(t *testing.T) {
	r := NewR2("", "https://acct.r2.cloudflarestorage.com", "key", "secret")
	r.Now = func() time.Time { return time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC) }
	got, err := r.PresignPut("uploads", "u/1 a.webp", "image/webp", 2048, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got)
	q := u.Query()
	if u.EscapedPath() != "/uploads/u/1%20a.webp" || q.Get("X-Amz-Expires") != "600" ||
		q.Get("X-Amz-SignedHeaders") != "content-length;content-type;host" ||
		!strings.HasPrefix(q.Get("X-Amz-Credential"), "key/20261123/auto/s3/aws4_request") {
		t.Fatalf("presigned PUT: %s", got)
	}
	if _, err := (&R2{}).PresignGet("b", "k", time.Minute); err == nil {
		t.Fatal("an unconfigured store must refuse")
	}
}

// Get, Put and Delete send signed requests and map statuses.
func TestObjectCalls(t *testing.T) {
	stored := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") ||
			req.Header.Get("X-Amz-Content-Sha256") == "" || req.Header.Get("X-Amz-Date") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch req.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(req.Body)
			stored[req.URL.Path] = b
		case http.MethodGet:
			b, ok := stored[req.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(b)
		case http.MethodDelete:
			delete(stored, req.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	r := NewR2("", srv.URL, "key", "secret")
	ctx := context.Background()
	if err := r.Put(ctx, "private", "photos/a.webp", "image/webp", []byte("RIFF....WEBP")); err != nil {
		t.Fatal(err)
	}
	b, err := r.Get(ctx, "private", "photos/a.webp", 1024)
	if err != nil || string(b) != "RIFF....WEBP" {
		t.Fatalf("get: %q %v", b, err)
	}
	if _, err := r.Get(ctx, "private", "photos/a.webp", 4); err == nil {
		t.Fatal("an object over the size limit must be refused")
	}
	if err := r.Delete(ctx, "private", "photos/a.webp"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(ctx, "private", "photos/a.webp", 1024); err != ErrNotFound {
		t.Fatalf("after delete: %v", err)
	}
}
