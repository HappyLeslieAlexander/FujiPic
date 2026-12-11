package server_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"fujipic/internal/auth"
	"fujipic/internal/config"
	"fujipic/internal/id"
	"fujipic/internal/model"
	"fujipic/internal/store"
	"fujipic/internal/upload"
)

func adminSession(t *testing.T, env *testEnv) (*model.User, *http.Client) {
	t.Helper()
	hash, err := auth.HashPassword("admin-password-123")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	user := &model.User{ID: id.New("usr"), Email: "admin@example.test", PasswordHash: hash,
		Role: "admin", Status: "active", QuotaBytes: 10 << 20, CreatedAt: now, UpdatedAt: now}
	if err := env.store.CreateUser(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	client := env.newClient()
	env.login(t, client, user.Email, "admin-password-123")
	return user, client
}

func TestAdminCreatesOrdinaryUser(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.AllowOpenRegistration = false })
	admin, client := adminSession(t, env)
	csrf := env.csrf(t, client)
	form := url.Values{"csrf": {csrf}, "email": {"NewUser@Example.Test"}, "password": {"new-user-password-123"}, "role": {"admin"}}
	resp, err := client.PostForm(env.ts.URL+"/admin/users", form)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Request.URL.Path != "/admin" || !strings.Contains(body, "普通用户已创建") || strings.Contains(body, form.Get("password")) {
		t.Fatal("admin user creation failed or exposed password")
	}
	user, err := env.store.UserByEmail(context.Background(), "newuser@example.test")
	if err != nil {
		t.Fatal(err)
	}
	if user.Role != "user" || user.Status != "active" || user.QuotaBytes != env.cfg.DefaultQuotaBytes {
		t.Fatal("created user did not receive ordinary-user defaults")
	}
	if ok, err := auth.VerifyPassword(form.Get("password"), user.PasswordHash); err != nil || !ok {
		t.Fatal("created password did not verify")
	}
	ordinary := env.newClient()
	env.login(t, ordinary, user.Email, form.Get("password"))
	// Creation must not replace the admin's session with the new account.
	resp, err = client.Get(env.ts.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("admin lost their session")
	}
	noRedir := noRedirectClient(client)
	for _, tc := range []struct {
		email, password, csrf, wantFlash string
		wantStatus                       int
	}{
		{"newuser@example.test", "replacement-password", csrf, "该邮箱已注册。", http.StatusSeeOther},
		{"invalid", "long-enough-password", csrf, "请输入有效的邮箱地址。", http.StatusSeeOther},
		{"invalid-pass@example.test", "short", csrf, "密码长度需在 10 到 200 个字符之间。", http.StatusSeeOther},
		{"csrf@example.test", "long-enough-password", "wrong", "", http.StatusForbidden},
	} {
		resp, err := noRedir.PostForm(env.ts.URL+"/admin/users", url.Values{
			"csrf": {tc.csrf}, "email": {tc.email}, "password": {tc.password},
		})
		if err != nil {
			t.Fatal(err)
		}
		errBody := readBody(t, resp.Body)
		resp.Body.Close()
		if tc.wantStatus == http.StatusForbidden {
			if resp.StatusCode != http.StatusForbidden || !strings.Contains(errBody, "CSRF 校验失败") {
				t.Fatalf("bad csrf POST /admin/users = %d %q", resp.StatusCode, errBody)
			}
		} else {
			assertFlashRedirect(t, resp, "/admin", tc.wantFlash)
		}
	}
	count, err := env.store.CountUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("invalid create changed user count to %d", count)
	}
	logs, err := env.store.ListAudit(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, log := range logs {
		if log.Action == "admin.user_create" && log.ActorID != nil && *log.ActorID == admin.ID && log.Target == user.ID {
			found = true
		}
		if strings.Contains(log.Meta, form.Get("password")) {
			t.Fatal("audit exposed password")
		}
	}
	if !found {
		t.Fatal("missing user creation audit")
	}
	for _, path := range []string{"/admin/users", "/admin/images/not-found/delete"} {
		resp, err := ordinary.PostForm(env.ts.URL+path, url.Values{"csrf": {env.csrf(t, ordinary)}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Fatalf("ordinary user POST %s = %d", path, resp.StatusCode)
		}
	}
}

func TestAdminViewsAndDeletesUserImages(t *testing.T) {
	env := newTestEnv(t, nil)
	admin, client := adminSession(t, env)
	ownerClient := env.newClient()
	env.register(t, ownerClient, "owner@example.test", "owner-password-123", "")
	ctx := context.Background()
	owner, err := env.store.UserByEmail(ctx, "owner@example.test")
	if err != nil {
		t.Fatal(err)
	}
	resp, img := env.upload(t, ownerClient, makePNG(t, 2, 2, false), "owner-image.png", env.csrf(t, ownerClient), "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d", resp.StatusCode)
	}
	resp, err = client.Get(env.ts.URL + "/admin/images")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(body, "owner@example.test") || !strings.Contains(body, img.ID) || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("admin gallery missing user image, owner, or private cache policy")
	}
	// Existing owner-only API permissions must not broaden even for admins.
	if _, err := env.store.ImageByID(ctx, admin.ID, img.ID); err != store.ErrNotFound {
		t.Fatal("owner-only lookup exposed another user's image")
	}
	if err := env.uploads.DeleteAsAdmin(ctx, owner.ID, img.ID, "127.0.0.1"); err != upload.ErrAdminRequired {
		t.Fatal("non-admin service call deleted another user's image")
	}
	path := env.ts.URL + "/admin/images/" + img.ID + "/delete"
	for _, tc := range []struct {
		client *http.Client
		csrf   string
	}{
		{ownerClient, env.csrf(t, ownerClient)}, {client, "wrong"},
	} {
		resp, err := tc.client.PostForm(path, url.Values{"csrf": {tc.csrf}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Fatalf("unauthorized admin delete = %d", resp.StatusCode)
		}
	}
	csrf := env.csrf(t, client)
	for i := 0; i < 2; i++ {
		resp, err := client.PostForm(path, url.Values{"csrf": {csrf}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("admin delete = %d", resp.StatusCode)
		}
	}
	owner, err = env.store.UserByID(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if owner.UsedBytes != 0 || env.objects.Len() != 0 {
		t.Fatal("admin delete failed to release owner quota or remove object")
	}
	var purges int
	if err := env.db.QueryRow(`SELECT COUNT(*) FROM cdn_purges WHERE url = ?`, img.URL).Scan(&purges); err != nil || purges != 1 {
		t.Fatal("admin delete did not transactionally queue exactly one CDN purge")
	}
	logs, err := env.store.ListAudit(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, log := range logs {
		if log.Action == "admin.image_delete" && log.ActorID != nil && *log.ActorID == admin.ID && log.Target == img.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("admin deletion attributed to wrong actor")
	}
	resp, err = ownerClient.Get(env.ts.URL + "/admin/images")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatal("ordinary user can view admin gallery")
	}
	// Offset pagination must expose older uploads too, not only the latest 60.
	for i := 0; i < 61; i++ {
		image := &model.Image{ID: fmt.Sprintf("img_page_%03d", i), UserID: owner.ID,
			ObjectKey: fmt.Sprintf("i/page-%d.png", i), OriginalName: fmt.Sprintf("page-%d.png", i),
			MIME: "image/png", SizeBytes: 1, Width: 1, Height: 1, SHA256: fmt.Sprint(i), Visibility: "public", CreatedAt: 1}
		if err := env.store.InsertImage(ctx, image); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, present, absent string }{
		{"/admin/images", "img_page_060", "img_page_000"},
		{"/admin/images?page=2", "img_page_000", "img_page_060"},
	} {
		resp, err := client.Get(env.ts.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, tc.present) || strings.Contains(body, tc.absent) {
			t.Fatalf("admin gallery pagination %s status=%d", tc.path, resp.StatusCode)
		}
	}
}
