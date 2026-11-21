package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"fujipic/internal/auth"
	"fujipic/internal/config"
	"fujipic/internal/id"
	"fujipic/internal/imagefile"
	"fujipic/internal/model"
)

func seedSessionUser(t *testing.T, env *testEnv, email, role string) (*model.User, *http.Client, string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()
	user := &model.User{
		ID:           id.New("usr"),
		Email:        email,
		PasswordHash: "$argon2id$v=19$m=65536,t=1,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		Role:         role,
		Status:       "active",
		QuotaBytes:   100 << 20,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := env.store.CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	rawSess := "sess_" + id.New("raw")
	if err := env.store.CreateSession(ctx, &model.Session{
		ID:        id.New("ses"),
		UserID:    user.ID,
		TokenHash: id.Hash(rawSess),
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
		CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	client := env.newClient()
	u, err := url.Parse(env.ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	client.Jar.SetCookies(u, []*http.Cookie{{Name: "fujipic_session", Value: rawSess, Path: "/"}})
	csrf := env.csrf(t, client)
	return user, client, csrf
}

func seedBearerToken(t *testing.T, env *testEnv, userID, scopes string) string {
	t.Helper()
	raw, hash, prefix := auth.NewToken()
	if err := env.store.CreateToken(context.Background(), &model.APIToken{
		ID:          id.New("tok"),
		UserID:      userID,
		Name:        "edge-token",
		TokenHash:   hash,
		TokenPrefix: prefix,
		Scopes:      scopes,
		CreatedAt:   time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRawBinaryAPIUpload(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, func(c *config.Config) {
		c.MaxUploadBytes = 2048
	})
	env.uploads.Inspector = testInspector{}
	user, client, csrf := seedSessionUser(t, env, "rawbin@example.test", "user")
	bearer := seedBearerToken(t, env, user.ID, "upload,read")

	// 1. Raw PNG without X-Filename defaults display name to "image".
	pngBytes := makePNG(t, 4, 4, false)
	req := mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", bytes.NewReader(pngBytes))
	req.Header.Set("Content-Type", "image/png")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("raw PNG upload status=%d body=%s", resp.StatusCode, raw)
	}
	var up1 struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		MIME string `json:"mime"`
	}
	if err := json.Unmarshal([]byte(raw), &up1); err != nil {
		t.Fatal(err)
	}
	if up1.ID == "" || up1.Name != "image" || up1.MIME != "image/png" {
		t.Fatalf("unexpected raw PNG response: %+v", up1)
	}

	// 2. Cookie + X-CSRF-Token raw binary with X-Filename routes extended format.
	req = mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", strings.NewReader("raw-bmp-payload"))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Filename", "raw.bmp")
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw = readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("raw BMP upload status=%d body=%s", resp.StatusCode, raw)
	}
	var up2 struct {
		Name string `json:"name"`
		MIME string `json:"mime"`
	}
	if err := json.Unmarshal([]byte(raw), &up2); err != nil {
		t.Fatal(err)
	}
	if up2.Name != "raw.bmp" || up2.MIME != "image/bmp" {
		t.Fatalf("unexpected raw BMP response: %+v", up2)
	}

	// 3. Empty raw body returns 415 unsupported_media_type.
	req = mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", nil)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw = readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType || !strings.Contains(raw, `"unsupported_media_type"`) {
		t.Fatalf("empty raw body status=%d body=%s", resp.StatusCode, raw)
	}

	// 4. Oversized raw body (> MaxUploadBytes) returns 413 file_too_large.
	req = mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", bytes.NewReader(bytes.Repeat([]byte("a"), 3000)))
	req.Header.Set("Content-Type", "image/png")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw = readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(raw, `"file_too_large"`) {
		t.Fatalf("oversized raw body status=%d body=%s", resp.StatusCode, raw)
	}
}

func TestWebUploadMultipartBoundaryErrors(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, func(c *config.Config) {
		c.MaxUploadBytes = 500
	})
	_, client, csrf := seedSessionUser(t, env, "weberr@example.test", "user")
	noRedir := noRedirectClient(client)

	// 1. Missing "file" field -> flash redirect to /dashboard.
	var noFileBuf bytes.Buffer
	mw := multipart.NewWriter(&noFileBuf)
	if err := mw.WriteField("csrf", csrf); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := mustNewRequest(t, http.MethodPost, env.ts.URL+"/upload", &noFileBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := noRedir.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/dashboard", "上传失败：没有找到文件字段。")

	// 2. File larger than MaxUploadBytes (but within maxRequestBytes) -> size limit flash.
	bigPNG := makePNG(t, 64, 64, true)
	if len(bigPNG) <= 500 || int64(len(bigPNG)) >= 500+(1<<20) {
		t.Fatalf("unexpected PNG size: %d", len(bigPNG))
	}
	var overLimitBuf bytes.Buffer
	mw = multipart.NewWriter(&overLimitBuf)
	if err := mw.WriteField("csrf", csrf); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("file", "big.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bigPNG); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req = mustNewRequest(t, http.MethodPost, env.ts.URL+"/upload", &overLimitBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err = noRedir.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/dashboard", "上传失败：图片超过大小限制。")

	// 3. Body exceeding maxRequestBytes (MaxUploadBytes + 1 MiB) -> ParseMultipartForm MaxBytesError flash.
	var hugeBuf bytes.Buffer
	mw = multipart.NewWriter(&hugeBuf)
	if err := mw.WriteField("csrf", csrf); err != nil {
		t.Fatal(err)
	}
	part, err = mw.CreateFormFile("file", "huge.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("x"), (1<<20)+2048)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req = mustNewRequest(t, http.MethodPost, env.ts.URL+"/upload", &hugeBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err = noRedir.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/dashboard", "上传失败：图片超过大小限制。")

	// 4. Malformed multipart body with X-CSRF-Token header -> malformed body flash.
	req = mustNewRequest(t, http.MethodPost, env.ts.URL+"/upload", strings.NewReader("--bad-boundary\r\nnot-valid-multipart"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=abc")
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err = noRedir.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/dashboard", "上传失败：请求体过大或格式不正确。")
}

type blockingInspector struct {
	entered chan<- struct{}
	release <-chan struct{}
}

func (b blockingInspector) Inspect(ctx context.Context, _, format string, _ int64, _ int) (imagefile.Metadata, error) {
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return imagefile.Metadata{Format: format, Width: 10, Height: 10}, nil
	case <-ctx.Done():
		return imagefile.Metadata{}, ctx.Err()
	}
}

func TestLiveHTTPConcurrencySaturation(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, nil)
	entered := make(chan struct{}, 16)
	release := make(chan struct{})
	var closeOnce sync.Once
	releaseAll := func() {
		closeOnce.Do(func() { close(release) })
	}
	t.Cleanup(releaseAll)
	env.uploads.Inspector = blockingInspector{entered: entered, release: release}

	u1, u1Client, u1CSRF := seedSessionUser(t, env, "slot1@example.test", "user")
	u1Tok := seedBearerToken(t, env, u1.ID, "upload,read")
	u2, _, _ := seedSessionUser(t, env, "slot2@example.test", "user")
	u2Tok := seedBearerToken(t, env, u2.ID, "upload,read")
	u3, _, _ := seedSessionUser(t, env, "slot3@example.test", "user")
	u3Tok := seedBearerToken(t, env, u3.ID, "upload,read")
	u4, _, _ := seedSessionUser(t, env, "slot4@example.test", "user")
	u4Tok := seedBearerToken(t, env, u4.ID, "upload,read")
	u5, u5Client, u5CSRF := seedSessionUser(t, env, "slot5@example.test", "user")
	u5Tok := seedBearerToken(t, env, u5.ID, "upload,read")

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	startSlot := func(token, payload string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/upload", strings.NewReader(payload))
			if err != nil {
				errs <- err
				return
			}
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("X-Filename", "hold.bmp")
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				errs <- fmt.Errorf("held upload status=%d body=%s", resp.StatusCode, body)
			}
		}()
	}

	// 1. Saturate per-user limit (2) for u1.
	startSlot(u1Tok, "u1-slot-1")
	startSlot(u1Tok, "u1-slot-2")
	<-entered
	<-entered

	// 3rd API upload for u1 -> 429 + Retry-After: 5 JSON rate_limited.
	req := mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", strings.NewReader("u1-overflow"))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Filename", "over.bmp")
	req.Header.Set("Authorization", "Bearer "+u1Tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "5" || !strings.Contains(body, `"rate_limited"`) {
		t.Fatalf("u1 3rd API upload status=%d retry=%q body=%s", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}

	// Web upload for u1 -> 429 + Retry-After: 5 text/plain (not JSON).
	webReq := mustNewRequest(t, http.MethodPost, env.ts.URL+"/upload", strings.NewReader("ignored"))
	webReq.Header.Set("X-CSRF-Token", u1CSRF)
	webResp, err := u1Client.Do(webReq)
	if err != nil {
		t.Fatal(err)
	}
	webBody := readBody(t, webResp.Body)
	webResp.Body.Close()
	if webResp.StatusCode != http.StatusTooManyRequests || webResp.Header.Get("Retry-After") != "5" || !strings.HasPrefix(webResp.Header.Get("Content-Type"), "text/plain") || json.Valid([]byte(webBody)) {
		t.Fatalf("u1 web upload saturation status=%d retry=%q ct=%q body=%s", webResp.StatusCode, webResp.Header.Get("Retry-After"), webResp.Header.Get("Content-Type"), webBody)
	}

	// User u2 can still upload a classic PNG (bypasses Inspector) -> 201.
	pngReq := mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", bytes.NewReader(makePNG(t, 2, 2, false)))
	pngReq.Header.Set("Content-Type", "image/png")
	pngReq.Header.Set("Authorization", "Bearer "+u2Tok)
	pngResp, err := http.DefaultClient.Do(pngReq)
	if err != nil {
		t.Fatal(err)
	}
	pngResp.Body.Close()
	if pngResp.StatusCode != http.StatusCreated {
		t.Fatalf("u2 upload while u1 saturated = %d, want 201", pngResp.StatusCode)
	}

	// 2. Saturate remaining 6 global slots across u2, u3, u4 (total = 8).
	startSlot(u2Tok, "u2-slot-1")
	startSlot(u2Tok, "u2-slot-2")
	startSlot(u3Tok, "u3-slot-1")
	startSlot(u3Tok, "u3-slot-2")
	startSlot(u4Tok, "u4-slot-1")
	startSlot(u4Tok, "u4-slot-2")
	for range 6 {
		<-entered
	}

	// User u5 hits global slot cap -> 503 + Retry-After: 5 JSON upload_busy.
	busyAPIReq := mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", strings.NewReader("u5-busy"))
	busyAPIReq.Header.Set("Content-Type", "application/octet-stream")
	busyAPIReq.Header.Set("X-Filename", "busy.bmp")
	busyAPIReq.Header.Set("Authorization", "Bearer "+u5Tok)
	busyAPIResp, err := http.DefaultClient.Do(busyAPIReq)
	if err != nil {
		t.Fatal(err)
	}
	busyAPIBody := readBody(t, busyAPIResp.Body)
	busyAPIResp.Body.Close()
	if busyAPIResp.StatusCode != http.StatusServiceUnavailable || busyAPIResp.Header.Get("Retry-After") != "5" || !strings.Contains(busyAPIBody, `"upload_busy"`) {
		t.Fatalf("global busy API upload status=%d retry=%q body=%s", busyAPIResp.StatusCode, busyAPIResp.Header.Get("Retry-After"), busyAPIBody)
	}

	// Web upload for u5 -> 503 + Retry-After: 5 text/plain (not JSON).
	busyWebReq := mustNewRequest(t, http.MethodPost, env.ts.URL+"/upload", strings.NewReader("ignored"))
	busyWebReq.Header.Set("X-CSRF-Token", u5CSRF)
	busyWebResp, err := u5Client.Do(busyWebReq)
	if err != nil {
		t.Fatal(err)
	}
	busyWebBody := readBody(t, busyWebResp.Body)
	busyWebResp.Body.Close()
	if busyWebResp.StatusCode != http.StatusServiceUnavailable || busyWebResp.Header.Get("Retry-After") != "5" || !strings.HasPrefix(busyWebResp.Header.Get("Content-Type"), "text/plain") || json.Valid([]byte(busyWebBody)) {
		t.Fatalf("global busy web upload status=%d retry=%q ct=%q body=%s", busyWebResp.StatusCode, busyWebResp.Header.Get("Retry-After"), busyWebResp.Header.Get("Content-Type"), busyWebBody)
	}

	// Release all held slots and verify recovery.
	releaseAll()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	afterReq := mustNewRequest(t, http.MethodPost, env.ts.URL+"/api/v1/upload", strings.NewReader("u1-after-release"))
	afterReq.Header.Set("Content-Type", "application/octet-stream")
	afterReq.Header.Set("X-Filename", "ok.bmp")
	afterReq.Header.Set("Authorization", "Bearer "+u1Tok)
	afterResp, err := http.DefaultClient.Do(afterReq)
	if err != nil {
		t.Fatal(err)
	}
	afterResp.Body.Close()
	if afterResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload after slot release = %d, want 201", afterResp.StatusCode)
	}
}

func TestRootRedirectAndAPI404JSON(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, nil)
	user, client, _ := seedSessionUser(t, env, "root@example.test", "user")
	bearer := seedBearerToken(t, env, user.ID, "read")

	// Anonymous GET / -> 303 /login
	anon := noRedirectClient(env.newClient())
	resp, err := anon.Get(env.ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("anon GET / = %d loc=%q, want 303 /login", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Bearer-only GET / -> 303 /login
	req := mustNewRequest(t, http.MethodGet, env.ts.URL+"/", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err = noRedirectClient(http.DefaultClient).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("bearer GET / = %d loc=%q, want 303 /login", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Logged-in web session GET / -> 303 /dashboard
	resp, err = noRedirectClient(client).Get(env.ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/dashboard" {
		t.Fatalf("web GET / = %d loc=%q, want 303 /dashboard", resp.StatusCode, resp.Header.Get("Location"))
	}

	// /api/ catch-all 404 JSON
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/does-not-exist"},
		{http.MethodPost, "/api/unknown"},
	} {
		req := mustNewRequest(t, tc.method, env.ts.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw := readBody(t, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound ||
			!strings.Contains(resp.Header.Get("Content-Type"), "application/json") ||
			resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s status=%d headers=%v", tc.method, tc.path, resp.StatusCode, resp.Header)
		}
		var errBody struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw), &errBody); err != nil || errBody.Error.Code != "not_found" {
			t.Fatalf("%s %s body=%s err=%v", tc.method, tc.path, raw, err)
		}
	}
}

func TestAdminImagesSearchSelectionBoundsAndReturnTo(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, nil)
	_, client, csrf := seedSessionUser(t, env, "imgadmin@example.test", "admin")
	ctx := context.Background()

	// Seed 25 users so user_search filters beyond the default 20-user cap.
	var needleUser, otherUser *model.User
	baseTS := int64(1_700_000_000)
	for i := 0; i < 25; i++ {
		email := fmt.Sprintf("bulkuser-%02d@example.test", i)
		if i == 0 {
			email = "needle-target@example.test"
		} else if i == 1 {
			email = "outside-selected@example.test"
		}
		u := &model.User{
			ID:           fmt.Sprintf("usr_search_%02d", i),
			Email:        email,
			PasswordHash: "x",
			Role:         "user",
			Status:       "active",
			QuotaBytes:   1 << 20,
			CreatedAt:    baseTS + int64(i),
			UpdatedAt:    baseTS + int64(i),
		}
		if err := env.store.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			needleUser = u
		} else if i == 1 {
			otherUser = u
		}
	}

	// 1. user_search filters checkboxes, echoes input, and preserves outside selected user.
	resp, err := client.Get(env.ts.URL + "/admin/images?user_search=NEEDLE&user=" + otherUser.ID)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("user_search GET = %d, want 200", resp.StatusCode)
	}
	for _, want := range []string{
		needleUser.Email,
		otherUser.Email,
		`value="NEEDLE"`,
		`value="` + otherUser.ID + `" checked`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("user_search page missing %q", want)
		}
	}
	if strings.Contains(body, "bulkuser-24@example.test") {
		t.Fatal("unmatched user appeared in filtered user_search list")
	}

	// 2. user_search > 254 bytes -> 400.
	resp, err = client.Get(env.ts.URL + "/admin/images?user_search=" + strings.Repeat("a", 255))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized user_search status = %d, want 400", resp.StatusCode)
	}

	// 3. >1000 user or bucket selections -> 400.
	qUsers := url.Values{}
	for range 1001 {
		qUsers.Add("user", needleUser.ID)
	}
	resp, err = client.Get(env.ts.URL + "/admin/images?" + qUsers.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("1001 user filters = %d, want 400", resp.StatusCode)
	}

	qBuckets := url.Values{}
	for range 1001 {
		qBuckets.Add("bucket", model.DefaultBucketID)
	}
	resp, err = client.Get(env.ts.URL + "/admin/images?" + qBuckets.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("1001 bucket filters = %d, want 400", resp.StatusCode)
	}

	// 4. POST /admin/images/delete with >1000 image= values (mode=selected) -> 400.
	delSelected := url.Values{"csrf": {csrf}, "mode": {"selected"}}
	for i := range 1001 {
		delSelected.Add("image", fmt.Sprintf("img_%04d", i))
	}
	resp, err = client.PostForm(env.ts.URL+"/admin/images/delete", delSelected)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("1001 selected images = %d, want 400", resp.StatusCode)
	}

	// 5. POST /admin/images/delete (mode=all) when >1000 images match -> 400.
	tx, err := env.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO images (id, user_id, bucket_id, object_key, original_name, mime, size_bytes, width, height, sha256, visibility, created_at) VALUES (?, ?, ?, ?, ?, 'image/png', 1, 1, 1, ?, 'public', ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1001 {
		imgID := fmt.Sprintf("img_bulk_%04d", i)
		if _, err := stmt.Exec(imgID, needleUser.ID, model.DefaultBucketID, fmt.Sprintf("i/2026/11/%026d.png", i), fmt.Sprintf("b%04d.png", i), fmt.Sprintf("sha_%04d", i), baseTS+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	resp, err = client.Get(env.ts.URL + "/admin/images?user=" + needleUser.ID)
	if err != nil {
		t.Fatal(err)
	}
	needleBody := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(needleBody, "筛选结果超过 1000 张") {
		t.Fatalf("GET filtered needle images = %d", resp.StatusCode)
	}

	resp, err = client.PostForm(env.ts.URL+"/admin/images/delete", url.Values{
		"csrf":        {csrf},
		"mode":        {"all"},
		"user":        {needleUser.ID},
		"fingerprint": {"prior-fingerprint"},
	})
	if err != nil {
		t.Fatal(err)
	}
	overMaxBody := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(overMaxBody, "筛选结果超过 1000 张") {
		t.Fatalf("mode=all >1000 status=%d body=%s", resp.StatusCode, overMaxBody)
	}

	// 6. return_to preservation and open-redirect rejection on POST /admin/images/{id}/delete.
	noRedir := noRedirectClient(client)
	validReturn := "/admin/images?page=2&user=" + needleUser.ID
	resp, err = noRedir.PostForm(env.ts.URL+"/admin/images/img_bulk_0000/delete", url.Values{
		"csrf":      {csrf},
		"return_to": {validReturn},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, validReturn, "图片已删除，CDN 缓存清除已排队。")

	for i, badReturn := range []string{
		"https://evil.test/admin/images",
		"//evil.test/admin/images",
		"/\\evil.test",
		"/admin",
	} {
		imgID := fmt.Sprintf("img_bulk_%04d", i+1)
		resp, err = noRedir.PostForm(env.ts.URL+"/admin/images/"+imgID+"/delete", url.Values{
			"csrf":      {csrf},
			"return_to": {badReturn},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		assertFlashRedirect(t, resp, "/admin/images", "图片已删除，CDN 缓存清除已排队。")
	}
}
