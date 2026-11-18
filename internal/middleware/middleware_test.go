package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"media-api/internal/auth"
)

var ok = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

func TestRequestID(t *testing.T) {
	var seen string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = RequestIDFrom(r.Context()) }))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if len(seen) != 32 || rec.Header().Get(RequestIDHeader) != seen {
		t.Fatalf("generated id = %q / %q", seen, rec.Header().Get(RequestIDHeader))
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(RequestIDHeader, "upstream-req-1234")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != "upstream-req-1234" {
		t.Fatalf("propagated id = %q", seen)
	}

	for _, bad := range []string{"short", "has space in it!", strings.Repeat("a", 65), "<script>alert(1)</script>"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(RequestIDHeader, bad)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if seen == bad {
			t.Errorf("accepted invalid request id %q", bad)
		}
	}
}

func TestAccessLogOmitsSensitiveData(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "CloudFront-Signature", Value: "SECRET-SIGNATURE"})
		w.WriteHeader(http.StatusCreated)
	}), RequestID, AccessLog(logger))
	req := httptest.NewRequest(http.MethodPost, "/v1/media/x/playback-session?token=SECRET-QUERY", nil)
	req.Header.Set("Authorization", "Bearer SECRET-TOKEN")
	req.Header.Set("Cookie", "CloudFront-Policy=SECRET-COOKIE")
	h.ServeHTTP(httptest.NewRecorder(), req)
	out := buf.String()
	if !strings.Contains(out, `"status":201`) {
		t.Fatalf("missing status: %s", out)
	}
	if strings.Contains(out, "SECRET") {
		t.Fatalf("log leaks sensitive data: %s", out)
	}
}

func TestRecover(t *testing.T) {
	var buf bytes.Buffer
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom: internal detail") }),
		RequestID, Recover(slog.New(slog.NewJSONHandler(&buf, nil))))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "internal detail") {
		t.Fatal("panic detail leaked to client")
	}
	if !strings.Contains(buf.String(), "internal detail") {
		t.Fatal("panic not logged")
	}
}

func TestSecurityHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	SecurityHeaders(true)(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, h := range []string{"X-Content-Type-Options", "X-Frame-Options", "Content-Security-Policy", "Referrer-Policy", "Cache-Control", "Strict-Transport-Security"} {
		if rec.Header().Get(h) == "" {
			t.Errorf("missing %s", h)
		}
	}
	rec = httptest.NewRecorder()
	SecurityHeaders(false)(ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS set in local mode")
	}
}

func TestCORS(t *testing.T) {
	h := CORS([]string{"https://app.example.com"})(ok)

	// Allowed simple request.
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.Header.Set("Origin", "https://app.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" || rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("allowed origin headers: %v", rec.Header())
	}

	// Allowed preflight.
	req = httptest.NewRequest(http.MethodOptions, "/v1/media/x/playback-session", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatalf("preflight: %d %v", rec.Code, rec.Header())
	}

	// Disallowed origin: never echoed, never wildcard.
	for _, origin := range []string{"https://evil.example.com", "https://app.example.com.evil.com", "null"} {
		req = httptest.NewRequest(http.MethodGet, "/v1/me", nil)
		req.Header.Set("Origin", origin)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if v := rec.Header().Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("%s: ACAO = %q", origin, v)
		}
		req = httptest.NewRequest(http.MethodOptions, "/v1/me", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s preflight: %d", origin, rec.Code)
		}
	}

	// No Origin: passes through with Vary.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Vary") != "Origin" {
		t.Fatalf("no-origin: %d %v", rec.Code, rec.Header())
	}
}

func TestMaxBodyBytes(t *testing.T) {
	var readErr error
	h := MaxBodyBytes(10)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, readErr = io.ReadAll(r.Body) }))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("a", 100))))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared length: %d", rec.Code)
	}
	// Chunked body without Content-Length is cut off by MaxBytesReader.
	req := httptest.NewRequest(http.MethodPost, "/", io.MultiReader(strings.NewReader(strings.Repeat("a", 100))))
	req.ContentLength = -1
	h.ServeHTTP(httptest.NewRecorder(), req)
	var mbe *http.MaxBytesError
	if !errors.As(readErr, &mbe) {
		t.Fatalf("chunked: %v", readErr)
	}
}

func TestTimeout(t *testing.T) {
	var deadline time.Time
	Timeout(time.Second)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { deadline, _ = r.Context().Deadline() })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if time.Until(deadline) > time.Second || deadline.IsZero() {
		t.Fatalf("deadline = %v", deadline)
	}
}

func TestKeyedLimiter(t *testing.T) {
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := NewKeyedLimiter(rate.Limit(1), 2)
	l.now = func() time.Time { return clock }

	for i := range 2 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("burst request %d denied", i)
		}
	}
	if ok, retry := l.Allow("a"); ok || retry <= 0 {
		t.Fatal("third request allowed")
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("independent key denied")
	}
	clock = clock.Add(time.Second)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("token not refilled")
	}

	// Idle entries are swept; a full table fails closed for new keys.
	l.maxEntries = 2
	if ok, _ := l.Allow("c"); ok {
		t.Fatal("new key allowed with full table")
	}
	clock = clock.Add(time.Hour)
	if ok, _ := l.Allow("c"); !ok {
		t.Fatal("sweep did not free entries")
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	l := NewKeyedLimiter(rate.Every(time.Minute), 1)
	h := RateLimit(l, func(*http.Request) string { return "k" })(ok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second: %d %v", rec.Code, rec.Header())
	}
	// Empty key bypasses limiting.
	h = RateLimit(l, func(*http.Request) string { return "" })(ok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatal("empty key limited")
	}
}

func TestClientIP(t *testing.T) {
	r := ClientIPResolver{Trusted: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}}
	mk := func(remote string, xff ...string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = remote
		for _, v := range xff {
			req.Header.Add("X-Forwarded-For", v)
		}
		return req
	}
	cases := []struct {
		req  *http.Request
		want string
	}{
		{mk("203.0.113.5:1234"), "203.0.113.5"},
		{mk("203.0.113.5:1234", "1.1.1.1"), "203.0.113.5"},              // untrusted peer: XFF ignored
		{mk("10.20.1.1:80", "198.51.100.7"), "198.51.100.7"},            // via trusted ALB
		{mk("10.20.1.1:80", "6.6.6.6, 198.51.100.7"), "198.51.100.7"},   // client-prepended spoof ignored
		{mk("10.20.1.1:80", "198.51.100.7, 10.20.3.3"), "198.51.100.7"}, // multiple trusted hops
		{mk("10.20.1.1:80", "garbage"), "10.20.1.1"},                    // unparsable XFF
		{mk("[::ffff:203.0.113.9]:443"), "203.0.113.9"},                 // IPv4-mapped
		{mk("not-an-ip"), "not-an-ip"},
	}
	for i, c := range cases {
		if got := r.ClientIP(c.req); got != c.want {
			t.Errorf("case %d: %s, want %s", i, got, c.want)
		}
	}
	if got := (ClientIPResolver{}).ClientIP(mk("10.20.1.1:80", "1.2.3.4")); got != "10.20.1.1" {
		t.Errorf("no trusted proxies: %s", got)
	}
}

type stubVerifier struct {
	p   *auth.Principal
	err error
	got string
}

func (s *stubVerifier) Verify(_ context.Context, tok string) (*auth.Principal, error) {
	s.got = tok
	return s.p, s.err
}

func TestAuthenticate(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var seen *auth.Principal
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = auth.PrincipalFrom(r.Context()) })

	v := &stubVerifier{p: &auth.Principal{Subject: "user-alice"}}
	h := Authenticate(v, logger)(next)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "bearer abc.def.ghi")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seen == nil || seen.Subject != "user-alice" || v.got != "abc.def.ghi" {
		t.Fatalf("valid: %d %+v %q", rec.Code, seen, v.got)
	}
	if SubjectKey(req.WithContext(auth.WithPrincipal(req.Context(), seen))) != "sub:user-alice" || SubjectKey(req) != "" {
		t.Fatal("SubjectKey")
	}

	headers := [][]string{nil, {"Basic dXNlcjpwYXNz"}, {"Bearer"}, {"Bearer "}, {"Bearer a b"}, {"Bearer a", "Bearer b"}, {"Token abc"}}
	for _, hs := range headers {
		seen = nil
		req := httptest.NewRequest(http.MethodGet, "/?access_token=abc.def.ghi&user=user-alice", nil)
		req.Header.Set("Cookie", "token=abc.def.ghi")
		for _, hv := range hs {
			req.Header.Add("Authorization", hv)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || seen != nil || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("headers %q: %d", hs, rec.Code)
		}
	}

	for _, err := range []error{auth.ErrInvalidToken, errors.New("other")} {
		h = Authenticate(&stubVerifier{err: err}, logger)(next)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer abc")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), err.Error()) {
			t.Errorf("verifier error %v: %d %s", err, rec.Code, rec.Body.String())
		}
	}
}
