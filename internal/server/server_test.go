package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"fujipic/internal/auth"
	"fujipic/internal/bucket"
	"fujipic/internal/cdn"
	"fujipic/internal/config"
	"fujipic/internal/db"
	"fujipic/internal/id"
	"fujipic/internal/model"
	"fujipic/internal/server"
	"fujipic/internal/storage"
	"fujipic/internal/store"
	"fujipic/internal/upload"
)

type testEnv struct {
	ts            *httptest.Server
	client        *http.Client
	jar           http.CookieJar
	cfg           *config.Config
	db            *sql.DB
	store         *store.Store
	objects       *storage.Memory
	customObjects map[string]*storage.Memory
	buckets       *bucket.Registry
	uploads       *upload.Service
}

const testStorageEncryptionKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" // 32 bytes

// Existing UI assertions exercise Simplified Chinese explicitly. New locale
// tests set other headers (or use the default transport to test absent headers).
type chineseTransport struct{}

func (chineseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if r.Header.Get("Accept-Language") == "" {
		r.Header.Set("Accept-Language", "zh-CN")
	}
	return http.DefaultTransport.RoundTrip(r)
}

func newTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	return newTestEnvWithLogger(t, mutate, slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func newTestEnvWithLogger(t *testing.T, mutate func(*config.Config), handler slog.Handler) *testEnv {
	return newTestEnvWithServer(t, mutate, handler, nil)
}

func newTestEnvWithServer(t *testing.T, mutate func(*config.Config), handler slog.Handler, configure func(*server.Server)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		AppEnv:                "development",
		AppBaseURL:            "http://example.test",
		ListenAddr:            ":0",
		DatabasePath:          filepath.Join(dir, "test.db"),
		TmpDir:                filepath.Join(dir, "tmp"),
		StorageDriver:         "memory",
		PublicBaseURL:         "http://example.test",
		MaxUploadBytes:        1 << 20,
		MaxImagePixels:        50_000_000,
		MaxImageDimension:     12000,
		DefaultQuotaBytes:     10 << 20,
		AllowOpenRegistration: true,
		SessionTTL:            time.Hour,
		ClientIPHeader:        "CF-Connecting-IP",
		CDNPurgeProvider:      "none",
		LogLevel:              "error",
		StorageEncryptionKey:  testStorageEncryptionKey,
	}
	if mutate != nil {
		mutate(cfg)
	}
	database, err := db.Open(context.Background(), cfg.DatabasePath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	st := store.New(database)
	objects := storage.NewMemory()
	customObjects := make(map[string]*storage.Memory)
	buckets, err := bucket.NewRegistry(st, objects, cfg.StorageEncryptionKey, func(ctx context.Context, b model.StorageBucket, secret string) (storage.Store, error) {
		m := storage.NewMemory()
		customObjects[b.ID] = m
		return m, nil
	}, false)
	if err != nil {
		t.Fatalf("new bucket registry: %v", err)
	}
	if err := buckets.EnsureDefault(context.Background(), "", "us-east-1", "test-bucket", false); err != nil {
		t.Fatalf("ensure default bucket: %v", err)
	}
	up := &upload.Service{
		Store:         st,
		Buckets:       buckets,
		PublicBase:    cfg.PublicBaseURL,
		PublicAliases: cfg.PublicBaseAliases,
		TmpDir:        cfg.TmpDir,
		MaxBytes:      cfg.MaxUploadBytes,
		MaxPixels:     cfg.MaxImagePixels,
		MaxDim:        cfg.MaxImageDimension,
		Log:           slog.New(handler),
	}
	srv, err := server.New(cfg, st, buckets, up, cdn.None{}, slog.New(handler))
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if configure != nil {
		configure(srv)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	cfg.AppBaseURL = ts.URL
	cfg.PublicBaseURL = ts.URL
	up.PublicBase = ts.URL
	jar, _ := cookiejar.New(nil)
	return &testEnv{
		ts: ts, jar: jar, client: &http.Client{Jar: jar, Transport: chineseTransport{}},
		cfg: cfg, db: database, store: st, objects: objects, customObjects: customObjects, buckets: buckets, uploads: up,
	}
}

func (e *testEnv) newClient() *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		panic(err)
	}
	return &http.Client{Jar: jar, Transport: chineseTransport{}}
}

func noRedirectClient(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}

func readBody(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return string(b)
}

func mustNewRequest(t *testing.T, method, rawURL string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, rawURL, err)
	}
	return req
}

func assertFlashRedirect(t *testing.T, resp *http.Response, wantLocation, wantFlash string) {
	t.Helper()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("redirect status = %d, want 303", resp.StatusCode)
	}
	if gotLoc := resp.Header.Get("Location"); gotLoc != wantLocation {
		t.Fatalf("Location = %q, want %q", gotLoc, wantLocation)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "fujipic_flash" {
			raw, err := base64.RawURLEncoding.DecodeString(c.Value)
			if err != nil {
				t.Fatalf("decode flash cookie %q: %v", c.Value, err)
			}
			if string(raw) != wantFlash {
				t.Fatalf("flash = %q, want %q", string(raw), wantFlash)
			}
			return
		}
	}
	t.Fatalf("missing fujipic_flash cookie (want %q)", wantFlash)
}

func (e *testEnv) csrf(t *testing.T, c *http.Client) string {
	t.Helper()
	resp, err := c.Get(e.ts.URL + "/login")
	if err != nil {
		t.Fatalf("get login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK && (resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/dashboard") {
		t.Fatalf("get login status = %d loc = %q, want 200 or 303 /dashboard", resp.StatusCode, resp.Header.Get("Location"))
	}
	u, err := url.Parse(e.ts.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	for _, cookie := range c.Jar.Cookies(u) {
		if cookie.Name == "fujipic_csrf" {
			return cookie.Value
		}
	}
	t.Fatal("csrf cookie not set")
	return ""
}

func (e *testEnv) register(t *testing.T, c *http.Client, email, password, invite string) {
	t.Helper()
	csrf := e.csrf(t, c)
	form := url.Values{"csrf": {csrf}, "email": {email}, "password": {password}}
	if invite != "" {
		form.Set("invite", invite)
	}
	resp, err := c.PostForm(e.ts.URL+"/register", form)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "图库") {
		t.Fatalf("register failed: status=%d body=%s", resp.StatusCode, truncate(string(body), 300))
	}
}

func (e *testEnv) login(t *testing.T, c *http.Client, email, password string) {
	t.Helper()
	csrf := e.csrf(t, c)
	resp, err := c.PostForm(e.ts.URL+"/login", url.Values{
		"csrf": {csrf}, "email": {email}, "password": {password},
	})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "图库") {
		t.Fatalf("login failed: status=%d body=%s", resp.StatusCode, truncate(string(body), 300))
	}
}

type uploadResult struct {
	AlternateURLs []string `json:"alternate_urls"`
	ID            string   `json:"id"`
	BucketID      string   `json:"bucket_id"`
	URL           string   `json:"url"`
	Markdown      string   `json:"markdown"`
	HTML          string   `json:"html"`
	Name          string   `json:"name"`
	MIME          string   `json:"mime"`
	Size          int64    `json:"size"`
	Width         int      `json:"width"`
	Height        int      `json:"height"`
	SHA256        string   `json:"sha256"`
	Deduplicated  bool     `json:"deduplicated"`
}

func (e *testEnv) upload(t *testing.T, c *http.Client, data []byte, filename, csrf, bearer string) (*http.Response, uploadResult) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := mustNewRequest(t, http.MethodPost, e.ts.URL+"/api/v1/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	raw := readBody(t, resp.Body)
	var out uploadResult
	if resp.StatusCode < 300 {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("decode upload result: %v (%s)", err, raw)
		}
	}
	return resp, out
}

func makePNG(t *testing.T, w, h int, noisy bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if noisy {
		buf := make([]byte, w*h*4)
		_, _ = rand.Read(buf)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				i := (y*w + x) * 4
				img.Set(x, y, color.RGBA{buf[i], buf[i+1], buf[i+2], 255})
			}
		}
	} else {
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.Set(x, y, color.RGBA{20, 120, 220, 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRegisterUploadReadDelete(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "user@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	data := makePNG(t, 4, 4, false)

	resp, up := env.upload(t, env.client, data, "pixel.png", csrf, "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201", resp.StatusCode)
	}
	if up.ID == "" || up.URL == "" || up.MIME != "image/png" || up.Width != 4 || up.Height != 4 {
		t.Fatalf("unexpected upload result: %+v", up)
	}

	getResp, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != 200 || !bytes.Equal(body, data) {
		t.Fatalf("image GET status=%d, bytes match=%v", getResp.StatusCode, bytes.Equal(body, data))
	}
	if got := getResp.Header.Get("Cache-Control"); got != "public, max-age=0, must-revalidate" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if getResp.Header.Get("Set-Cookie") != "" {
		t.Fatal("image response must not set cookies")
	}

	headResp, err := http.Head(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	headResp.Body.Close()
	if headResp.StatusCode != 200 || headResp.Header.Get("Content-Length") != fmt.Sprint(len(data)) {
		t.Fatalf("HEAD status=%d length=%s", headResp.StatusCode, headResp.Header.Get("Content-Length"))
	}

	rangeReq, _ := http.NewRequest(http.MethodGet, up.URL, nil)
	rangeReq.Header.Set("Range", "bytes=0-9")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || len(rangeBody) != 10 {
		t.Fatalf("range status=%d len=%d", rangeResp.StatusCode, len(rangeBody))
	}
	if !strings.HasPrefix(rangeResp.Header.Get("Content-Range"), "bytes 0-9/") {
		t.Fatalf("Content-Range = %q", rangeResp.Header.Get("Content-Range"))
	}

	condReq, _ := http.NewRequest(http.MethodGet, up.URL, nil)
	condReq.Header.Set("If-None-Match", getResp.Header.Get("ETag"))
	condResp, err := http.DefaultClient.Do(condReq)
	if err != nil {
		t.Fatal(err)
	}
	condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", condResp.StatusCode)
	}

	// Per-user deduplication returns the same image.
	dupResp, dup := env.upload(t, env.client, data, "again.png", csrf, "")
	if dupResp.StatusCode != http.StatusOK || !dup.Deduplicated || dup.ID != up.ID {
		t.Fatalf("dedup status=%d result=%+v", dupResp.StatusCode, dup)
	}

	// List contains one image.
	listResp, err := env.client.Get(env.ts.URL + "/api/v1/images")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	err = json.NewDecoder(listResp.Body).Decode(&list)
	listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("list status=%d err=%v", listResp.StatusCode, err)
	}
	if len(list.Items) != 1 || list.Items[0].ID != up.ID {
		t.Fatalf("list = %+v", list)
	}

	// Delete, then the CDN origin returns 404.
	delReq := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delReq.Header.Set("X-CSRF-Token", csrf)
	delResp, err := env.client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d", delResp.StatusCode)
	}
	after, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	after.Body.Close()
	if after.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted image status = %d, want 404", after.StatusCode)
	}
	if cc := after.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("deleted image Cache-Control = %q", cc)
	}

	// Idempotent delete.
	delReq2 := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delReq2.Header.Set("X-CSRF-Token", csrf)
	delResp2, err := env.client.Do(delReq2)
	if err != nil {
		t.Fatal(err)
	}
	delResp2.Body.Close()
	if delResp2.StatusCode != http.StatusNoContent {
		t.Fatalf("repeat delete status = %d", delResp2.StatusCode)
	}

	purges, err := env.store.PendingCDNPurges(context.Background(), 10)
	if err != nil || len(purges) != 1 {
		t.Fatalf("cdn purges = %d, err=%v", len(purges), err)
	}
}

func TestCSRFAndTokenScopes(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "user@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	data := makePNG(t, 2, 2, false)

	// Cookie auth without CSRF is rejected.
	resp, _ := env.upload(t, env.client, data, "x.png", "", "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-csrf upload status = %d, want 403", resp.StatusCode)
	}

	// No auth is rejected.
	resp, _ = env.upload(t, env.newClient(), data, "x.png", "", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous upload status = %d, want 401", resp.StatusCode)
	}

	// Create a token through the cookie-authenticated API.
	payload := strings.NewReader(`{"name":"script","scopes":"upload,read"}`)
	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/tokens", payload)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	tokResp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tokenBody struct {
		Token string `json:"token"`
		ID    string `json:"id"`
	}
	err = json.NewDecoder(tokResp.Body).Decode(&tokenBody)
	tokResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if tokResp.StatusCode != http.StatusCreated || !strings.HasPrefix(tokenBody.Token, "fp_") {
		t.Fatalf("create token status=%d body=%+v", tokResp.StatusCode, tokenBody)
	}

	// Bearer upload works without CSRF.
	resp, up := env.upload(t, env.newClient(), data, "x.png", "", tokenBody.Token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("bearer upload status = %d", resp.StatusCode)
	}

	// RFC 7235 auth schemes are case-insensitive; clients send "bearer" too.
	lowerReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
	lowerReq.Header.Set("Authorization", "bearer "+tokenBody.Token)
	lowerResp, err := http.DefaultClient.Do(lowerReq)
	if err != nil {
		t.Fatal(err)
	}
	lowerResp.Body.Close()
	if lowerResp.StatusCode != http.StatusOK {
		t.Fatalf("lowercase bearer status = %d, want 200", lowerResp.StatusCode)
	}

	// RFC 7235 allows tabs or repeated spaces as optional whitespace between
	// the auth-scheme and the credentials.
	for _, header := range []string{"Bearer\t" + tokenBody.Token, "Bearer  " + tokenBody.Token} {
		wsReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
		wsReq.Header.Set("Authorization", header)
		wsResp, err := http.DefaultClient.Do(wsReq)
		if err != nil {
			t.Fatal(err)
		}
		wsResp.Body.Close()
		if wsResp.StatusCode != http.StatusOK {
			t.Fatalf("bearer with %q status = %d, want 200", header, wsResp.StatusCode)
		}
	}

	// Delete is not in the scope.
	delReq := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delReq.Header.Set("Authorization", "Bearer "+tokenBody.Token)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusForbidden {
		t.Fatalf("delete with upload/read token = %d, want 403", delResp.StatusCode)
	}

	// Revoking the token makes it unusable.
	delTok := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/tokens/"+tokenBody.ID, nil)
	delTok.Header.Set("X-CSRF-Token", csrf)
	delTokResp, err := env.client.Do(delTok)
	if err != nil {
		t.Fatal(err)
	}
	delTokResp.Body.Close()
	if delTokResp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke token status = %d", delTokResp.StatusCode)
	}
	meReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+tokenBody.Token)
	meResp, err := http.DefaultClient.Do(meReq)
	if err != nil {
		t.Fatal(err)
	}
	meResp.Body.Close()
	if meResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", meResp.StatusCode)
	}
}

func TestUserIsolation(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "a@example.com", "password123", "")
	csrfA := env.csrf(t, env.client)
	_, up := env.upload(t, env.client, makePNG(t, 3, 3, false), "a.png", csrfA, "")
	if up.ID == "" {
		t.Fatal("upload failed")
	}

	clientB := env.newClient()
	env.register(t, clientB, "b@example.com", "password123", "")
	getReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	getResp, err := clientB.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user GET = %d, want 404", getResp.StatusCode)
	}
	csrfB := env.csrf(t, clientB)
	delReq := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delReq.Header.Set("X-CSRF-Token", csrfB)
	delResp, err := clientB.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-user DELETE = %d, want 404", delResp.StatusCode)
	}
	listResp, err := clientB.Get(env.ts.URL + "/api/v1/images")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []any `json:"items"`
	}
	err = json.NewDecoder(listResp.Body).Decode(&list)
	listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("user B list status=%d err=%v", listResp.StatusCode, err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("user B sees %d images", len(list.Items))
	}
}

func TestQuotaEnforced(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.DefaultQuotaBytes = 200 })
	env.register(t, env.client, "q@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	data := makePNG(t, 32, 32, true) // noisy image, well over 200 bytes
	if len(data) <= 200 {
		t.Fatalf("test image too small: %d", len(data))
	}
	resp, body := env.upload(t, env.client, data, "big.png", csrf, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("quota upload status = %d, want 403", resp.StatusCode)
	}
	_ = body
	user, err := env.store.UserByEmail(context.Background(), "q@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if user.UsedBytes != 0 {
		t.Fatalf("used_bytes = %d after failed upload, want 0", user.UsedBytes)
	}
	if env.objects.Len() != 0 {
		t.Fatalf("bucket has %d objects after failed upload", env.objects.Len())
	}
}

func TestAdminQuotaBlocksUploadsAtLimit(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.DefaultQuotaBytes = 1 << 30 })
	env.register(t, env.client, "limited@example.com", "password123", "")
	ctx := context.Background()
	user, err := env.store.UserByEmail(ctx, "limited@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if user.QuotaBytes != 1<<30 {
		t.Fatalf("new user quota = %d, want 1 GiB", user.QuotaBytes)
	}

	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "quota-limit-admin@example.com", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	adminClient := env.newClient()
	env.login(t, adminClient, admin.Email, "admin-password-123")
	adminCSRF := env.csrf(t, adminClient)
	quotaResp, err := adminClient.PostForm(env.ts.URL+"/admin/users/"+user.ID+"/quota", url.Values{
		"csrf": {adminCSRF}, "quota_mb": {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	quotaResp.Body.Close()
	if quotaResp.StatusCode != http.StatusOK || quotaResp.Request.URL.Path != "/admin" {
		t.Fatalf("quota update status=%d path=%s", quotaResp.StatusCode, quotaResp.Request.URL.Path)
	}
	user, err = env.store.UserByID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if user.QuotaBytes != 1<<20 {
		t.Fatalf("quota_bytes = %d, want 1 MiB", user.QuotaBytes)
	}

	first := makePNG(t, 520, 520, true)
	second := makePNG(t, 520, 520, true)
	if int64(len(first)) >= 1<<20 || int64(len(second)) >= 1<<20 {
		t.Fatalf("test images must stay under MAX_UPLOAD_BYTES: %d, %d", len(first), len(second))
	}
	if int64(len(first)+len(second)) <= 1<<20 {
		t.Fatalf("test images must exceed the 1 MiB quota together: %d + %d", len(first), len(second))
	}

	csrf := env.csrf(t, env.client)
	upResp, up := env.upload(t, env.client, first, "first.png", csrf, "")
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("first upload status = %d, want 201", upResp.StatusCode)
	}
	if up.Size != int64(len(first)) {
		t.Fatalf("first upload size = %d, want %d", up.Size, len(first))
	}

	overResp, _ := env.upload(t, env.client, second, "second.png", csrf, "")
	if overResp.StatusCode != http.StatusForbidden {
		t.Fatalf("over-quota upload status = %d, want 403", overResp.StatusCode)
	}
	user, err = env.store.UserByID(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if user.UsedBytes != int64(len(first)) {
		t.Fatalf("used_bytes = %d after rejected upload, want %d", user.UsedBytes, len(first))
	}
	if env.objects.Len() != 1 {
		t.Fatalf("bucket has %d objects, want only the accepted image", env.objects.Len())
	}
}

func TestInvalidUploads(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.MaxUploadBytes = 500 })
	env.register(t, env.client, "i@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	resp, _ := env.upload(t, env.client, []byte("hello, not an image"), "fake.png", csrf, "")
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text upload status = %d, want 415", resp.StatusCode)
	}
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	resp, _ = env.upload(t, env.client, svg, "x.svg", csrf, "")
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("svg upload status = %d, want 415", resp.StatusCode)
	}
	big := makePNG(t, 64, 64, true)
	if len(big) <= 500 {
		t.Fatalf("test image too small: %d", len(big))
	}
	resp, _ = env.upload(t, env.client, big, "big.png", csrf, "")
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize upload status = %d, want 413", resp.StatusCode)
	}
}

func TestInviteRegistration(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.AllowOpenRegistration = false })
	csrf := env.csrf(t, env.client)
	resp, err := env.client.PostForm(env.ts.URL+"/register", url.Values{
		"csrf": {csrf}, "email": {"x@example.com"}, "password": {"password123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "需要邀请码") {
		t.Fatalf("missing invite error: status=%d body=%s", resp.StatusCode, truncate(body, 300))
	}

	invite := &model.Invite{Code: "invite-test-1", CreatedAt: time.Now().Unix()}
	if err := env.store.CreateInvite(context.Background(), invite); err != nil {
		t.Fatal(err)
	}
	env.register(t, env.client, "x@example.com", "password123", invite.Code)

	// The invite cannot be reused.
	client2 := env.newClient()
	csrf2 := env.csrf(t, client2)
	resp2, err := client2.PostForm(env.ts.URL+"/register", url.Values{
		"csrf": {csrf2}, "email": {"y@example.com"}, "password": {"password123"}, "invite": {invite.Code},
	})
	if err != nil {
		t.Fatal(err)
	}
	body2 := readBody(t, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || !strings.Contains(body2, "邀请码无效") {
		t.Fatalf("reused invite not rejected: status=%d body=%s", resp2.StatusCode, truncate(body2, 300))
	}
}

func TestOriginSecretAndImageKeyValidation(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.OriginSecret = "top-secret" })

	// Health checks stay reachable for the CDN / load balancer.
	resp, err := http.Get(env.ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d", resp.StatusCode)
	}

	// Everything else requires the shared secret.
	resp, err = http.Get(env.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("login without secret = %d, want 403", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/login", nil)
	req.Header.Set("X-Origin-Secret", "top-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login with secret = %d, want 200", resp.StatusCode)
	}

	for _, path := range []string{"/i/foo", "/i/2026/11/notavalidkey.png", "/i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa.png"} {
		req, _ := http.NewRequest(http.MethodGet, env.ts.URL+path, nil)
		req.Header.Set("X-Origin-Secret", "top-secret")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", path, r.StatusCode)
		}
	}
}

func TestAdminLastAdminProtection(t *testing.T) {
	env := newTestEnv(t, nil)
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "admin@example.com", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 1 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
	env.login(t, env.client, "admin@example.com", "admin-password-123")
	csrf := env.csrf(t, env.client)
	resp, err := env.client.PostForm(env.ts.URL+"/admin/users/"+admin.ID+"/status", url.Values{
		"csrf": {csrf}, "status": {"disabled"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/admin" || !strings.Contains(body, "不能禁用最后一个管理员") {
		t.Fatalf("last admin protection missing: status=%d path=%s body=%s", resp.StatusCode, resp.Request.URL.Path, truncate(body, 300))
	}
	user, err := env.store.UserByID(context.Background(), admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if user.Status != "active" {
		t.Fatalf("admin status = %q, want active", user.Status)
	}
}

// TestCSRFTokenRotatesOnLoginAndClearsOnLogout pins SEC-03: signing in
// moves to a fresh CSRF value, and the browser credential is retired at
// logout rather than surviving with the cookie jar.
func TestCSRFTokenRotatesOnLoginAndClearsOnLogout(t *testing.T) {
	env := newTestEnv(t, nil)
	c := env.newClient()
	before := env.csrf(t, c)

	registerResp, err := c.PostForm(env.ts.URL+"/register", url.Values{
		"csrf": {before}, "email": {"csrf@example.com"}, "password": {"password123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	registerResp.Body.Close()
	if registerResp.StatusCode != http.StatusOK || registerResp.Request.URL.Path != "/dashboard" {
		t.Fatalf("register status=%d path=%s", registerResp.StatusCode, registerResp.Request.URL.Path)
	}

	u, _ := url.Parse(env.ts.URL)
	after := ""
	for _, cookie := range c.Jar.Cookies(u) {
		if cookie.Name == "fujipic_csrf" {
			after = cookie.Value
		}
	}
	if after == "" || after == before {
		t.Fatalf("CSRF not rotated on authenticated session creation: before=%q after=%q", before, after)
	}

	noRedirect := &http.Client{Jar: c.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	logoutReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/logout", strings.NewReader("csrf="+after))
	logoutReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	logoutResp, err := noRedirect.Do(logoutReq)
	if err != nil {
		t.Fatal(err)
	}
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout status = %d, want 303", logoutResp.StatusCode)
	}
	setCookies := strings.Join(logoutResp.Header.Values("Set-Cookie"), "; ")
	if !strings.Contains(setCookies, "fujipic_csrf=;") || !strings.Contains(setCookies, "Max-Age=0") {
		t.Fatalf("logout does not expire CSRF cookie: %q", setCookies)
	}
}

func TestHealthAndReady(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(env.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d", path, resp.StatusCode)
		}
	}
}

func TestEmailNormalization(t *testing.T) {
	env := newTestEnv(t, nil)
	// Register with a display-name email form; the stored address must be the
	// bare lowercase address.
	env.register(t, env.client, "Alice <Alice@Example.com>", "password123", "")
	user, err := env.store.UserByEmail(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatalf("normalized user not found: %v", err)
	}
	if user.Email != "alice@example.com" {
		t.Fatalf("stored email = %q, want bare lowercase address", user.Email)
	}
	// A fresh client can log in with the bare address in any case.
	client2 := env.newClient()
	env.login(t, client2, "ALICE@Example.COM", "password123")
	// Login with the display-name form must also work.
	client3 := env.newClient()
	env.login(t, client3, "Alice <alice@example.com>", "password123")
	// RFC 5322 reply-to style address with a display name must not be rejected.
}

func TestStaticCacheHeader(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, path := range []string{"/static/", "/static/missing/"} {
		resp, err := http.Get(env.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatalf("directory %s: %d", path, resp.StatusCode)
		}
	}
	for _, path := range []string{"/static/app.css", "/static/app.js"} {
		resp, err := http.Get(env.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if len(body) == 0 {
			t.Fatalf("%s returned empty body", path)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d, want 200", path, resp.StatusCode)
		}
		cc := resp.Header.Get("Cache-Control")
		if !strings.Contains(cc, "max-age=604800") {
			t.Fatalf("%s Cache-Control = %q, want max-age=604800", path, cc)
		}
	}
}

// TestNoStoreAndCookieFreeHeaders locks the origin-side contract that the CDN
// relies on: API and web pages must never be cached (no-store, no
// CDN-Cache-Control), while image bytes must be cacheable and cookie-free.
func TestNoStoreAndCookieFreeHeaders(t *testing.T) {
	env := newTestEnv(t, nil)
	checkNoStore := func(resp *http.Response, name string) {
		t.Helper()
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, cc)
		}
		if cdn := resp.Header.Get("CDN-Cache-Control"); cdn != "" {
			t.Errorf("%s: CDN-Cache-Control = %q, want empty", name, cdn)
		}
	}
	checkNoCookie := func(resp *http.Response, name string) {
		t.Helper()
		if cookies := resp.Header.Values("Set-Cookie"); len(cookies) != 0 {
			t.Errorf("%s: Set-Cookie = %q, want none", name, cookies)
		}
	}
	get := func(c *http.Client, path string) *http.Response {
		t.Helper()
		resp, err := c.Get(env.ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		// Copy headers before returning; Body is closed.
		return resp
	}

	anon := env.newClient()
	resp := get(anon, "/login")
	checkNoStore(resp, "GET /login")

	env.register(t, env.client, "h@example.com", "password123", "")
	resp = get(env.client, "/dashboard")
	checkNoStore(resp, "GET /dashboard")

	resp = get(env.client, "/api/v1/me")
	checkNoStore(resp, "GET /api/v1/me")
	checkNoCookie(resp, "GET /api/v1/me")

	resp = get(env.client, "/api/v1/images")
	checkNoStore(resp, "GET /api/v1/images")
	checkNoCookie(resp, "GET /api/v1/images")

	csrf := env.csrf(t, env.client)
	upResp, up := env.upload(t, env.client, makePNG(t, 2, 2, false), "x.png", csrf, "")
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201", upResp.StatusCode)
	}
	checkNoStore(upResp, "POST /api/v1/upload")
	checkNoCookie(upResp, "POST /api/v1/upload")

	// Image bytes: cacheable, CDN-Cache-Control present, cookie-free.
	imgResp, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, imgResp.Body)
	imgResp.Body.Close()
	if cc := imgResp.Header.Get("Cache-Control"); cc != "public, max-age=0, must-revalidate" {
		t.Errorf("GET image: Cache-Control = %q, want immutable", cc)
	}
	if cdn := imgResp.Header.Get("CDN-Cache-Control"); cdn != "public, max-age=31536000" {
		t.Errorf("GET image: CDN-Cache-Control = %q, want one year", cdn)
	}
	checkNoCookie(imgResp, "GET image")

	headResp, err := http.Head(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	headResp.Body.Close()
	if cdn := headResp.Header.Get("CDN-Cache-Control"); cdn != "public, max-age=31536000" {
		t.Errorf("HEAD image: CDN-Cache-Control = %q, want one year", cdn)
	}
	checkNoCookie(headResp, "HEAD image")
	if cc := headResp.Header.Get("Cache-Control"); cc != "public, max-age=0, must-revalidate" {
		t.Errorf("HEAD image: Cache-Control = %q, want immutable", cc)
	}
}

// TestImageErrorResponsesAreNotStored locks the origin-side complement of
// the CDN rule: 4xx image responses carry no-store and no CDN cacheable
// directives. The actual CDN cache rule still needs environment acceptance.
func TestImageErrorResponsesAreNotStored(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "cache-errors@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	upResp, up := env.upload(t, env.client, makePNG(t, 2, 2, false), "x.png", csrf, "")
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated || up.URL == "" {
		t.Fatalf("upload status=%d url=%q", upResp.StatusCode, up.URL)
	}

	assertNotStored := func(resp *http.Response, name string) {
		t.Helper()
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control=%q, want no-store", name, got)
		}
		if got := resp.Header.Get("CDN-Cache-Control"); got != "" {
			t.Errorf("%s: CDN-Cache-Control=%q, want absent", name, got)
		}
		if cookies := resp.Header.Values("Set-Cookie"); len(cookies) != 0 {
			t.Errorf("%s: Set-Cookie=%q, want none", name, cookies)
		}
	}

	rangeReq, _ := http.NewRequest(http.MethodGet, up.URL, nil)
	rangeReq.Header.Set("Range", "bytes=999999-1000000")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range status=%d, want 416", rangeResp.StatusCode)
	}
	assertNotStored(rangeResp, "invalid range")

	missingResp, err := http.Get(env.ts.URL + "/i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa.png")
	if err != nil {
		t.Fatal(err)
	}
	missingResp.Body.Close()
	if missingResp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing image status=%d, want 404", missingResp.StatusCode)
	}
	assertNotStored(missingResp, "missing image")
}

// TestSecurityHeaders locks the origin-side hardening headers.
func TestSecurityHeaders(t *testing.T) {
	env := newTestEnv(t, nil)
	check := func(resp *http.Response, name string) {
		t.Helper()
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q, want nosniff", name, got)
		}
		if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("%s: X-Frame-Options = %q, want DENY", name, got)
		}
		if got := resp.Header.Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
			t.Errorf("%s: Referrer-Policy = %q", name, got)
		}
		if got := resp.Header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
			t.Errorf("%s: Cross-Origin-Resource-Policy = %q, want same-origin for non-image", name, got)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'", "form-action 'self'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: CSP missing %q (got %q)", name, want, csp)
			}
		}
	}
	loginResp, err := http.Get(env.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", loginResp.StatusCode)
	}
	check(loginResp, "GET /login")

	env.register(t, env.client, "sec@example.com", "password123", "")
	meReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
	meResp, err := env.client.Do(meReq)
	if err != nil {
		t.Fatal(err)
	}
	meResp.Body.Close()
	if meResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/me = %d, want 200", meResp.StatusCode)
	}
	check(meResp, "GET /api/v1/me")

	// Image origin: nosniff + cross-origin CORP, no restrictive CSP.
	csrf := env.csrf(t, env.client)
	_, up := env.upload(t, env.client, makePNG(t, 2, 2, false), "x.png", csrf, "")
	imgResp, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	imgResp.Body.Close()
	if got := imgResp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("GET image: X-Content-Type-Options = %q", got)
	}
	if got := imgResp.Header.Get("Cross-Origin-Resource-Policy"); got != "cross-origin" {
		t.Errorf("GET image: Cross-Origin-Resource-Policy = %q, want cross-origin", got)
	}
}

// TestCrossOriginCookieWritesRejected verifies that cookie-authenticated API
// writes reject foreign Origin even with a valid CSRF token, while clients
// that omit Origin (curl) keep working.
func TestCrossOriginCookieWritesRejected(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "x@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	data := makePNG(t, 2, 2, false)

	// Foreign Origin + valid CSRF must be rejected on upload.
	foreign := func(req *http.Request) {
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("X-CSRF-Token", csrf)
	}
	upReq := func(dst string) *http.Request {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, _ := mw.CreateFormFile("file", "x.png")
		_, _ = part.Write(data)
		mw.Close()
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+dst, &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		foreign(req)
		return req
	}
	resp, err := env.client.Do(upReq("/api/v1/upload"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign-origin upload = %d, want 403", resp.StatusCode)
	}

	// Same-origin Origin passes Origin validation and only fails later checks
	// if CSRF is wrong; here CSRF is valid so the upload succeeds.
	okReq := upReq("/api/v1/upload")
	okReq.Header.Set("Origin", env.ts.URL)
	okResp, err := env.client.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusCreated {
		t.Fatalf("same-origin upload = %d, want 201", okResp.StatusCode)
	}

	// No-Origin (curl-style) still works because CSRF protects it.
	csrf2 := env.csrf(t, env.client)
	noOriginResp, _ := env.upload(t, env.client, data, "y.png", csrf2, "")
	if noOriginResp.StatusCode != http.StatusOK { // dedup of identical bytes
		t.Fatalf("no-origin upload = %d, want 200 (dedup)", noOriginResp.StatusCode)
	}

	// Logout (web form) with foreign Origin is rejected even with valid CSRF.
	logoutReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/logout", strings.NewReader("csrf="+csrf))
	logoutReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	foreign(logoutReq)
	logoutResp, err := env.client.Do(logoutReq)
	if err != nil {
		t.Fatal(err)
	}
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign-origin logout = %d, want 403", logoutResp.StatusCode)
	}
	// Session must still be valid after the rejected logout, and the
	// dashboard must render the uploaded image (regression: template used
	// .Size instead of .SizeBytes and 500ed whenever an image existed).
	dashResp, err := env.client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(dashResp.Body)
	dashResp.Body.Close()
	if dashResp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200", dashResp.StatusCode)
	}
	// Dedup keeps the first upload's original name (x.png).
	if html := string(body); !strings.Contains(html, "图库") || !strings.Contains(html, "x.png") {
		t.Fatal("session invalidated by rejected logout or dashboard missing uploaded image")
	}
}

// TestUploadRateLimit covers the 60/min per-user upload bucket.
func TestUploadRateLimit(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "rl@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	data := makePNG(t, 2, 2, false)
	var last *http.Response
	for i := 0; i < 61; i++ {
		resp, _ := env.upload(t, env.client, data, "x.png", csrf, "")
		last = resp
		if i < 60 && resp.StatusCode >= 400 {
			t.Fatalf("upload %d: status = %d, want < 400 before limit", i+1, resp.StatusCode)
		}
	}
	if last.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("61st upload = %d, want 429", last.StatusCode)
	}
	if got := last.Header.Get("Retry-After"); got == "" {
		t.Fatal("429 missing Retry-After")
	}
}

// TestOrdinaryAPIReadRateLimit covers PLAN §5.6: 300 ordinary reads per
// minute per user, shared across endpoints.
func TestOrdinaryAPIReadRateLimit(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "rl2@example.com", "password123", "")

	getStatus := func(path string) *http.Response {
		t.Helper()
		resp, err := env.client.Get(env.ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp
	}

	// First 300 reads succeed...
	for i := 0; i < 300; i++ {
		if resp := getStatus("/api/v1/me"); resp.StatusCode != http.StatusOK {
			t.Fatalf("read %d: status = %d, want 200", i+1, resp.StatusCode)
		}
	}
	// ...the 301st is rejected with 429 + Retry-After.
	tooMany := getStatus("/api/v1/me")
	if tooMany.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("read 301: status = %d, want 429", tooMany.StatusCode)
	}
	if got := tooMany.Header.Get("Retry-After"); got == "" {
		t.Fatal("301st read: Retry-After missing")
	}
	// The bucket is shared: other read endpoints are also limited.
	for _, path := range []string{"/api/v1/images", "/api/v1/images/img_fake"} {
		resp := getStatus(path)
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("shared bucket: GET %s = %d, want 429", path, resp.StatusCode)
		}
	}

	// Another user is unaffected: the bucket is keyed per user.
	other := env.newClient()
	env.register(t, other, "rl3@example.com", "password123", "")
	otherResp, err := other.Get(env.ts.URL + "/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusOK {
		t.Fatalf("other user read = %d, want 200 (per-user rate limit)", otherResp.StatusCode)
	}
}

// TestPasswordChangeRateLimit covers PLAN §5.6: 5 password-change attempts
// per hour per user. Wrong-current-password attempts count too, and the
// block holds even when a later attempt uses the correct password.
func TestPasswordChangeRateLimit(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "pw@example.com", "password123", "")

	attempt := func(current string) string {
		t.Helper()
		csrf := env.csrf(t, env.client)
		resp, err := env.client.PostForm(env.ts.URL+"/settings/password", url.Values{
			"csrf": {csrf}, "current": {current}, "new": {"new-password-456"}, "confirm": {"new-password-456"},
		})
		if err != nil {
			t.Fatalf("password change: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}

	for i := 0; i < 5; i++ {
		body := attempt("wrong-password")
		if !strings.Contains(body, "当前密码不正确") {
			t.Fatalf("attempt %d: want wrong-password message, got %s", i+1, truncate(body, 300))
		}
	}
	// 6th attempt is blocked regardless of whether the password is correct.
	if body := attempt("wrong-password"); !strings.Contains(body, "尝试次数过多") {
		t.Fatalf("attempt 6: want rate-limit message, got %s", truncate(body, 300))
	}
	if body := attempt("password123"); !strings.Contains(body, "尝试次数过多") {
		t.Fatalf("attempt 7 (correct password): want rate-limit message, got %s", truncate(body, 300))
	}
	// The password was never changed by the blocked attempts: a fresh
	// client can still log in with the original password.
	other := env.newClient()
	env.login(t, other, "pw@example.com", "password123")
}

// TestSessionSlidingRenewalRefreshesCookie pins PLAN §5.3: authenticated
// activity slides the session expiry, and the browser cookie is reissued so
// the cookie does not expire before the database row.
func TestSessionSlidingRenewalRefreshesCookie(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.newClient(), "renew@example.com", "password123", "")

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	csrf := env.csrf(t, client)
	loginResp, err := client.PostForm(env.ts.URL+"/login", url.Values{
		"csrf": {csrf}, "email": {"renew@example.com"}, "password": {"password123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", loginResp.StatusCode)
	}

	// This is the first authenticated request for the new session, so the
	// throttled touch writes and must refresh the cookie.
	dashResp, err := client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	defer dashResp.Body.Close()
	if dashResp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200", dashResp.StatusCode)
	}
	found := false
	for _, c := range dashResp.Header.Values("Set-Cookie") {
		if strings.HasPrefix(c, "fujipic_session=") {
			found = true
			low := strings.ToLower(c)
			if !strings.Contains(low, "max-age=") || !strings.Contains(low, "httponly") {
				t.Fatalf("renewed session cookie is missing attributes: %s", c)
			}
		}
	}
	if !found {
		t.Fatalf("session renewal did not refresh the cookie: %q", dashResp.Header.Values("Set-Cookie"))
	}
}

// TestHSTSAndSecureCookies locks transport hardening: no HSTS on local
// HTTP dev (would lock out localhost), HSTS + Secure/HttpOnly/SameSite
// session cookies in production.
func TestHSTSAndSecureCookies(t *testing.T) {
	// Development over plain HTTP: no HSTS.
	dev := newTestEnv(t, nil)
	resp, err := http.Get(dev.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("dev HSTS = %q, want empty", got)
	}

	prod := newTestEnv(t, func(c *config.Config) { c.AppEnv = "production" })
	resp, err = http.Get(prod.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	hsts := resp.Header.Get("Strict-Transport-Security")
	if !strings.Contains(hsts, "max-age=31536000") || !strings.Contains(hsts, "includeSubDomains") {
		t.Fatalf("production HSTS = %q, want max-age=31536000; includeSubDomains", hsts)
	}

	// Register in production: session cookie must carry the safety flags.
	prod.register(t, prod.client, "prod@example.com", "password123", "")
	// Re-login with a no-redirect client so the Set-Cookie headers of the
	// login response itself can be inspected.
	nc := &http.Client{Jar: prod.client.Jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	csrf := prod.csrf(t, nc)
	loginResp, err := nc.PostForm(prod.ts.URL+"/login", url.Values{
		"csrf": {csrf}, "email": {"prod@example.com"}, "password": {"password123"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer loginResp.Body.Close()
	cookies := loginResp.Header.Values("Set-Cookie")
	foundSession := false
	for _, c := range cookies {
		if strings.HasPrefix(c, "fujipic_session=") {
			foundSession = true
			low := strings.ToLower(c)
			for _, want := range []string{"secure", "httponly", "samesite"} {
				if !strings.Contains(low, want) {
					t.Errorf("session cookie missing %q: %s", want, c)
				}
			}
		}
	}
	if !foundSession {
		t.Fatalf("no session Set-Cookie in login response: %q", cookies)
	}
	if loginResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login status = %d, want 303", loginResp.StatusCode)
	}
}

// TestLoginUniformErrors pins PLAN §5.6/1207 behaviour: unknown emails and
// wrong passwords produce the same status and message, so responses do not
// reveal whether an account exists. Timing equalisation itself comes from
// auth.DummyVerify on the unknown-email path; that is code-level, while
// this test locks the observable contract.
func TestLoginUniformErrors(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "user@example.com", "password123", "")

	attempt := func(email, password string) string {
		t.Helper()
		c := env.newClient()
		csrf := env.csrf(t, c)
		resp, err := c.PostForm(env.ts.URL+"/login", url.Values{
			"csrf": {csrf}, "email": {email}, "password": {password},
		})
		if err != nil {
			t.Fatalf("login attempt %s: %v", email, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login %s: status = %d, want 200 (rendered error page)", email, resp.StatusCode)
		}
		return string(body)
	}

	for name, body := range map[string]string{
		"unknown email":  attempt("ghost@example.com", "password123"),
		"wrong password": attempt("user@example.com", "wrong-password"),
	} {
		if !strings.Contains(body, "邮箱或密码不正确") {
			t.Errorf("%s: missing unified error message in %s", name, truncate(body, 300))
		}
		// Must not state whether the account exists. (The submitted email
		// itself is echoed back in the form, which reveals nothing.)
		for _, leak := range []string{"用户不存在", "未注册", "账号不存在"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s: body leaks existence info (%q)", name, leak)
			}
		}
	}
	// Parameterized-lookup probe: an injection string must be treated as an
	// ordinary unknown email, never as a bypass.
	body := attempt("' OR '1'='1", "anything-123")
	if !strings.Contains(body, "邮箱或密码不正确") {
		t.Fatalf("injection probe: unexpected body %s", truncate(body, 300))
	}
}

// TestUploadEscapesUserFilename exercises the escaping hardening end to
// end: an <script>/quote-bearing multipart filename must not survive raw in
// the HTML embed returned by the API.
func TestUploadEscapesUserFilename(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "esc@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	// (A payload containing '/' would be reduced by filepath.Base traversal
	// protection; this one isolates the escaping layer itself.)
	payload := `<img src=x onerror=alert(1)>.png`
	_, up := env.upload(t, env.client, makePNG(t, 2, 2, false), payload, csrf, "")
	t.Logf("name=%q markdown=%q html=%q", up.Name, up.Markdown, up.HTML)
	if up.HTML == "" || strings.Contains(up.HTML, "<img src=x") {
		t.Fatalf("html embed not escaped: %s", up.HTML)
	}
	if !strings.Contains(up.HTML, "&lt;img") {
		t.Fatalf("html embed missing escaped form: %s", up.HTML)
	}
	if got := up.Name; got != payload {
		t.Fatalf("stored name = %q, want original %q", got, payload)
	}
	if strings.Contains(up.URL, "<") || strings.Contains(up.URL, ">") {
		t.Fatalf("url escaped-injection: %s", up.URL)
	}
}

// TestAdminCannotReadOthersImages pins the owner-only API: administrators get no
// privilege over other users' images. Cross-user reads/deletes are a
// uniform 404, same as for ordinary users.
func TestAdminCannotReadOthersImages(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "owner@example.com", "password123", "")
	csrfOwner := env.csrf(t, env.client)
	_, up := env.upload(t, env.client, makePNG(t, 2, 2, false), "owner.png", csrfOwner, "")
	if up.ID == "" {
		t.Fatal("owner upload failed")
	}

	// Admin user created directly in the store (no bootstrap needed).
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "admin@example.com", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
	adminClient := env.newClient()
	env.login(t, adminClient, "admin@example.com", "admin-password-123")
	csrfAdmin := env.csrf(t, adminClient)

	// Admin GET on the owner's image is a uniform 404.
	getReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	getResp, err := adminClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusNotFound {
		t.Fatalf("admin GET other image = %d, want 404", getResp.StatusCode)
	}

	// Admin DELETE is also refused.
	delReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delReq.Header.Set("X-CSRF-Token", csrfAdmin)
	delResp, err := adminClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNotFound {
		t.Fatalf("admin DELETE other image = %d, want 404", delResp.StatusCode)
	}

	// Admin list shows none of the owner's images.
	listResp, err := adminClient.Get(env.ts.URL + "/api/v1/images")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []any `json:"items"`
	}
	err = json.NewDecoder(listResp.Body).Decode(&list)
	listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("admin list status=%d err=%v", listResp.StatusCode, err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("admin list sees %d images", len(list.Items))
	}

	// Owner still sees the untouched image.
	ownResp, err := env.client.Get(env.ts.URL + "/api/v1/images/" + up.ID)
	if err != nil {
		t.Fatal(err)
	}
	ownResp.Body.Close()
	if ownResp.StatusCode != http.StatusOK {
		t.Fatalf("owner GET own image = %d, want 200", ownResp.StatusCode)
	}
}

// TestBearerCannotAccessWebConsole pins SEC-02: a scoped API credential
// stays an API credential. It cannot be used as a browser session to read
// dashboard or admin pages, even when it belongs to an administrator.
func TestBearerCannotAccessWebConsole(t *testing.T) {
	env := newTestEnv(t, nil)
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "admin-token-case@example.com", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
	plaintext, tokenHash, prefix := auth.NewToken()
	if err := env.store.CreateToken(context.Background(), &model.APIToken{
		ID: id.New("tok"), UserID: admin.ID, Name: "upload-only",
		TokenHash: tokenHash, TokenPrefix: prefix, Scopes: "upload",
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/dashboard", "/settings", "/admin", "/admin/images"} {
		req, _ := http.NewRequest(http.MethodGet, env.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+plaintext)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s with Bearer = %d, want 403", path, resp.StatusCode)
		}
	}
	for _, path := range []string{"/admin/users", "/admin/images/not-found/delete", "/admin/audit/clear", "/admin/invites", "/admin/invites/not-found/delete"} {
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+path, strings.NewReader("csrf=invalid"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+plaintext)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST %s with Bearer = %d, want 403", path, resp.StatusCode)
		}
	}

	// Login page behavior stays usable: Bearer does not turn the HTML login
	// route into a dashboard redirect.
	loginReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/login", nil)
	loginReq.Header.Set("Authorization", "Bearer "+plaintext)
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("Bearer GET /login = %d, want 200 login page", loginResp.StatusCode)
	}
}

// TestUploadMimeSpoofingIgnored pins PLAN 1211: the stored MIME/extension
// and the delivered Content-Type come from the decoded bytes, never from
// the client-supplied filename.
func TestUploadMimeSpoofingIgnored(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "spoof@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	check := func(data []byte, filename, wantMIME, wantExt string) {
		t.Helper()
		resp, up := env.upload(t, env.client, data, filename, csrf, "")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload %s: status = %d, want 201", filename, resp.StatusCode)
		}
		if up.MIME != wantMIME {
			t.Fatalf("upload %s: mime = %q, want %q", filename, up.MIME, wantMIME)
		}
		if !strings.HasSuffix(up.URL, wantExt) {
			t.Fatalf("upload %s: url = %q, want suffix %q", filename, up.URL, wantExt)
		}
		imgResp, err := http.Get(up.URL)
		if err != nil {
			t.Fatal(err)
		}
		imgResp.Body.Close()
		if got := imgResp.Header.Get("Content-Type"); got != wantMIME {
			t.Fatalf("GET %s image Content-Type = %q, want %q", filename, got, wantMIME)
		}
	}

	check(makePNG(t, 3, 3, false), "evil.svg", "image/png", ".png")
	jpeg := makeJPEG(t, 3, 3)
	check(jpeg, "photo.png", "image/jpeg", ".jpg")
	// 4x4 has a different SHA-256, avoiding the per-user dedup path.
	check(makeJPEG(t, 4, 4), "photo.exe", "image/jpeg", ".jpg")

	// Reverse spoof: non-image bytes under an image extension is rejected.
	resp, _ := env.upload(t, env.client, []byte("plain text, not an image"), "photo.png", csrf, "")
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text-as-png status = %d, want 415", resp.StatusCode)
	}
}

func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{30, 90, 200, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestUploadDimensionLimits pins PLAN 1210 at the HTTP layer: over-pixel
// and over-dimension uploads are rejected with 422 image_too_large (the
// byte-size 413 and type 415 cases are covered by TestInvalidUploads).
func TestUploadDimensionLimits(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"pixels", func(c *config.Config) { c.MaxImagePixels = 100 }},
		{"dimension", func(c *config.Config) { c.MaxImageDimension = 10 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, tc.mutate)
			env.register(t, env.client, "dim@example.com", "password123", "")
			csrf := env.csrf(t, env.client)
			data := makePNG(t, 64, 64, false) // 64x64: over pixel and dimension limits

			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			part, err := mw.CreateFormFile("file", "dim.png")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(data); err != nil {
				t.Fatal(err)
			}
			mw.Close()
			req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/upload", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			req.Header.Set("X-CSRF-Token", csrf)
			resp, err := env.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("%s: status = %d, want 422 (body %s)", tc.name, resp.StatusCode, truncate(string(body), 200))
			}
			var apiErr struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(body, &apiErr); err != nil || apiErr.Error.Code != "image_too_large" {
				t.Fatalf("%s: error code = %q, want image_too_large (body %s)", tc.name, apiErr.Error.Code, truncate(string(body), 200))
			}
		})
	}
}

// TestUploadObjectKey pins PLAN 1212: object keys are server-generated
// random values, so a path-traversal filename cannot influence the key or
// the delivered bytes. Two distinct uploads must get distinct keys.
func TestUploadObjectKey(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "key@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	keyRe := regexp.MustCompile(`^i/\d{4}/\d{2}/[a-z2-7]{26}\.png$`)
	urlPath := func(rawURL string) string {
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("parse url %q: %v", rawURL, err)
		}
		return strings.TrimPrefix(u.Path, "/")
	}

	resp1, first := env.upload(t, env.client, makePNG(t, 3, 3, true), "../../../../tmp/evil.png", csrf, "")
	if resp1.StatusCode != http.StatusCreated {
		t.Fatalf("traversal upload status = %d, want 201", resp1.StatusCode)
	}
	if !keyRe.MatchString(urlPath(first.URL)) {
		t.Fatalf("key in url %q does not match %q", first.URL, keyRe)
	}
	if first.Name != "evil.png" {
		t.Fatalf("display name = %q, want evil.png (Base reduction)", first.Name)
	}
	imgResp, err := http.Get(first.URL)
	if err != nil {
		t.Fatal(err)
	}
	imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusOK || imgResp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("GET image status=%d type=%q", imgResp.StatusCode, imgResp.Header.Get("Content-Type"))
	}
	if imgResp.Header.Get("Set-Cookie") != "" {
		t.Fatal("image response must not set cookies")
	}

	resp2, second := env.upload(t, env.client, makePNG(t, 5, 5, true), "normal.png", csrf, "")
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("second upload status = %d, want 201", resp2.StatusCode)
	}
	if second.URL == first.URL {
		t.Fatalf("two distinct images share key %q", second.URL)
	}
	if !keyRe.MatchString(urlPath(second.URL)) {
		t.Fatalf("second key %q does not match %q", second.URL, keyRe)
	}
}

// TestLogSanitization pins PLAN 1223: access logs must not contain secrets
// (passwords, bearer tokens, cookies) and API error bodies must not leak
// internal filesystem paths, DB engine text or stack traces.
func TestLogSanitization(t *testing.T) {
	var buf bytes.Buffer
	env := newTestEnvWithLogger(t, nil, slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	const secretPassword = "password123"
	env.register(t, env.client, "log@example.com", secretPassword, "")
	csrf := env.csrf(t, env.client)

	// Create an API token and use it, so the run contains real secrets.
	payload := strings.NewReader(`{"name":"t","scopes":"upload,read"}`)
	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/tokens", payload)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	tokResp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tokenBody struct {
		Token string `json:"token"`
	}
	err = json.NewDecoder(tokResp.Body).Decode(&tokenBody)
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusCreated || err != nil || tokenBody.Token == "" {
		t.Fatalf("token creation failed: status=%d err=%v", tokResp.StatusCode, err)
	}

	resp, up := env.upload(t, env.newClient(), makePNG(t, 2, 2, false), "x.png", "", tokenBody.Token)
	if resp.StatusCode != http.StatusCreated || up.ID == "" {
		t.Fatalf("bearer upload status = %d", resp.StatusCode)
	}

	// Wrong login, then an unsupported-type upload to exercise error paths.
	anon := env.newClient()
	anonCSRF := env.csrf(t, anon)
	wrongResp, err := anon.PostForm(env.ts.URL+"/login", url.Values{
		"csrf": {anonCSRF}, "email": {"log@example.com"}, "password": {"wrong-password"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wrongResp.Body.Close()
	if wrongResp.StatusCode != http.StatusOK {
		t.Fatalf("wrong login status = %d, want 200", wrongResp.StatusCode)
	}

	badBuf := &bytes.Buffer{}
	mw := multipart.NewWriter(badBuf)
	part, _ := mw.CreateFormFile("file", "fake.png")
	_, _ = part.Write([]byte("not an image"))
	mw.Close()
	badReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/upload", badBuf)
	badReq.Header.Set("Content-Type", mw.FormDataContentType())
	badReq.Header.Set("X-CSRF-Token", csrf)
	badResp, err := env.client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	defer badResp.Body.Close()
	badBody, _ := io.ReadAll(badResp.Body)
	if badResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("bad upload status = %d, want 415", badResp.StatusCode)
	}
	for _, marker := range []string{"sqlite", "/Users", "fujipic.db", "panic", "goroutine"} {
		if strings.Contains(string(badBody), marker) {
			t.Fatalf("error body leaks %q: %s", marker, truncate(string(badBody), 200))
		}
	}

	logText := buf.String()
	if !strings.Contains(logText, "request") {
		t.Fatalf("expected access-log lines, got %s", truncate(logText, 500))
	}
	for _, secret := range []string{secretPassword, "wrong-password", tokenBody.Token, "Bearer", "Cookie"} {
		if strings.Contains(logText, secret) {
			t.Fatalf("access log leaks %q:\n%s", secret, truncate(logText, 1000))
		}
	}
}

// TestDisabledUserSessionsAndTokensRevoked pins PLAN 1397: disabling a user
// immediately invalidates their web session and API tokens.
func TestDisabledUserSessionsAndTokensRevoked(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "victim@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	victim, err := env.store.UserByEmail(context.Background(), "victim@example.com")
	if err != nil {
		t.Fatal(err)
	}

	// Token works before disabling.
	payload := strings.NewReader(`{"name":"t","scopes":"upload,read"}`)
	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/tokens", payload)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	tokResp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tokenBody struct {
		Token string `json:"token"`
	}
	err = json.NewDecoder(tokResp.Body).Decode(&tokenBody)
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusCreated || err != nil || tokenBody.Token == "" {
		t.Fatalf("token creation failed: status=%d err=%v", tokResp.StatusCode, err)
	}
	meReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+tokenBody.Token)
	meResp, err := env.client.Do(meReq)
	if err != nil {
		t.Fatal(err)
	}
	meResp.Body.Close()
	if meResp.StatusCode != http.StatusOK {
		t.Fatalf("bearer /me before disable = %d, want 200", meResp.StatusCode)
	}

	// Admin disables the user.
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "admin2@example.com", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
	adminClient := env.newClient()
	env.login(t, adminClient, "admin2@example.com", "admin-password-123")
	csrfAdmin := env.csrf(t, adminClient)
	disResp, err := adminClient.PostForm(env.ts.URL+"/admin/users/"+victim.ID+"/status", url.Values{
		"csrf": {csrfAdmin}, "status": {"disabled"},
	})
	if err != nil {
		t.Fatal(err)
	}
	disResp.Body.Close()
	if disResp.StatusCode != http.StatusOK || disResp.Request.URL.Path != "/admin" {
		t.Fatalf("disable user status=%d path=%s", disResp.StatusCode, disResp.Request.URL.Path)
	}

	// Bearer token is unusable now.
	revReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
	revReq.Header.Set("Authorization", "Bearer "+tokenBody.Token)
	revResp, err := env.newClient().Do(revReq)
	if err != nil {
		t.Fatal(err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bearer /me after disable = %d, want 401", revResp.StatusCode)
	}

	// Cookie session is revoked: dashboard redirects to login.
	dashResp, err := env.client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, dashResp.Body)
	dashResp.Body.Close()
	if dashResp.StatusCode != http.StatusOK || dashResp.Request.URL.Path != "/login" || strings.Contains(body, "图库") {
		t.Fatalf("disabled user reached dashboard: status=%d path=%s", dashResp.StatusCode, dashResp.Request.URL.Path)
	}

	// Even the audit of the action is recorded.
	audits, err := env.store.ListAudit(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range audits {
		if a.Action == "admin.user_status" && a.Target == victim.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("audit rows %v missing admin.user_status for %s", audits, victim.ID)
	}
}

// TestAdminQuotaAndInvite covers PLAN 1395/1396 admin levers: quota
// adjustment and invite creation, with audit entries for both.
func TestAdminQuotaAndInvite(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "quota.user@example.com", "password123", "")
	victim, err := env.store.UserByEmail(context.Background(), "quota.user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "admin3@example.com", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
	adminClient := env.newClient()
	env.login(t, adminClient, "admin3@example.com", "admin-password-123")

	csrf := env.csrf(t, adminClient)
	quotaResp, err := adminClient.PostForm(env.ts.URL+"/admin/users/"+victim.ID+"/quota", url.Values{
		"csrf": {csrf}, "quota_mb": {"64"},
	})
	if err != nil {
		t.Fatal(err)
	}
	quotaResp.Body.Close()
	if quotaResp.StatusCode != http.StatusOK || quotaResp.Request.URL.Path != "/admin" {
		t.Fatalf("quota update status=%d path=%s", quotaResp.StatusCode, quotaResp.Request.URL.Path)
	}
	got, err := env.store.UserByID(context.Background(), victim.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.QuotaBytes != 64<<20 {
		t.Fatalf("quota_bytes = %d, want %d", got.QuotaBytes, int64(64<<20))
	}

	csrf = env.csrf(t, adminClient)
	invResp, err := adminClient.PostForm(env.ts.URL+"/admin/invites", url.Values{
		"csrf": {csrf}, "days": {"7"},
	})
	if err != nil {
		t.Fatal(err)
	}
	invBody, _ := io.ReadAll(invResp.Body)
	invResp.Body.Close()
	if invResp.StatusCode != http.StatusOK || !strings.Contains(string(invBody), "邀请码") {
		t.Fatalf("create invite status = %d, want 200 admin page with code", invResp.StatusCode)
	}
	invites, err := env.store.ListInvites(context.Background(), 10)
	if err != nil || len(invites) == 0 {
		t.Fatalf("invites = %v, %v", invites, err)
	}

	audits, err := env.store.ListAudit(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var quotaAudited, inviteAudited bool
	for _, a := range audits {
		if a.Action == "admin.user_quota" {
			quotaAudited = true
		}
		if a.Action == "admin.invite_create" {
			inviteAudited = true
		}
	}
	if !quotaAudited || !inviteAudited {
		t.Fatalf("audit missing quota/invite entries: %v", audits)
	}
}

// TestGalleryPaginationAndQuotaDisplay covers PLAN 1387: the API paginates
// by cursor without duplicates, and the dashboard shows live quota usage.
func TestGalleryPaginationAndQuotaDisplay(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "pg@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	ids := map[string]bool{}
	var totalUsed int64
	for i := 1; i <= 5; i++ {
		resp, up := env.upload(t, env.client, makePNG(t, i, i, true), fmt.Sprintf("pg%d.png", i), csrf, "")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload %d: status = %d", i, resp.StatusCode)
		}
		if ids[up.ID] {
			t.Fatalf("duplicate id %s across uploads", up.ID)
		}
		ids[up.ID] = true
		totalUsed += up.Size
	}

	dec := json.NewDecoder
	page := func(cursor string) ([]map[string]any, string) {
		href := env.ts.URL + "/api/v1/images?limit=2"
		if cursor != "" {
			href += "&cursor=" + cursor
		}
		resp, err := env.client.Get(href)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list status = %d", resp.StatusCode)
		}
		var out struct {
			Items      []map[string]any `json:"items"`
			NextCursor string           `json:"next_cursor"`
		}
		if err := dec(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Items, out.NextCursor
	}

	seen := map[string]bool{}
	count := 0
	for cursor, final := "", false; !final; {
		items, next := page(cursor)
		for _, it := range items {
			id, ok := it["id"].(string)
			if !ok || id == "" {
				t.Fatalf("missing image id in item: %+v", it)
			}
			if seen[id] {
				t.Fatalf("id %s seen twice across pages", id)
			}
			seen[id] = true
			count++
		}
		if next == "" {
			final = true
		} else {
			cursor = next
		}
	}
	if count != 5 || len(seen) != 5 {
		t.Fatalf("paginated %d items, want 5 distinct", count)
	}

	// Dashboard quota line: used / quota with the app's own formatting.
	dashResp, err := env.client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	dashBody := readBody(t, dashResp.Body)
	dashResp.Body.Close()
	if dashResp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200", dashResp.StatusCode)
	}
	// Test quota is 10 MiB (DefaultQuotaBytes); totalUsed < 1 KiB.
	want := fmt.Sprintf("%d B / 10.0 MiB", totalUsed)
	if !strings.Contains(dashBody, want) {
		t.Fatalf("dashboard missing quota %q; want line containing %q", want, truncate(dashBody, 300))
	}
}

// TestPublicContactFooter covers PLAN 1226: a public abuse contact is
// shown in footers when CONTACT_EMAIL is configured, hidden when empty.
func TestPublicContactFooter(t *testing.T) {
	bare := newTestEnv(t, nil)
	resp, err := http.Get(bare.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(body, "mailto:") {
		t.Fatal("default login footer must not contain a contact link")
	}

	with := newTestEnv(t, func(c *config.Config) { c.PublicContact = "abuse@example.com" })
	resp, err = http.Get(with.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	body = readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, `mailto:abuse@example.com`) ||
		!strings.Contains(body, "Report abuse") {
		t.Fatalf("configured footer missing contact link:\n%s", truncate(body, 400))
	}
}

// TestAuditTrailPersistence exercises the mutation audit writes end to end:
// register, upload, delete, token create/revoke and password change must
// each leave an actor/action/target record.
func TestAuditTrailPersistence(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "audit@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	_, up := env.upload(t, env.client, makePNG(t, 2, 2, false), "a.png", csrf, "")
	if up.ID == "" {
		t.Fatal("upload failed")
	}
	delReq := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delReq.Header.Set("X-CSRF-Token", csrf)
	delResp, err := env.client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d", delResp.StatusCode)
	}

	payload := strings.NewReader(`{"name":"t","scopes":"upload,read,delete"}`)
	tokReq := mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/tokens", payload)
	tokReq.Header.Set("Content-Type", "application/json")
	tokReq.Header.Set("X-CSRF-Token", csrf)
	tokResp, err := env.client.Do(tokReq)
	if err != nil {
		t.Fatal(err)
	}
	var tokBody struct {
		ID string `json:"id"`
	}
	err = json.NewDecoder(tokResp.Body).Decode(&tokBody)
	tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusCreated || err != nil || tokBody.ID == "" {
		t.Fatalf("create token status=%d err=%v id=%q", tokResp.StatusCode, err, tokBody.ID)
	}
	revReq := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/tokens/"+tokBody.ID, nil)
	revReq.Header.Set("X-CSRF-Token", csrf)
	revResp, err := env.client.Do(revReq)
	if err != nil {
		t.Fatal(err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke token status = %d, want 204", revResp.StatusCode)
	}

	csrf = env.csrf(t, env.client)
	pwResp, err := env.client.PostForm(env.ts.URL+"/settings/password", url.Values{
		"csrf": {csrf}, "current": {"password123"}, "new": {"new-password-456"}, "confirm": {"new-password-456"},
	})
	if err != nil {
		t.Fatal(err)
	}
	pwResp.Body.Close()
	if pwResp.StatusCode != http.StatusOK || pwResp.Request.URL.Path != "/settings" {
		t.Fatalf("password change status=%d path=%s", pwResp.StatusCode, pwResp.Request.URL.Path)
	}

	audits, err := env.store.ListAudit(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]bool{}
	for _, a := range audits {
		actions[a.Action] = true
		if a.CreatedAt <= 0 {
			t.Errorf("audit %s has no timestamp", a.Action)
		}
	}
	for _, want := range []string{"user.register", "image.delete", "token.create", "token.revoke", "user.password_change"} {
		if !actions[want] {
			t.Errorf("missing audit action %q (have %v)", want, actions)
		}
	}
}

// TestDashboardQuotaProgressAndMarkdown pins the CSP-safe quota bar and the
// server-side Markdown escaping used by the gallery copy button.
func TestDashboardQuotaProgressAndMarkdown(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "dash@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	_, up := env.upload(t, env.client, makePNG(t, 2, 2, false), "a]b.png", csrf, "")
	if up.ID == "" {
		t.Fatal("upload failed")
	}

	resp, err := env.client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	page := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(page, `style="width:`) {
		t.Fatal("dashboard still relies on an inline style blocked by CSP")
	}
	if !strings.Contains(page, `<progress class="bar"`) {
		t.Fatal("dashboard is missing the progress-element quota bar")
	}
	if !strings.Contains(page, `data-copy="![a\]b.png](`) {
		t.Fatal("dashboard Markdown button does not escape the filename")
	}
	if strings.Contains(page, `data-copy="![a]b.png](`) {
		t.Fatal("dashboard Markdown button contains an unescaped bracket")
	}
}

// TestUploadStaticWiring pins PLAN 1386's no-browser-DOM surface: the
// dashboard must expose the drag/drop/paste elements and script hooks, and
// the served script must wire them to the API upload endpoint.
// TestWebUploadCleansMultipartTempFiles pins PERF-02: the web upload
// handler removes the Go multipart spill files it creates on disk.
// TestWebUploadRateLimit pins BUS-03: the browser upload endpoint shares
// the per-user 60/minute bucket with the API endpoint.
func TestWebUploadRateLimit(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "web-rl@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	data := makePNG(t, 1, 1, false)

	post := func() (*http.Response, error) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		if err := mw.WriteField("csrf", csrf); err != nil {
			return nil, err
		}
		part, err := mw.CreateFormFile("file", "tiny.png")
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(data); err != nil {
			return nil, err
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return env.client.Do(req)
	}

	var last *http.Response
	for i := 0; i < 61; i++ {
		resp, err := post()
		if err != nil {
			t.Fatal(err)
		}
		last = resp
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if i < 60 && resp.StatusCode != http.StatusOK {
			t.Fatalf("web upload %d: status = %d, want 200 (%s)", i+1, resp.StatusCode, truncate(string(body), 200))
		}
	}
	if last.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("61st web upload status = %d, want 429", last.StatusCode)
	}
	if got := last.Header.Get("Retry-After"); got == "" {
		t.Fatal("web upload 429 missing Retry-After")
	}
}

func TestWebUploadCleansMultipartTempFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	env := newTestEnv(t, func(c *config.Config) { c.MaxUploadBytes = 8 << 20 })
	env.register(t, env.client, "multipart@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	snapshot := func() map[string]bool {
		t.Helper()
		entries, err := os.ReadDir(tmp)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "multipart-") {
				out[entry.Name()] = true
			}
		}
		return out
	}
	before := snapshot()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("csrf", csrf); err != nil {
		t.Fatal(err)
	}
	fileWriter, err := mw.CreateFormFile("file", "big.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fileWriter.Write(makePNG(t, 1200, 1200, true)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := mustNewRequest(t, http.MethodPost, env.ts.URL+"/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "上传成功") {
		t.Fatalf("web upload status=%d body=%s", resp.StatusCode, truncate(body, 300))
	}

	after := snapshot()
	for name := range after {
		if !before[name] {
			t.Fatalf("multipart temp file not removed: %s", name)
		}
	}
}

func TestUploadStaticWiring(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "static@example.com", "password123", "")

	dashResp, err := env.client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	dashBody := readBody(t, dashResp.Body)
	dashResp.Body.Close()
	if dashResp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d, want 200", dashResp.StatusCode)
	}
	if !strings.Contains(dashBody, `id="upload-form"`) ||
		!strings.Contains(dashBody, `id="dropzone"`) ||
		!strings.Contains(dashBody, `id="file-input"`) ||
		!strings.Contains(dashBody, `type="file"`) ||
		!strings.Contains(dashBody, `name="file"`) ||
		!strings.Contains(dashBody, `multiple`) ||
		!strings.Contains(dashBody, "/static/app.js") {
		t.Fatal("dashboard is missing drag/paste upload wiring elements")
	}

	jsResp, err := http.Get(env.ts.URL + "/static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := readBody(t, jsResp.Body)
	jsResp.Body.Close()
	if jsResp.StatusCode != http.StatusOK {
		t.Fatalf("app.js status = %d, want 200", jsResp.StatusCode)
	}
	for _, want := range []string{
		`getElementById("dropzone")`,
		`getElementById("file-input")`,
		`"dragenter"`,
		`"dragover"`,
		`"dragleave"`,
		`"drop"`,
		`e.dataTransfer.files`,
		`document.addEventListener("paste"`,
		`e.clipboardData?.files`,
		`uploadFiles(input.files)`,
		`xhr.open("POST", "/api/v1/upload")`,
		`navigator.clipboard.writeText`,
		`progress.value = pct`,
		`quota.querySelector(".bar").value`,
		// Deleting the last card recreates the empty-state placeholder, so it
		// must carry the same id the upload path removes.
		`empty.id = "gallery-empty"`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("static app.js missing %q", want)
		}
	}
	if strings.Contains(js, ".style.width") {
		t.Fatal("static app.js still uses an inline style blocked by CSP")
	}
}

// TestComposeUsesTrustedProxyCIDRs guards the production Compose variable
// name: a typo here silently ignored operator-supplied trusted proxy CIDRs.
func TestComposeUsesTrustedProxyCIDRs(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "..", "deploy", "compose.prod.yml"))
	if err != nil {
		t.Fatal(err)
	}
	compose := string(data)
	if strings.Contains(compose, "TRUST_PROXY_CIDARS") {
		t.Fatal("compose.prod.yml contains the misspelled TRUST_PROXY_CIDARS")
	}
	if !strings.Contains(compose, "TRUSTED_PROXY_CIDRS:") {
		t.Fatal("compose.prod.yml does not wire TRUSTED_PROXY_CIDRS")
	}
	// The bundled Caddyfile strips CF-Connecting-IP before proxying, so the
	// Compose default must use the header Caddy actually sets.
	if !strings.Contains(compose, "CLIENT_IP_HEADER: ${CLIENT_IP_HEADER:-X-Forwarded-For}") {
		t.Fatal("compose.prod.yml does not default CLIENT_IP_HEADER to X-Forwarded-For")
	}
	caddy, err := os.ReadFile(filepath.Join("..", "..", "deploy", "Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(caddy), "-CF-Connecting-IP") {
		t.Fatal("deploy/Caddyfile no longer strips CF-Connecting-IP")
	}
}

// TestDeploymentGuideAndVerifyScriptMatchRoutes guards the public API contract:
// every documented operation and every operation invoked by
// scripts/verify-cdn.sh must correspond to an operation registered in
// server.go, and every API/origin route registered there must be documented.
func TestDeploymentGuideAndVerifyScriptMatchRoutes(t *testing.T) {
	t.Parallel()
	readRepoFile := func(name string) string {
		t.Helper()
		path := filepath.Join("..", "..", name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(data)
	}

	// Actual API/origin routes registered in server.go.
	serverSource := readRepoFile(filepath.Join("internal", "server", "server.go"))
	actualOps := map[string]struct{}{}
	routeRe := regexp.MustCompile(`mux\.(?:HandleFunc|Handle)\("([A-Z]+)\s+([^"]+)"`)
	for _, match := range routeRe.FindAllStringSubmatch(serverSource, -1) {
		path := strings.ReplaceAll(match[2], "{key...}", "{key}")
		if strings.HasPrefix(path, "/api/") || path == "/i/{key}" || path == "/healthz" || path == "/readyz" {
			actualOps[match[1]+" "+path] = struct{}{}
		}
	}
	if len(actualOps) == 0 {
		t.Fatal("no API routes parsed from internal/server/server.go")
	}

	routeSupported := func(op string) bool {
		if _, ok := actualOps[op]; ok {
			return true
		}
		parts := strings.SplitN(op, " ", 2)
		if len(parts) != 2 {
			return false
		}
		// http.ServeMux automatically supports HEAD on GET patterns.
		_, getExists := actualOps["GET "+parts[1]]
		return parts[0] == "HEAD" && getExists
	}

	// The deployment guide's API table replaces the former OpenAPI document.
	guide := readRepoFile(filepath.Join("docs", "DEPLOYMENT.md"))
	documentedOps := map[string]struct{}{}
	operationRe := regexp.MustCompile("(?m)^\\| (GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) \\| `(/[^`]+)` \\|")
	for _, match := range operationRe.FindAllStringSubmatch(guide, -1) {
		documentedOps[match[1]+" "+match[2]] = struct{}{}
	}
	if len(documentedOps) == 0 {
		t.Fatal("no API operations parsed from docs/DEPLOYMENT.md")
	}
	for op := range documentedOps {
		if !routeSupported(op) {
			t.Errorf("documented API route is not registered: %s", op)
		}
	}
	for op := range actualOps {
		if _, ok := documentedOps[op]; !ok {
			t.Errorf("registered route is missing from deployment guide: %s", op)
		}
	}

	// Endpoints invoked by scripts/verify-cdn.sh.
	script := readRepoFile(filepath.Join("scripts", "verify-cdn.sh"))
	normalizeScriptPath := func(rawPath string) string {
		path := strings.ReplaceAll(rawPath, "/$image_id", "/{id}")
		return strings.ReplaceAll(path, "{image_id}", "{id}")
	}
	scriptOps := map[string]struct{}{}
	scriptPaths := map[string]struct{}{}
	scriptExplicitRe := regexp.MustCompile(`-X\s+(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s+"\$PIC_BASE(/[^"\s]+)"`)
	for _, match := range scriptExplicitRe.FindAllStringSubmatch(script, -1) {
		path := normalizeScriptPath(match[2])
		scriptOps[match[1]+" "+path] = struct{}{}
		scriptPaths[path] = struct{}{}
	}
	scriptPlainRe := regexp.MustCompile(`"\$PIC_BASE(/[^"\s]+)"`)
	for _, match := range scriptPlainRe.FindAllStringSubmatch(script, -1) {
		path := normalizeScriptPath(match[1])
		if _, exists := scriptPaths[path]; exists {
			continue
		}
		scriptOps["GET "+path] = struct{}{}
		scriptPaths[path] = struct{}{}
	}
	// The script follows the returned image URL (an /i/{key} origin path);
	// it also uses codeless `$IMG_BASE` only as a stripped input, so those
	// dynamic image calls are represented with their explicit methods.
	if strings.Contains(script, `image_url=$(python3`) && strings.Contains(script, `"$image_url"`) {
		scriptOps["GET /i/{key}"] = struct{}{}
		scriptOps["HEAD /i/{key}"] = struct{}{}
	}
	for op := range scriptOps {
		if !routeSupported(op) {
			t.Errorf("verify-cdn.sh endpoint is not registered: %s", op)
		}
		if _, ok := documentedOps[op]; !ok {
			t.Errorf("verify-cdn.sh endpoint is not documented: %s", op)
		}
	}
}

func TestVerifyCDNPreservesDeduplicatedImage(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"bash", "curl", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/upload" {
			t.Errorf("deduplicated image must not be touched: %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"existing-image","url":"https://img.example.test/i/existing.png","deduplicated":true}`)
	}))
	defer ts.Close()
	file := filepath.Join(t.TempDir(), "test.png")
	if err := os.WriteFile(file, makePNG(t, 1, 1, false), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "../../scripts/verify-cdn.sh", ts.URL, "https://img.example.test", file)
	cmd.Env = append(os.Environ(), "FUJIPIC_TOKEN=test-token")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "preserved it") {
		t.Fatalf("script did not stop safely: %v %s", err, out)
	}
}

func TestStaticAssetURLsTrackContents(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, nil)
	resp, err := env.client.Get(env.ts.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	page, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login: status=%d err=%v", resp.StatusCode, err)
	}
	for _, name := range []string{"app.js", "app.css"} {
		body, err := os.ReadFile("../../web/static/" + name)
		if err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("/static/%s?v=%x", name, sha256.Sum256(body))
		if !strings.Contains(string(page), path) {
			t.Fatalf("missing content-versioned %s", name)
		}
		asset, err := http.Get(env.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(asset.Body)
		asset.Body.Close()
		if err != nil || asset.StatusCode != 200 || !bytes.Equal(body, got) {
			t.Fatalf("versioned asset not served correctly: %s", name)
		}
	}
}

// TestTokenTTLAppliesDefaultExpiry pins that TOKEN_TTL is honored when the
// caller does not ask for an explicit lifetime, and that an explicit
// expires_in_days still wins.
func TestTokenTTLAppliesDefaultExpiry(t *testing.T) {
	env := newTestEnv(t, func(cfg *config.Config) { cfg.TokenTTL = 2 * time.Hour })
	env.register(t, env.client, "token-ttl@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	create := func(body string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/tokens", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			payload, _ := io.ReadAll(resp.Body)
			t.Fatalf("create token status = %d: %s", resp.StatusCode, truncate(string(payload), 300))
		}
	}
	create(`{"name":"default-ttl","scopes":"upload,read"}`)
	create(`{"name":"zero-default-ttl","scopes":"read","expires_in_days":0}`)
	create(`{"name":"explicit","scopes":"upload,read","expires_in_days":1}`)
	create(`{"name":"permanent","scopes":"read","expires_in_days":-1}`)

	user, err := env.store.UserByEmail(context.Background(), "token-ttl@example.com")
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := env.store.ListTokens(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 4 {
		t.Fatalf("tokens = %d, want 4", len(tokens))
	}
	now := time.Now().Unix()
	for _, tok := range tokens {
		if tok.Name == "permanent" {
			if tok.ExpiresAt != nil {
				t.Fatal("explicit permanent token has an expiry")
			}
			continue
		}
		if tok.ExpiresAt == nil {
			t.Fatalf("token %q has no expiry", tok.Name)
		}
		want := int64(2 * 60 * 60)
		if tok.Name == "explicit" {
			want = 24 * 60 * 60
		}
		got := *tok.ExpiresAt - now
		if got < want-60 || got > want+60 {
			t.Fatalf("token %q expires in %ds, want about %ds", tok.Name, got, want)
		}
	}
}

// TestTokenDeleteWebReportsDatabaseErrors pins that a failed revocation is not
// misreported as a missing token.
func TestTokenDeleteWebReportsDatabaseErrors(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "token-delete-db@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	if _, err := env.db.Exec(`DROP TABLE api_tokens`); err != nil {
		t.Fatal(err)
	}
	resp, err := env.client.PostForm(env.ts.URL+"/settings/tokens/tok_missing/delete", url.Values{"csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("delete token with broken database status = %d, want 500", resp.StatusCode)
	}
}

// TestAPIMeReportsDatabaseErrors pins that /api/v1/me does not silently report
// a zero image count when the images table is unreadable.
func TestAPIMeReportsDatabaseErrors(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "me-db@example.com", "password123", "")
	if _, err := env.db.Exec(`DROP TABLE images`); err != nil {
		t.Fatal(err)
	}
	resp, err := env.client.Get(env.ts.URL + "/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("GET /api/v1/me with broken database = %d, want 500", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "internal_error" {
		t.Fatalf("error code = %q, want internal_error", body.Error.Code)
	}
}

// TestAdminPageReportsDatabaseErrors pins that the admin page fails loudly
// instead of rendering empty invite or audit sections on a database error.
func TestAdminPageReportsDatabaseErrors(t *testing.T) {
	for _, table := range []string{"invites", "audit_logs"} {
		t.Run(table, func(t *testing.T) {
			env := newTestEnv(t, nil)
			hash, err := auth.HashPassword("admin-password-123")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().Unix()
			admin := &model.User{
				ID: id.New("usr"), Email: "admin-db@example.com", PasswordHash: hash,
				Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
			}
			if err := env.store.CreateUser(context.Background(), admin); err != nil {
				t.Fatal(err)
			}
			env.login(t, env.client, "admin-db@example.com", "admin-password-123")
			if _, err := env.db.Exec(`DROP TABLE ` + table); err != nil {
				t.Fatal(err)
			}
			resp, err := env.client.Get(env.ts.URL + "/admin")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusInternalServerError {
				t.Fatalf("GET /admin with missing %s table = %d, want 500", table, resp.StatusCode)
			}
		})
	}
}

// TestSettingsTokenDisplayOnceAndRevoke covers PLAN 1388: the settings page
// creates and revokes web-session API tokens, and the plaintext appears
// only in the immediate creation response.
func TestSettingsTokenDisplayOnceAndRevoke(t *testing.T) {
	env := newTestEnv(t, func(cfg *config.Config) { cfg.TokenTTL = 90 * 24 * time.Hour })
	env.register(t, env.client, "settings-token@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	createResp, err := env.client.PostForm(env.ts.URL+"/settings/tokens", url.Values{
		"csrf": {csrf}, "name": {"web-token-e2e"}, "scopes": {"upload,read"}, "days": {"-1"},
	})
	if err != nil {
		t.Fatalf("create web token: %v", err)
	}
	createBody, _ := io.ReadAll(createResp.Body)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusOK || !strings.Contains(string(createBody), "新 Token（只显示这一次）") {
		t.Fatalf("create web token response = %d, body=%s", createResp.StatusCode, truncate(string(createBody), 300))
	}
	tokenRe := regexp.MustCompile(`<code class="token">([^<]+)</code>`)
	plaintext := tokenRe.FindStringSubmatch(string(createBody))[1]
	if !strings.HasPrefix(plaintext, "fp_") {
		t.Fatalf("plaintext token = %q, want fp_ prefix", plaintext)
	}

	user, err := env.store.UserByEmail(context.Background(), "settings-token@example.com")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := env.store.ListTokens(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 {
		t.Fatalf("stored tokens = %d, want 1", len(stored))
	}
	storedToken := stored[0]
	if storedToken.ExpiresAt != nil {
		t.Fatal("web token created with -1 days has an expiry")
	}
	if storedToken.TokenHash == plaintext || storedToken.TokenPrefix == plaintext {
		t.Fatal("full plaintext token was persisted")
	}

	settingsResp, err := env.client.Get(env.ts.URL + "/settings")
	if err != nil {
		t.Fatal(err)
	}
	settingsText := readBody(t, settingsResp.Body)
	settingsResp.Body.Close()
	if settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("settings status = %d, want 200", settingsResp.StatusCode)
	}
	if strings.Contains(settingsText, plaintext) {
		t.Fatal("settings page exposes the full token after creation")
	}
	if !strings.Contains(settingsText, storedToken.TokenPrefix) {
		t.Fatalf("settings page does not show the token prefix %q", storedToken.TokenPrefix)
	}

	listReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/tokens", nil)
	listResp, err := env.client.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	listBody := readBody(t, listResp.Body)
	listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK || strings.Contains(listBody, plaintext) {
		t.Fatalf("token list status=%d leaks plaintext=%v", listResp.StatusCode, strings.Contains(listBody, plaintext))
	}

	// The created token works until the settings page revokes it.
	meReq := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+plaintext)
	meResp, err := env.newClient().Do(meReq)
	if err != nil {
		t.Fatal(err)
	}
	meResp.Body.Close()
	if meResp.StatusCode != http.StatusOK {
		t.Fatalf("bearer /me = %d, want 200", meResp.StatusCode)
	}

	csrf = env.csrf(t, env.client)
	deleteResp, err := env.client.PostForm(env.ts.URL+"/settings/tokens/"+storedToken.ID+"/delete", url.Values{"csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	deleteBody := readBody(t, deleteResp.Body)
	deleteResp.Body.Close()
	if deleteResp.StatusCode != http.StatusOK || deleteResp.Request.URL.Path != "/settings" || !strings.Contains(deleteBody, "Token 已撤销。") {
		t.Fatalf("delete token web status=%d path=%s body=%s", deleteResp.StatusCode, deleteResp.Request.URL.Path, truncate(deleteBody, 300))
	}

	remaining, err := env.store.ListTokens(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("tokens after web revoke = %d, want 0", len(remaining))
	}
	revokedReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/me", nil)
	revokedReq.Header.Set("Authorization", "Bearer "+plaintext)
	revokedResp, err := env.newClient().Do(revokedReq)
	if err != nil {
		t.Fatal(err)
	}
	revokedResp.Body.Close()
	if revokedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked bearer /me = %d, want 401", revokedResp.StatusCode)
	}
}

func TestAdminBucketFormPreservesRegionalCredentials(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	var calls int
	registry, err := bucket.NewRegistry(env.store, env.objects, testStorageEncryptionKey,
		func(_ context.Context, row model.StorageBucket, secret string) (storage.Store, error) {
			calls++
			if row.Region != "af-johannesburg-1" || row.AccessKeyID != "jnb-access" ||
				secret != "secret+with/slash=and&symbols" || !row.ForcePathStyle || row.Bucket != "jnb-private" {
				t.Error("admin form changed regional credentials or bucket settings")
			}
			return storage.NewMemory(), nil
		}, false)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(env.cfg, env.store, registry, env.uploads, cdn.None{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	env.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(env.ts.Close)
	env.cfg.AppBaseURL = env.ts.URL
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{ID: id.New("usr"), Email: "regional-admin@example.test", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now}
	if err := env.store.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	env.login(t, env.client, admin.Email, "admin-password-123")
	resp, err := env.client.PostForm(env.ts.URL+"/admin/buckets", url.Values{
		"csrf": {env.csrf(t, env.client)}, "name": {"Johannesburg"}, "region": {"af-johannesburg-1"},
		"bucket": {"jnb-private"}, "access_key_id": {"jnb-access"},
		"secret_access_key": {"secret+with/slash=and&symbols"}, "force_path_style": {"1"},
		"max_gb": {"17.69"}, "priority": {"100"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || calls != 1 {
		t.Fatalf("create regional bucket: HTTP %d, factory calls %d", resp.StatusCode, calls)
	}
	rows, err := env.store.ListStorageBuckets(ctx)
	if err != nil || len(rows) != 2 || rows[1].MaxBytes != 18994492866 {
		t.Fatal("regional form did not persist the exact decimal capacity")
	}
}

func TestAdminBucketPoolUploadAndDelete(t *testing.T) {
	env := newTestEnv(t, nil)
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "pool-admin@example.com", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(context.Background(), admin); err != nil {
		t.Fatal(err)
	}
	env.login(t, env.client, admin.Email, "admin-password-123")
	page, err := env.client.Get(env.ts.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err := io.ReadAll(page.Body)
	page.Body.Close()
	if err != nil || page.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin status=%d err=%v", page.StatusCode, err)
	}
	if !regexp.MustCompile(`name="priority"[^>]*value="100"`).Match(pageBody) {
		t.Fatal("new bucket form must default priority to 100")
	}
	// Native number inputs handle partially typed decimals differently across
	// browser locales. Both add/edit capacity fields must preserve typed text;
	// browser pattern validation and the exact server parser validate on submit.
	capacityInputs := regexp.MustCompile(`<input\b[^>]*name="max_gb"[^>]*>`).FindAll(pageBody, -1)
	if len(capacityInputs) < 2 {
		t.Fatal("missing add/edit bucket capacity inputs")
	}
	for _, field := range capacityInputs {
		for _, attribute := range []string{`type="text"`, `inputmode="decimal"`, `pattern=`, `maxlength="128"`, `required`} {
			if !strings.Contains(string(field), attribute) {
				t.Fatalf("capacity field missing %s", attribute)
			}
		}
	}
	csrf := env.csrf(t, env.client)
	ctx := context.Background()

	resp, err := env.client.PostForm(env.ts.URL+"/admin/buckets", url.Values{
		"csrf":              {csrf},
		"name":              {"OCI Tokyo"},
		"region":            {"ap-tokyo-1"},
		"bucket":            {"fujipic-test"},
		"access_key_id":     {"AKIAEXAMPLE"},
		"secret_access_key": {"super-secret"},
		"max_gb":            {"0.001"},
		"priority":          {"10"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "OCI Tokyo") {
		t.Fatalf("add bucket status=%d body=%s", resp.StatusCode, truncate(string(body), 400))
	}
	list, err := env.store.ListStorageBuckets(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("stored buckets = %+v, %v", list, err)
	}
	var b *model.StorageBucket
	for i := range list {
		if list[i].Name == "OCI Tokyo" {
			b = &list[i]
		}
	}
	if b == nil || b.MaxBytes <= 0 || b.Priority != 10 {
		t.Fatalf("admin bucket settings = %+v", b)
	}
	custom := env.customObjects[b.ID]
	if custom == nil {
		t.Fatal("bucket factory was not called for the new bucket")
	}
	// Prefer the custom bucket explicitly; the default bucket now starts at 0.
	def, err := env.store.StorageBucketByID(ctx, model.DefaultBucketID)
	if err != nil {
		t.Fatal(err)
	}
	def.Priority = 1000
	if err := env.store.UpdateStorageBucket(ctx, def); err != nil {
		t.Fatal(err)
	}

	data := makePNG(t, 4, 4, false)
	upResp, up := env.upload(t, env.client, data, "custom.png", csrf, "")
	if upResp.StatusCode != http.StatusCreated {
		t.Fatalf("bucket upload status = %d", upResp.StatusCode)
	}
	if up.BucketID != b.ID {
		t.Fatalf("upload bucket_id = %q, want %q (automatic priority selection)", up.BucketID, b.ID)
	}
	if env.objects.Len() != 0 || custom.Len() != 1 {
		t.Fatalf("objects default=%d custom=%d, want 0 and 1", env.objects.Len(), custom.Len())
	}

	getResp, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
		t.Fatalf("custom bucket image GET status=%d", getResp.StatusCode)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delReq.Header.Set("X-CSRF-Token", csrf)
	delResp, err := env.client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete image status = %d", delResp.StatusCode)
	}
	if custom.Len() != 0 {
		t.Fatalf("custom bucket still has %d objects after delete", custom.Len())
	}
	released, err := env.store.StorageBucketByID(ctx, b.ID)
	if err != nil || released.UsedBytes != 0 {
		t.Fatalf("bucket usage after delete = %+v, %v", released, err)
	}

	resp, err = env.client.PostForm(env.ts.URL+"/admin/buckets/"+b.ID+"/delete", url.Values{"csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	delBucketBody := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/admin" || !strings.Contains(delBucketBody, "存储桶已删除。") {
		t.Fatalf("delete bucket status=%d path=%s body=%s", resp.StatusCode, resp.Request.URL.Path, truncate(delBucketBody, 300))
	}
	if _, err := env.store.StorageBucketByID(ctx, b.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bucket still exists after delete: %v", err)
	}

	// The environment bucket is permanent.
	resp, err = env.client.PostForm(env.ts.URL+"/admin/buckets/"+model.DefaultBucketID+"/delete", url.Values{"csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	delDefBody := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/admin" || !strings.Contains(delDefBody, "服务器默认存储桶不能删除。") {
		t.Fatalf("delete default bucket status=%d path=%s body=%s", resp.StatusCode, resp.Request.URL.Path, truncate(delDefBody, 300))
	}
	if _, err := env.store.StorageBucketByID(ctx, model.DefaultBucketID); err != nil {
		t.Fatalf("default bucket was removed: %v", err)
	}
}

func TestUploadRejectsFullBucketPool(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "full@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	ctx := context.Background()

	def, err := env.store.StorageBucketByID(ctx, model.DefaultBucketID)
	if err != nil {
		t.Fatal(err)
	}
	def.MaxBytes = 1
	if err := env.store.UpdateStorageBucket(ctx, def); err != nil {
		t.Fatal(err)
	}
	resp, _ := env.upload(t, env.client, makePNG(t, 32, 32, true), "full.png", csrf, "")
	if resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("full pool upload status = %d, want 507", resp.StatusCode)
	}
	user, err := env.store.UserByEmail(ctx, "full@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if user.UsedBytes != 0 {
		t.Fatalf("used_bytes = %d after rejected upload, want 0", user.UsedBytes)
	}
	if env.objects.Len() != 0 {
		t.Fatalf("default bucket has %d objects after rejected upload", env.objects.Len())
	}
	def, err = env.store.StorageBucketByID(ctx, model.DefaultBucketID)
	if err != nil || def.UsedBytes != 0 {
		t.Fatalf("bucket usage after rejected upload = %+v, %v", def, err)
	}
}

func TestImageIfRangeHonorsValidator(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "ifrange@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	data := makePNG(t, 8, 8, false)
	_, up := env.upload(t, env.client, data, "ifrange.png", csrf, "")

	base, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	base.Body.Close()
	etag := base.Header.Get("ETag")
	if etag == "" {
		t.Fatal("image response has no ETag")
	}

	rangeReq := func(ifRange string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, up.URL, nil)
		req.Header.Set("Range", "bytes=0-9")
		req.Header.Set("If-Range", ifRange)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := rangeReq(etag)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || len(body) != 10 {
		t.Fatalf("matching If-Range status=%d len=%d, want 206/10", resp.StatusCode, len(body))
	}

	resp = rangeReq(`"stale"`)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) {
		t.Fatalf("stale If-Range status=%d len=%d, want full 200", resp.StatusCode, len(body))
	}
}

func TestUploadAcceptsCaseInsensitiveMultipartMediaType(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "multipart@example.com", "password123", "")
	csrf := env.csrf(t, env.client)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "case.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(makePNG(t, 4, 4, false)); err != nil {
		t.Fatal(err)
	}
	mw.Close()

	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/upload", &buf)
	ct := mw.FormDataContentType()
	req.Header.Set("Content-Type", strings.Replace(ct, "multipart/form-data", "Multipart/Form-Data", 1))
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("uppercase multipart upload status = %d, want 201: %s", resp.StatusCode, truncate(string(body), 300))
	}
}

func TestRegisterRejectsShortMultibytePassword(t *testing.T) {
	env := newTestEnv(t, nil)
	client := env.newClient()
	csrf := env.csrf(t, client)
	resp, err := client.PostForm(env.ts.URL+"/register", url.Values{
		"csrf": {csrf}, "email": {"short@example.com"}, "password": {"密码密码密码"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := readBody(t, resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "密码长度需在 10 到 200 个字符之间") {
		t.Fatalf("six-character password was not rejected: status=%d body=%s", resp.StatusCode, truncate(body, 300))
	}
}

func TestLoginRejectsOversizedPasswordUniformlyWithoutHittingStore(t *testing.T) {
	t.Run("oversized_uniform_and_bypasses_store", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.register(t, env.client, "user@example.com", "password123", "")

		postLogin := func(email, password string) (int, string, []*http.Cookie) {
			t.Helper()
			c := env.newClient()
			csrf := env.csrf(t, c)
			resp, err := c.PostForm(env.ts.URL+"/login", url.Values{
				"csrf": {csrf}, "email": {email}, "password": {password},
			})
			if err != nil {
				t.Fatalf("login post: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(body), resp.Cookies()
		}

		for _, tc := range []struct {
			name     string
			email    string
			password string
		}{
			{"existing 201 ascii", "user@example.com", strings.Repeat("a", 201)},
			{"unknown 201 ascii", "ghost@example.com", strings.Repeat("a", 201)},
			{"existing 201 multibyte", "user@example.com", strings.Repeat("密", 201)},
			{"unknown 801 bytes", "ghost@example.com", strings.Repeat("x", 801)},
		} {
			status, body, cookies := postLogin(tc.email, tc.password)
			if status != http.StatusOK || !strings.Contains(body, "邮箱或密码不正确") {
				t.Fatalf("%s: status=%d body=%s", tc.name, status, truncate(body, 300))
			}
			for _, ck := range cookies {
				if ck.Name == "fujipic_session" && ck.Value != "" {
					t.Fatalf("%s: unexpectedly created session cookie", tc.name)
				}
			}
		}

		// Close the DB to prove oversized passwords short-circuit before
		// s.store.UserByEmail and Argon2id hashing (normal passwords fail with 500).
		if err := env.db.Close(); err != nil {
			t.Fatal(err)
		}
		status, body, _ := postLogin("user@example.com", strings.Repeat("密", 201))
		if status != http.StatusOK || !strings.Contains(body, "邮箱或密码不正确") {
			t.Fatalf("oversized password hit closed DB: status=%d body=%s", status, truncate(body, 300))
		}
		normalStatus, _, _ := postLogin("user@example.com", "password123")
		if normalStatus != http.StatusInternalServerError {
			t.Fatalf("normal password against closed DB = %d, want 500", normalStatus)
		}
	})

	t.Run("accepts_200_multibyte_and_short_legacy_passwords", func(t *testing.T) {
		env := newTestEnv(t, nil)
		longMultibyte := strings.Repeat("密", 200)
		env.register(t, env.client, "multi@example.com", longMultibyte, "")
		c1 := env.newClient()
		env.login(t, c1, "multi@example.com", longMultibyte)

		legacyHash, err := auth.HashPassword("shortpw")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().Unix()
		if err := env.store.CreateUser(context.Background(), &model.User{
			ID:           id.New("usr"),
			Email:        "legacy@example.com",
			PasswordHash: legacyHash,
			Role:         "user",
			Status:       "active",
			QuotaBytes:   1 << 30,
			CreatedAt:    now,
			UpdatedAt:    now,
		}); err != nil {
			t.Fatal(err)
		}
		c2 := env.newClient()
		env.login(t, c2, "legacy@example.com", "shortpw")
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func TestSettingsPasswordChangeValidationAndRevocation(t *testing.T) {
	createAPIToken := func(t *testing.T, env *testEnv, c *http.Client, name string) string {
		t.Helper()
		req := mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/tokens", strings.NewReader(`{"name":"`+name+`","scopes":"upload,read"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", env.csrf(t, c))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw := readBody(t, resp.Body)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create token %s status=%d body=%s", name, resp.StatusCode, raw)
		}
		var out struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Token == "" {
			t.Fatalf("decode token %s: err=%v raw=%s", name, err, raw)
		}
		return out.Token
	}

	bearerMe := func(t *testing.T, env *testEnv, token string) int {
		t.Helper()
		req := mustNewRequest(t, http.MethodGet, env.ts.URL+"/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	t.Run("validation_errors", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.register(t, env.client, "pw-val@example.com", "password123", "")

		other := env.newClient()
		env.login(t, other, "pw-val@example.com", "password123")
		tok := createAPIToken(t, env, env.client, "val-tok")

		for _, tc := range []struct {
			name    string
			newPW   string
			confirm string
			wantErr string
		}{
			{"short_ascii", "short123", "short123", "新密码长度需在 10 到 200 个字符之间。"},
			{"short_multibyte", "密码密码密码密码密", "密码密码密码密码密", "新密码长度需在 10 到 200 个字符之间。"},
			{"oversized", strings.Repeat("a", 201), strings.Repeat("a", 201), "新密码长度需在 10 到 200 个字符之间。"},
			{"mismatch", "valid-password-1", "valid-password-2", "两次输入的新密码不一致。"},
		} {
			resp, err := env.client.PostForm(env.ts.URL+"/settings/password", url.Values{
				"csrf":    {env.csrf(t, env.client)},
				"current": {"password123"},
				"new":     {tc.newPW},
				"confirm": {tc.confirm},
			})
			if err != nil {
				t.Fatal(err)
			}
			body := readBody(t, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, tc.wantErr) {
				t.Fatalf("%s: status=%d want=200 err=%q body=%s", tc.name, resp.StatusCode, tc.wantErr, truncate(body, 300))
			}
		}

		// Failed validations must not revoke active sessions, tokens, or password.
		meOther, err := other.Get(env.ts.URL + "/api/v1/me")
		if err != nil {
			t.Fatal(err)
		}
		meOther.Body.Close()
		if meOther.StatusCode != http.StatusOK {
			t.Fatalf("other session /api/v1/me = %d, want 200", meOther.StatusCode)
		}
		if code := bearerMe(t, env, tok); code != http.StatusOK {
			t.Fatalf("bearer /api/v1/me = %d, want 200", code)
		}
		env.login(t, env.newClient(), "pw-val@example.com", "password123")
	})

	t.Run("revokes_other_sessions_and_all_tokens_keeps_current_session", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.register(t, env.client, "pw-revoke@example.com", "password123", "")
		user, err := env.store.UserByEmail(context.Background(), "pw-revoke@example.com")
		if err != nil {
			t.Fatal(err)
		}

		other := env.newClient()
		env.login(t, other, "pw-revoke@example.com", "password123")
		if resp, err := other.Get(env.ts.URL + "/api/v1/me"); err != nil {
			t.Fatal(err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("other /api/v1/me before change = %d", resp.StatusCode)
			}
		}
		if resp, err := other.Get(env.ts.URL + "/settings"); err != nil {
			t.Fatal(err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("other /settings before change = %d", resp.StatusCode)
			}
		}

		tok1 := createAPIToken(t, env, env.client, "tok-1")
		tok2 := createAPIToken(t, env, env.client, "tok-2")
		if code := bearerMe(t, env, tok1); code != http.StatusOK {
			t.Fatalf("tok1 before change = %d", code)
		}
		if code := bearerMe(t, env, tok2); code != http.StatusOK {
			t.Fatalf("tok2 before change = %d", code)
		}

		const newPW = "new-strong-password-1"
		pwResp, err := noRedirectClient(env.client).PostForm(env.ts.URL+"/settings/password", url.Values{
			"csrf":    {env.csrf(t, env.client)},
			"current": {"password123"},
			"new":     {newPW},
			"confirm": {newPW},
		})
		if err != nil {
			t.Fatal(err)
		}
		pwResp.Body.Close()
		assertFlashRedirect(t, pwResp, "/settings", "密码已更新，其他设备已退出登录。")

		// Current active web session remains logged in and sees the flash.
		curSettings, err := env.client.Get(env.ts.URL + "/settings")
		if err != nil {
			t.Fatal(err)
		}
		curBody := readBody(t, curSettings.Body)
		curSettings.Body.Close()
		if curSettings.StatusCode != http.StatusOK || curSettings.Request.URL.Path != "/settings" || !strings.Contains(curBody, "密码已更新，其他设备已退出登录。") {
			t.Fatalf("current session /settings status=%d path=%s", curSettings.StatusCode, curSettings.Request.URL.Path)
		}
		curMe, err := env.client.Get(env.ts.URL + "/api/v1/me")
		if err != nil {
			t.Fatal(err)
		}
		curMe.Body.Close()
		if curMe.StatusCode != http.StatusOK {
			t.Fatalf("current session /api/v1/me = %d, want 200", curMe.StatusCode)
		}

		// Other web session is revoked.
		otherMe, err := other.Get(env.ts.URL + "/api/v1/me")
		if err != nil {
			t.Fatal(err)
		}
		otherMe.Body.Close()
		if otherMe.StatusCode != http.StatusUnauthorized {
			t.Fatalf("other session /api/v1/me after change = %d, want 401", otherMe.StatusCode)
		}
		otherSettings, err := noRedirectClient(other).Get(env.ts.URL + "/settings")
		if err != nil {
			t.Fatal(err)
		}
		otherSettings.Body.Close()
		if otherSettings.StatusCode != http.StatusSeeOther || otherSettings.Header.Get("Location") != "/login" {
			t.Fatalf("other session /settings = %d loc=%q, want 303 /login", otherSettings.StatusCode, otherSettings.Header.Get("Location"))
		}

		// All API tokens are revoked.
		for i, tok := range []string{tok1, tok2} {
			if code := bearerMe(t, env, tok); code != http.StatusUnauthorized {
				t.Fatalf("token %d after change = %d, want 401", i+1, code)
			}
		}
		tokens, err := env.store.ListTokens(context.Background(), user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(tokens) != 0 {
			t.Fatalf("remaining tokens = %d, want 0", len(tokens))
		}

		// Old password fails; new password logs in.
		badClient := env.newClient()
		badResp, err := badClient.PostForm(env.ts.URL+"/login", url.Values{
			"csrf":     {env.csrf(t, badClient)},
			"email":    {"pw-revoke@example.com"},
			"password": {"password123"},
		})
		if err != nil {
			t.Fatal(err)
		}
		badBody := readBody(t, badResp.Body)
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusOK || !strings.Contains(badBody, "邮箱或密码不正确。") {
			t.Fatalf("old password login status=%d body=%s", badResp.StatusCode, truncate(badBody, 300))
		}
		env.login(t, env.newClient(), "pw-revoke@example.com", newPW)
	})
}

func TestAdminBucketUpdateAndDeleteInUse(t *testing.T) {
	env := newTestEnv(t, nil)
	ctx := context.Background()
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	admin := &model.User{
		ID: id.New("usr"), Email: "bucket-admin@example.test", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.store.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	adminClient := env.newClient()
	env.login(t, adminClient, admin.Email, "admin-password-123")
	adminCSRF := env.csrf(t, adminClient)
	noRedir := noRedirectClient(adminClient)

	ordinary := env.newClient()
	env.register(t, ordinary, "ordinary-bucket@example.test", "password123", "")

	createBucket := func(name, maxGB, priority string) *model.StorageBucket {
		t.Helper()
		resp, err := noRedir.PostForm(env.ts.URL+"/admin/buckets", url.Values{
			"csrf":              {adminCSRF},
			"name":              {name},
			"region":            {"ap-tokyo-1"},
			"bucket":            {"bucket-" + strings.ToLower(strings.ReplaceAll(name, " ", "-"))},
			"access_key_id":     {"AKIAEXAMPLE"},
			"secret_access_key": {"super-secret"},
			"max_gb":            {maxGB},
			"priority":          {priority},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		assertFlashRedirect(t, resp, "/admin", "存储桶已添加并通过读写检查。")
		list, err := env.store.ListStorageBuckets(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := range list {
			if list[i].Name == name {
				return &list[i]
			}
		}
		t.Fatalf("created bucket %q not found", name)
		return nil
	}

	b1 := createBucket("Bucket One", "1", "10")
	b2 := createBucket("Bucket Two", "1", "20")
	_ = b2

	// Non-admin & CSRF rejections on update/delete.
	for _, path := range []string{"/admin/buckets/" + b1.ID, "/admin/buckets/" + b1.ID + "/delete"} {
		rOrd, err := noRedirectClient(ordinary).PostForm(env.ts.URL+path, url.Values{"csrf": {env.csrf(t, ordinary)}})
		if err != nil {
			t.Fatal(err)
		}
		rOrd.Body.Close()
		if rOrd.StatusCode != http.StatusForbidden {
			t.Fatalf("ordinary POST %s = %d, want 403", path, rOrd.StatusCode)
		}
		rBadCSRF, err := noRedir.PostForm(env.ts.URL+path, url.Values{"csrf": {"wrong"}})
		if err != nil {
			t.Fatal(err)
		}
		rBadCSRF.Body.Close()
		if rBadCSRF.StatusCode != http.StatusForbidden {
			t.Fatalf("bad CSRF POST %s = %d, want 403", path, rBadCSRF.StatusCode)
		}
	}

	// Invalid update inputs.
	for _, tc := range []struct {
		name      string
		targetID  string
		bName     string
		maxGB     string
		priority  string
		wantFlash string
	}{
		{"negative_max_gb", b1.ID, "Bucket One", "-1", "10", "最大容量格式不正确。"},
		{"non_numeric_max_gb", b1.ID, "Bucket One", "bad", "10", "最大容量格式不正确。"},
		{"negative_priority", b1.ID, "Bucket One", "1", "-1", "优先级需在 0 到 1000000 之间。"},
		{"over_max_priority", b1.ID, "Bucket One", "1", "1000001", "优先级需在 0 到 1000000 之间。"},
		{"empty_name", b1.ID, "   ", "1", "10", "名称长度需在 1 到 80 个字符之间"},
		{"long_name", b1.ID, strings.Repeat("桶", 81), "1", "10", "名称长度需在 1 到 80 个字符之间"},
		{"reserved_default_name", b1.ID, bucket.DefaultName, "1", "10", "该名称保留给服务器默认存储桶"},
		{"duplicate_name", b1.ID, "Bucket Two", "1", "10", "名称已存在"},
		{"missing_bucket", "bkt_missing", "Bucket Missing", "1", "10", "存储桶不存在。"},
	} {
		resp, err := noRedir.PostForm(env.ts.URL+"/admin/buckets/"+tc.targetID, url.Values{
			"csrf":     {adminCSRF},
			"name":     {tc.bName},
			"max_gb":   {tc.maxGB},
			"priority": {tc.priority},
			"enabled":  {"1"},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		assertFlashRedirect(t, resp, "/admin", tc.wantFlash)
	}

	// Default bucket update preserves DefaultName while updating capacity/priority/enabled.
	resp, err := noRedir.PostForm(env.ts.URL+"/admin/buckets/"+model.DefaultBucketID, url.Values{
		"csrf":     {adminCSRF},
		"name":     {"Hack Default Name"},
		"max_gb":   {"2"},
		"priority": {"1000"},
		"enabled":  {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "存储桶设置已更新。")
	def, err := env.store.StorageBucketByID(ctx, model.DefaultBucketID)
	if err != nil {
		t.Fatal(err)
	}
	if def.Name != bucket.DefaultName || def.MaxBytes != 2<<30 || def.Priority != 1000 || !def.Enabled {
		t.Fatalf("default bucket invariant broken: %+v", def)
	}

	// Valid update (disable + rename + priority change) then re-enable.
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/"+b1.ID, url.Values{
		"csrf":     {adminCSRF},
		"name":     {"Bucket One Updated"},
		"max_gb":   {"1"},
		"priority": {"5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "存储桶设置已更新。")
	gotB1, err := env.store.StorageBucketByID(ctx, b1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotB1.Name != "Bucket One Updated" || gotB1.Priority != 5 || gotB1.Enabled || gotB1.MaxBytes != 1<<30 {
		t.Fatalf("updated b1 = %+v", gotB1)
	}

	// Re-enable b1 and upload an image into it (highest priority = 5).
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/"+b1.ID, url.Values{
		"csrf":     {adminCSRF},
		"name":     {"Bucket One Updated"},
		"max_gb":   {"1"},
		"priority": {"5"},
		"enabled":  {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "存储桶设置已更新。")

	upResp, up := env.upload(t, adminClient, makePNG(t, 4, 4, false), "inuse.png", adminCSRF, "")
	if upResp.StatusCode != http.StatusCreated || up.BucketID != b1.ID {
		t.Fatalf("upload status=%d bucket=%q want 201/%q", upResp.StatusCode, up.BucketID, b1.ID)
	}

	// Shrinking capacity below UsedBytes is rejected.
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/"+b1.ID, url.Values{
		"csrf":     {adminCSRF},
		"name":     {"Bucket One Updated"},
		"max_gb":   {"0.000000001"},
		"priority": {"5"},
		"enabled":  {"1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "最大容量不能小于当前已用容量")

	// Deleting b1 while it holds an active image returns ErrInUse flash and retains bucket.
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/"+b1.ID+"/delete", url.Values{"csrf": {adminCSRF}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "该存储桶仍有图片、待重试的删除任务或正在进行的上传，不能删除。")
	if _, err := env.store.StorageBucketByID(ctx, b1.ID); err != nil {
		t.Fatalf("in-use bucket with active image was removed: %v", err)
	}

	// Delete the image, then add a pending_deletes row; delete must STILL return ErrInUse.
	delImgReq := mustNewRequest(t, http.MethodDelete, env.ts.URL+"/api/v1/images/"+up.ID, nil)
	delImgReq.Header.Set("X-CSRF-Token", adminCSRF)
	delImgResp, err := adminClient.Do(delImgReq)
	if err != nil {
		t.Fatal(err)
	}
	delImgResp.Body.Close()
	if delImgResp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete image status = %d", delImgResp.StatusCode)
	}
	if err := env.store.AddPendingDelete(ctx, "i/2026/11/retry.png", b1.ID); err != nil {
		t.Fatal(err)
	}
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/"+b1.ID+"/delete", url.Values{"csrf": {adminCSRF}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "该存储桶仍有图片、待重试的删除任务或正在进行的上传，不能删除。")
	if _, err := env.store.StorageBucketByID(ctx, b1.ID); err != nil {
		t.Fatalf("in-use bucket with pending delete was removed: %v", err)
	}

	// Remove pending delete; now delete succeeds.
	if err := env.store.RemovePendingDelete(ctx, "i/2026/11/retry.png", b1.ID); err != nil {
		t.Fatal(err)
	}
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/"+b1.ID+"/delete", url.Values{"csrf": {adminCSRF}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "存储桶已删除。")
	if _, err := env.store.StorageBucketByID(ctx, b1.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted bucket still present: %v", err)
	}

	// Default and missing bucket delete flashes.
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/"+model.DefaultBucketID+"/delete", url.Values{"csrf": {adminCSRF}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "服务器默认存储桶不能删除。")

	resp, err = noRedir.PostForm(env.ts.URL+"/admin/buckets/bkt_missing/delete", url.Values{"csrf": {adminCSRF}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "存储桶不存在。")
}
