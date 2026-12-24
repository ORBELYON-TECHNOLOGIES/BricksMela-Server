// Package httpx holds the HTTP plumbing shared by every module: one error
// format, JSON in and out, request IDs, timing, panics and client identity.
// Handlers only validate input, check permissions, call a service and write
// the response (section 21.2).
package httpx

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/secure"
)

// Handler is an http.HandlerFunc that returns its error instead of writing it.
type Handler func(w http.ResponseWriter, r *http.Request) error

// H adapts a Handler, writing any error in the one error format.
func H(h Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			WriteError(w, r, err)
		}
	}
}

type ctxKey int

const (
	requestIDKey ctxKey = iota
	clientKey
)

// RequestID returns the request's ID (set by Middleware).
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

// WriteError writes err in the one error format. Unknown errors are logged
// with the request ID and shown to the user as INTERNAL, never verbatim.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	e := apperr.As(err)
	if e == nil {
		if errors.Is(err, context.Canceled) {
			// The client went away; nothing useful to send.
			return
		}
		switch {
		case db.Lost(err):
			// The database connection went away (a restart or failover):
			// temporary, so the app is told to retry shortly.
			slog.WarnContext(r.Context(), "database connection lost", "err", err, "path", r.URL.Path, "requestId", RequestID(r.Context()))
			e = apperr.Retry(apperr.Unavailable, time.Second)
		case errors.Is(err, secure.ErrBusy):
			// More sign-ins at once than the password hasher takes: the
			// app is told to try again shortly.
			slog.WarnContext(r.Context(), "password hashing at capacity", "path", r.URL.Path, "requestId", RequestID(r.Context()))
			e = apperr.Retry(apperr.Unavailable, 2*time.Second)
		case errors.Is(err, context.DeadlineExceeded):
			slog.ErrorContext(r.Context(), "request failed", "err", err, "path", r.URL.Path, "requestId", RequestID(r.Context()))
			e = apperr.New(apperr.Unavailable)
		default:
			slog.ErrorContext(r.Context(), "request failed", "err", err, "path", r.URL.Path, "requestId", RequestID(r.Context()))
			e = apperr.New(apperr.Internal)
		}
	}
	if e.RetryAfter > 0 {
		secs := int((e.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	body := map[string]any{
		"code":      e.Code,
		"message":   e.Message,
		"requestId": RequestID(r.Context()),
	}
	if len(e.Fields) > 0 {
		body["fields"] = e.Fields
	}
	w.Header().Set("Cache-Control", "no-store")
	if e.SwitchedOff {
		markSwitchedOff(w)
	}
	WriteJSON(w, e.Status(), map[string]any{"error": body})
}

// markSwitchedOff tells the writer that counts requests that this answer is
// a decision and not a fault (apperr.Error.SwitchedOff). Middleware may have
// wrapped that writer, so each layer is asked in turn.
func markSwitchedOff(w http.ResponseWriter) {
	for w != nil {
		if m, ok := w.(interface{ SwitchedOff() }); ok {
			m.SwitchedOff()
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// WriteJSON writes v as compact JSON.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// OK writes 200 with v, marked private: responses may be shaped by who asks.
func OK(w http.ResponseWriter, v any) error {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	WriteJSON(w, http.StatusOK, v)
	return nil
}

// NoContent writes 204.
func NoContent(w http.ResponseWriter) error {
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// Public marks a response that is identical for everyone (free-preview data,
// catalogues) as cacheable at the edge for maxAge (section 21.3).
func Public(w http.ResponseWriter, maxAge time.Duration) {
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(maxAge/time.Second)))
}

// DefaultBodyLimit caps JSON bodies; larger payloads use their own limit.
const DefaultBodyLimit = 64 << 10

// Decode reads a JSON body of at most limit bytes into v. Unknown fields are
// allowed so newer apps keep working (backward compatibility, section 25.1).
func Decode(r *http.Request, v any, limit int64) error {
	if limit <= 0 {
		limit = DefaultBodyLimit
	}
	body := http.MaxBytesReader(nil, r.Body, limit)
	dec := json.NewDecoder(body)
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return apperr.Msg(apperr.BadRequest, "A request body is required.")
		}
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return apperr.Msg(apperr.BadRequest, "The request is too large.")
		}
		return apperr.New(apperr.BadRequest)
	}
	if dec.More() {
		return apperr.New(apperr.BadRequest)
	}
	return nil
}

// DecodeOptional is Decode that accepts an empty body.
func DecodeOptional(r *http.Request, v any, limit int64) error {
	if r.ContentLength == 0 {
		return nil
	}
	err := Decode(r, v, limit)
	if e := apperr.As(err); e != nil && e.Message == "A request body is required." {
		return nil
	}
	return err
}

// Client describes who is calling, for rate limits and audit (never logged
// with personal data).
type Client struct {
	IP      string
	Device  string // the app's random install ID, if sent
	Version string
	// Browser reports a web browser (the admin web panel) rather than an app.
	Browser bool
}

// Network is what rate limits count an address by: the address itself for
// IPv4, and the /64 it is in for IPv6. A single subscriber is given a whole
// /64, so counting each IPv6 address on its own would give a script a new
// budget with every request.
func (c Client) Network() string {
	if strings.IndexByte(c.IP, ':') < 0 {
		return c.IP
	}
	a, err := netip.ParseAddr(c.IP)
	if err != nil {
		return c.IP
	}
	if a.Is4In6() {
		return a.Unmap().String()
	}
	p, err := a.Prefix(64)
	if err != nil {
		return c.IP
	}
	return p.Addr().String()
}

// ClientOf returns the caller description set by Middleware.
func ClientOf(ctx context.Context) Client {
	c, _ := ctx.Value(clientKey).(Client)
	return c
}

// Middleware wraps every request: request ID, client identity, timing,
// security headers, a time budget and panic recovery.
func Middleware(trustCloudflare bool, budget time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			id := r.Header.Get("X-Request-Id")
			if !validRequestID(id) {
				id = newRequestID()
			}
			client := Client{
				IP:      clientIP(r, trustCloudflare),
				Device:  limited(r.Header.Get("X-Device-Id"), 64),
				Version: limited(r.Header.Get("X-Client-Version"), 32),
				Browser: strings.Contains(r.Header.Get("User-Agent"), "Mozilla/"),
			}
			ctx := context.WithValue(r.Context(), requestIDKey, id)
			ctx = context.WithValue(ctx, clientKey, client)
			ctx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()

			h := w.Header()
			h.Set("X-Request-Id", id)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
			tw := &timingWriter{ResponseWriter: w, start: start}
			defer func() {
				if p := recover(); p != nil {
					if p == http.ErrAbortHandler {
						panic(p)
					}
					slog.ErrorContext(ctx, "panic", "panic", fmt.Sprint(p), "stack", string(debug.Stack()), "requestId", id)
					if !tw.wrote {
						WriteError(tw, r.WithContext(ctx), apperr.New(apperr.Internal))
					}
				}
			}()
			next.ServeHTTP(tw, r.WithContext(ctx))
		})
	}
}

// timingWriter adds Server-Timing (section 21.3: every response is measured).
type timingWriter struct {
	http.ResponseWriter
	start time.Time
	wrote bool
}

func (t *timingWriter) WriteHeader(status int) {
	if !t.wrote {
		t.wrote = true
		ms := float64(time.Since(t.start).Microseconds()) / 1000
		t.Header().Set("Server-Timing", "app;dur="+strconv.FormatFloat(ms, 'f', 2, 64))
	}
	t.ResponseWriter.WriteHeader(status)
}

func (t *timingWriter) Write(b []byte) (int, error) {
	if !t.wrote {
		t.WriteHeader(http.StatusOK)
	}
	return t.ResponseWriter.Write(b)
}

func (t *timingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func clientIP(r *http.Request, trustCloudflare bool) string {
	if trustCloudflare {
		if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); net.ParseIP(ip) != nil {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func validRequestID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func limited(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

// IdempotencyKey returns the Idempotency-Key header, required on retried
// writes (section 25.1): 16 to 128 visible characters.
func IdempotencyKey(r *http.Request) (string, error) {
	k := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(k) < 16 || len(k) > 128 {
		return "", apperr.Msg(apperr.BadRequest, "An Idempotency-Key header is required.")
	}
	for _, c := range k {
		if c <= ' ' || c > '~' {
			return "", apperr.Msg(apperr.BadRequest, "The Idempotency-Key header is not valid.")
		}
	}
	return k, nil
}

// RequestHash is the fingerprint kept with an Idempotency-Key: the SHA-256 of
// the request as it was read, and of anything else that says what it is for
// (a listing in the path). A retry sends the same request, so it has the same
// fingerprint.
func RequestHash(request any, also ...string) ([]byte, error) {
	b, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(b)
	for _, a := range also {
		h.Write([]byte{0})
		h.Write([]byte(a))
	}
	return h.Sum(nil), nil
}

// SameRequest refuses an Idempotency-Key that was first used for a different
// request: answering it with the first result would tell the caller that
// something was done which was not. A row written before fingerprints were
// kept has none and is accepted.
func SameRequest(stored, sent []byte) error {
	if len(stored) == 0 || bytes.Equal(stored, sent) {
		return nil
	}
	return apperr.Msg(apperr.Conflict, "This request was already sent with different details. Please start it again.")
}

// Admission caps the requests in progress at once (load shedding). Past the
// cap a request waits up to wait for a free slot, then is refused at once
// with 503 and Retry-After instead of queueing: an overloaded server keeps
// answering what it admits quickly, and the excess is retried by the app,
// rather than every request slowing to seconds and timing out.
func Admission(limit int, wait time.Duration) func(http.Handler) http.Handler {
	slots := make(chan struct{}, max(limit, 1))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case slots <- struct{}{}:
			default:
				timer := time.NewTimer(wait)
				select {
				case slots <- struct{}{}:
					timer.Stop()
				case <-timer.C:
					WriteError(w, r, apperr.Retry(apperr.Unavailable, time.Second))
					return
				case <-r.Context().Done():
					timer.Stop()
					return
				}
			}
			defer func() { <-slots }()
			next.ServeHTTP(w, r)
		})
	}
}
