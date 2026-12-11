package server

import (
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fujipic/internal/config"
	"fujipic/internal/storage"
)

// These helpers consume user-controlled filenames, so their outputs must be
// safe in every sink: html/template, hand-built Markdown, JSON.
func TestLimiterCleansExpiredEntriesPeriodically(t *testing.T) {
	t.Parallel()
	l := newLimiter()
	if !l.allow("login:expired", 1, time.Minute) {
		t.Fatal("expired seed key should be allowed")
	}
	if !l.allow("login:live", 1, time.Minute) {
		t.Fatal("live seed key should be allowed")
	}

	now := time.Now()
	familyKey := fmt.Sprintf("login/1/%d", time.Minute)
	expiredFP := sha256.Sum256([]byte("login:expired"))
	liveFP := sha256.Sum256([]byte("login:live"))
	triggerFP := sha256.Sum256([]byte("login:trigger"))

	l.mu.Lock()
	f := l.families[familyKey]
	if f == nil || len(f.entries) != 2 || len(f.entries) >= maxLimitKeys {
		l.mu.Unlock()
		t.Fatalf("unexpected seeded family state: %+v", f)
	}
	expiredEntry := f.entries[expiredFP]
	expiredEntry.reset = now.Add(-time.Second)
	f.entries[expiredFP] = expiredEntry
	f.nextCleanup = now.Add(-time.Second)
	l.mu.Unlock()

	if !l.allow("login:trigger", 1, time.Minute) {
		t.Fatal("trigger key should be allowed")
	}

	l.mu.Lock()
	_, expiredExists := f.entries[expiredFP]
	liveEntry, liveExists := f.entries[liveFP]
	_, triggerExists := f.entries[triggerFP]
	entryCount := len(f.entries)
	nextCleanup := f.nextCleanup
	l.mu.Unlock()

	if expiredExists {
		t.Fatal("periodic sweep did not remove expired entry")
	}
	if !liveExists || liveEntry.count != 1 {
		t.Fatalf("live entry corrupted: exists=%v entry=%+v", liveExists, liveEntry)
	}
	if !triggerExists || entryCount != 2 {
		t.Fatalf("unexpected entries after sweep: triggerExists=%v count=%d", triggerExists, entryCount)
	}
	if !nextCleanup.After(now) {
		t.Fatalf("nextCleanup %v was not rescheduled past %v", nextCleanup, now)
	}
	if l.allow("login:live", 1, time.Minute) {
		t.Fatal("live key budget was bypassed")
	}
	if !l.allow("login:expired", 1, time.Minute) {
		t.Fatal("re-admitted expired key should be allowed")
	}
}

func TestClientIPTrustedProxy(t *testing.T) {
	t.Parallel()
	s := &Server{cfg: &config.Config{
		TrustProxy:        true,
		TrustedProxyCIDRs: []string{"127.0.0.0/8"},
		ClientIPHeader:    "CF-Connecting-IP",
	}}

	direct := httptest.NewRequest(http.MethodGet, "/", nil)
	direct.RemoteAddr = "203.0.113.10:1234"
	direct.Header.Set("CF-Connecting-IP", "198.51.100.20")
	if got := s.clientIP(direct); got != "203.0.113.10" {
		t.Fatalf("untrusted direct IP = %q, want forged header ignored", got)
	}

	trusted := httptest.NewRequest(http.MethodGet, "/", nil)
	trusted.RemoteAddr = "127.0.0.1:1234"
	trusted.Header.Set("CF-Connecting-IP", "198.51.100.20")
	if got := s.clientIP(trusted); got != "198.51.100.20" {
		t.Fatalf("trusted proxy IP = %q, want forwarded client IP", got)
	}
}

func TestClientIPIgnoresSpoofedForwardedChain(t *testing.T) {
	t.Parallel()
	s := &Server{cfg: &config.Config{
		TrustProxy:        true,
		TrustedProxyCIDRs: []string{"127.0.0.0/8", "10.0.0.0/8"},
		ClientIPHeader:    "X-Forwarded-For",
	}}

	// A proxy that preserves incoming values and appends the real peer puts
	// attacker-supplied entries first. The nearest untrusted hop is the only
	// address the proxy chain can vouch for.
	spoofed := httptest.NewRequest(http.MethodGet, "/", nil)
	spoofed.RemoteAddr = "127.0.0.1:1234"
	spoofed.Header.Set("X-Forwarded-For", "198.51.100.99, 203.0.113.7")
	if got := s.clientIP(spoofed); got != "203.0.113.7" {
		t.Fatalf("multi-value forwarded IP = %q, want nearest untrusted hop", got)
	}

	// Skip trusted proxies at the right of the chain instead of reporting
	// their address as the client.
	chained := httptest.NewRequest(http.MethodGet, "/", nil)
	chained.RemoteAddr = "127.0.0.1:1234"
	chained.Header.Set("X-Forwarded-For", "198.51.100.20, 127.0.0.5")
	if got := s.clientIP(chained); got != "198.51.100.20" {
		t.Fatalf("chained forwarded IP = %q, want first untrusted hop from the right", got)
	}

	// With every hop inside the trusted ranges the leftmost address remains
	// the best available origin.
	allTrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	allTrusted.RemoteAddr = "127.0.0.1:1234"
	allTrusted.Header.Set("X-Forwarded-For", "10.1.2.3, 127.0.0.5")
	if got := s.clientIP(allTrusted); got != "10.1.2.3" {
		t.Fatalf("all-trusted forwarded IP = %q, want leftmost origin", got)
	}

	// IPv4-mapped IPv6 peer and header entries must be unmapped consistently.
	mappedPeer := httptest.NewRequest(http.MethodGet, "/", nil)
	mappedPeer.RemoteAddr = "[::ffff:127.0.0.1]:1234"
	mappedPeer.Header.Set("X-Forwarded-For", "198.51.100.20, ::ffff:127.0.0.5")
	if got := s.clientIP(mappedPeer); got != "198.51.100.20" {
		t.Fatalf("mapped peer + mapped trusted hop = %q, want 198.51.100.20", got)
	}

	mappedUntrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	mappedUntrusted.RemoteAddr = "[::ffff:203.0.113.10]:1234"
	mappedUntrusted.Header.Set("X-Forwarded-For", "198.51.100.20")
	if got := s.clientIP(mappedUntrusted); got != "203.0.113.10" {
		t.Fatalf("mapped untrusted peer = %q, want 203.0.113.10", got)
	}

	mappedClient := httptest.NewRequest(http.MethodGet, "/", nil)
	mappedClient.RemoteAddr = "127.0.0.1:1234"
	mappedClient.Header.Set("X-Forwarded-For", "::ffff:198.51.100.20")
	if got := s.clientIP(mappedClient); got != "198.51.100.20" {
		t.Fatalf("mapped client IP = %q, want 198.51.100.20", got)
	}

	// Multiple X-Forwarded-For header lines must be combined in order so an
	// earlier spoofed line cannot hide a later proxy-appended header line.
	multiHeader := httptest.NewRequest(http.MethodGet, "/", nil)
	multiHeader.RemoteAddr = "127.0.0.1:1234"
	multiHeader.Header.Add("X-Forwarded-For", "198.51.100.99")
	multiHeader.Header.Add("X-Forwarded-For", "203.0.113.7")
	if got := s.clientIP(multiHeader); got != "203.0.113.7" {
		t.Fatalf("multi-header XFF = %q, want 203.0.113.7", got)
	}

	multiHeaderChained := httptest.NewRequest(http.MethodGet, "/", nil)
	multiHeaderChained.RemoteAddr = "127.0.0.1:1234"
	multiHeaderChained.Header.Add("X-Forwarded-For", "198.51.100.99")
	multiHeaderChained.Header.Add("X-Forwarded-For", "203.0.113.7, ::ffff:127.0.0.5")
	if got := s.clientIP(multiHeaderChained); got != "203.0.113.7" {
		t.Fatalf("multi-header chained XFF = %q, want 203.0.113.7", got)
	}
}

func TestTruncatePreservesUTF8(t *testing.T) {
	t.Parallel()
	got := truncate(strings.Repeat("汉字", 100), 80)
	if utf8.RuneCountInString(got) != 80 || !utf8.ValidString(got) {
		t.Fatalf("truncated Unicode output is damaged: count=%d valid=%v", utf8.RuneCountInString(got), utf8.ValidString(got))
	}
}

func TestDisplayNameStripsControlChars(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"cat.png":      "cat.png",
		"a\nb\rc.png":  "abc.png",
		"a\tb.png":     "ab.png",
		"图片.png":       "图片.png",
		"":             "image",
		"   ":          "image",
		"\x00\x1f":     "image",
		"a\x7fb.png":   "ab.png",
		"a\u0085b.png": "ab.png", // C1 control
		"a\u202Eb.png": "ab.png", // right-to-left override
		"a\u200Bb.png": "ab.png", // zero-width space
		"a\u2028b.png": "ab.png", // line separator
		"a\u2066b.png": "ab.png", // left-to-right isolate
	}
	for in, want := range cases {
		if got := displayName(in); got != want {
			t.Errorf("displayName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMarkdownForEscapes(t *testing.T) {
	t.Parallel()
	url := "https://img.example.com/i/x.png"
	md := markdownFor("a]b[c.png", url)
	if !strings.Contains(md, `a\]b\[c.png`) {
		t.Errorf("brackets not escaped: %s", md)
	}
	md = markdownFor("a\\]b.png", url)
	if !strings.Contains(md, `a\\\]b.png`) {
		t.Errorf("backslash+bracket not escaped: %s", md)
	}
	md = markdownFor("a\nb.png", url)
	if strings.ContainsAny(md, "\r\n") {
		t.Errorf("newline survives in markdown: %q", md)
	}
	if md != "![ab.png]("+url+")" {
		t.Errorf("markdown = %q", md)
	}
}

func TestHTMLForEscapes(t *testing.T) {
	t.Parallel()
	url := "https://img.example.com/i/x.png"
	html := htmlFor(`<script>alert("x")</script>.png`, url)
	if strings.Contains(html, "<script>") {
		t.Errorf("raw script tag survives: %s", html)
	}
	for _, want := range []string{"&lt;script&gt;", "&#34;", "&lt;/script&gt;"} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q in %s", want, html)
		}
	}
	if strings.ContainsAny(html, "\r\n") {
		t.Errorf("control char in html embed: %q", html)
	}
}

func TestValidOriginNormalizesDefaultPorts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		base   string
		origin string
		want   bool
	}{
		{"https://example.com", "https://example.com", true},
		{"https://example.com:443", "https://example.com", true},
		{"https://example.com", "https://example.com:443", true},
		{"http://example.com:80", "http://example.com", true},
		{"https://example.com:8443", "https://example.com:8443", true},
		{"https://example.com", "https://example.com:8443", false},
		{"https://example.com", "http://example.com", false},
		{"https://example.com", "https://evil.example.com", false},
		{"https://example.com", "null", false},
		{"https://example.com", "", true}, // non-browser client without Origin
		{"https://example.com", "https://EXAMPLE.com", true},
	}
	for _, c := range cases {
		s := &Server{cfg: &config.Config{AppBaseURL: c.base}}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := s.validOrigin(r); got != c.want {
			t.Errorf("base=%q origin=%q: validOrigin = %v, want %v", c.base, c.origin, got, c.want)
		}
	}
}

func TestNotModifiedHonorsIfNoneMatchPrecedence(t *testing.T) {
	t.Parallel()
	lastModified := time.Unix(1_700_000_000, 0).UTC()
	obj := &storage.Object{ETag: `"abc"`, LastModified: lastModified}
	since := lastModified.Add(time.Hour).Format(http.TimeFormat)
	makeRequest := func(inm, ims string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/i/key", nil)
		if inm != "" {
			r.Header.Set("If-None-Match", inm)
		}
		if ims != "" {
			r.Header.Set("If-Modified-Since", ims)
		}
		return r
	}

	if !notModified(makeRequest(`"abc"`, ""), obj) {
		t.Fatal("matching ETag did not produce 304")
	}
	if !notModified(makeRequest(`W/"abc"`, ""), obj) {
		t.Fatal("weak matching ETag did not produce 304")
	}
	if !notModified(makeRequest("*", ""), obj) {
		t.Fatal("If-None-Match: * did not produce 304")
	}
	// RFC 9110 §13.1.3: a present If-None-Match that does not match must
	// suppress the If-Modified-Since fallback.
	if notModified(makeRequest(`"other"`, since), obj) {
		t.Fatal("non-matching ETag fell back to If-Modified-Since")
	}
	if !notModified(makeRequest("", since), obj) {
		t.Fatal("If-Modified-Since alone did not produce 304")
	}
	if notModified(makeRequest(`"other"`, ""), obj) {
		t.Fatal("non-matching ETag produced 304")
	}
	// An object without an ETag cannot satisfy If-None-Match, even when the
	// date header would otherwise match.
	if notModified(makeRequest(`"abc"`, since), &storage.Object{LastModified: lastModified}) {
		t.Fatal("ETag-less object fell back to If-Modified-Since")
	}
}

func TestWriteObjectHeadersAddsContentRangeForUnsatisfiableRange(t *testing.T) {
	t.Parallel()
	h := make(http.Header)
	writeObjectHeaders(h, &storage.Object{StatusCode: http.StatusRequestedRangeNotSatisfiable}, "image/png", 123)
	if got := h.Get("Content-Range"); got != "bytes */123" {
		t.Fatalf("Content-Range = %q, want %q", got, "bytes */123")
	}
	if got := h.Get("Content-Length"); got != "" {
		t.Fatalf("416 Content-Length = %q, want empty", got)
	}

	// A backend-provided range always wins over the metadata fallback.
	h = make(http.Header)
	writeObjectHeaders(h, &storage.Object{
		StatusCode:   http.StatusRequestedRangeNotSatisfiable,
		ContentRange: "bytes */999",
	}, "image/png", 123)
	if got := h.Get("Content-Range"); got != "bytes */999" {
		t.Fatalf("backend Content-Range = %q, want %q", got, "bytes */999")
	}
}

func TestStatusWriterKeepsFirstStatus(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	w := &statusWriter{ResponseWriter: rec, status: http.StatusOK}
	w.WriteHeader(http.StatusCreated)
	w.WriteHeader(http.StatusInternalServerError)
	if w.status != http.StatusCreated {
		t.Fatalf("logged status = %d, want first status 201", w.status)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("response status = %d, want 201", rec.Code)
	}

	// A handler that writes without an explicit WriteHeader reports 200.
	rec = httptest.NewRecorder()
	w = &statusWriter{ResponseWriter: rec, status: http.StatusOK}
	if _, err := w.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if w.status != http.StatusOK || rec.Code != http.StatusOK {
		t.Fatalf("implicit status = %d/%d, want 200/200", w.status, rec.Code)
	}
}

func TestWriteUploadErrorMapsMaxBytesError(t *testing.T) {
	t.Parallel()
	s := &Server{
		cfg: &config.Config{MaxUploadBytes: 123},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	rec := httptest.NewRecorder()
	s.writeUploadError(rec, fmt.Errorf("write temp file: %w", &http.MaxBytesError{Limit: 123}))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "file_too_large") {
		t.Fatalf("body = %s, want file_too_large", body)
	}
}
