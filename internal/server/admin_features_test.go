package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"fujipic/internal/config"
	"fujipic/internal/model"
	"fujipic/internal/store"
)

func TestAdminInviteDelete(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.AllowOpenRegistration = false })
	admin, client := adminSession(t, env)
	ctx := context.Background()
	const code = "delete-invite"
	if err := env.store.CreateInvite(ctx, &model.Invite{Code: code, MaxUses: 3}); err != nil {
		t.Fatal(err)
	}
	ordinary := env.newClient()
	env.register(t, ordinary, "invited@example.test", "password123", code)
	csrf := env.csrf(t, client)
	path := "/admin/invites/" + code + "/delete"
	resp, err := client.Get(env.ts.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `action="`+path+`"`) || !strings.Contains(string(body), `data-confirm="确定删除这个邀请码？`) {
		t.Fatal("invite deletion form or confirmation missing")
	}
	anonymous := env.newClient()
	for _, tc := range []struct {
		name   string
		client *http.Client
		csrf   string
		status int
	}{
		{"anonymous", anonymous, env.csrf(t, anonymous), http.StatusSeeOther},
		{"ordinary", ordinary, env.csrf(t, ordinary), http.StatusForbidden},
		{"missing-csrf", client, "", http.StatusForbidden},
		{"invalid-csrf", client, "wrong", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := *tc.client
			c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			r, err := c.PostForm(env.ts.URL+path, url.Values{"csrf": {tc.csrf}})
			if err != nil {
				t.Fatal(err)
			}
			r.Body.Close()
			if r.StatusCode != tc.status {
				t.Fatalf("status=%d want=%d", r.StatusCode, tc.status)
			}
			if err := env.store.ValidateInvite(ctx, code); err != nil {
				t.Fatalf("unauthorized request changed invitation: %v", err)
			}
		})
	}
	resp, err = client.Get(env.ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET %s status=%d, want 405", path, resp.StatusCode)
	}
	if err := env.store.ValidateInvite(ctx, code); err != nil {
		t.Fatalf("GET request changed invitation: %v", err)
	}
	// Successful deletion and a repeated request both return useful feedback.
	for _, message := range []string{"邀请码已删除，已注册用户不受影响。", "邀请码不存在或已删除。"} {
		resp, err = client.PostForm(env.ts.URL+path, url.Values{"csrf": {csrf}})
		if err != nil {
			t.Fatal(err)
		}
		body, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/admin" || !strings.Contains(string(body), message) || strings.Contains(string(body), `action="`+path+`"`) {
			t.Fatalf("deletion feedback missing: %s", message)
		}
	}
	logs, err := env.store.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	deletions := 0
	for _, log := range logs {
		if log.Action == "admin.invite_delete" {
			deletions++
			if log.Target != code || log.ActorID == nil || *log.ActorID != admin.ID {
				t.Fatalf("incorrect deletion audit: %+v", log)
			}
		}
	}
	if deletions != 1 {
		t.Fatalf("deletion audits=%d want=1", deletions)
	}
	rejected := env.newClient()
	resp, err = rejected.PostForm(env.ts.URL+"/register", url.Values{
		"csrf": {env.csrf(t, rejected)}, "email": {"rejected@example.test"}, "password": {"password123"}, "invite": {code},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "邀请码无效") {
		t.Fatalf("deleted invitation not rejected by registration: status=%d err=%v", resp.StatusCode, err)
	}
	if _, err := env.store.UserByEmail(ctx, "rejected@example.test"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted invitation created a user: %v", err)
	}
	env.login(t, env.newClient(), "invited@example.test", "password123")
	if count, err := env.store.CountUsers(ctx); err != nil || count != 2 {
		t.Fatalf("unexpected user count=%d err=%v", count, err)
	}
}

func TestMainlandOptimizedCopyOptions(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "primary-only", true: "optimized"}[enabled], func(t *testing.T) {
			env := newTestEnv(t, func(c *config.Config) {
				if enabled {
					c.PublicBaseAliases = []string{"https://cn.example.test", "https://cn2.example.test"}
				}
			})
			_, client := adminSession(t, env)
			_, img := env.upload(t, client, makePNG(t, 2, 2, false), `中文[a]&b.png`, env.csrf(t, client), "")
			alt := `中文\[a\]&amp;b.png`
			for _, page := range []string{"/dashboard", "/admin/images"} {
				resp, err := client.Get(env.ts.URL + page)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("%s: %v status=%d", page, err, resp.StatusCode)
				}
				buttons := regexp.MustCompile(`<button[^>]*data-copy="([^"]*)"[^>]*>([^<]*)</button>`).FindAllStringSubmatch(string(body), -1)
				got := make(map[string][]string)
				for _, button := range buttons {
					got[button[2]] = append(got[button[2]], html.UnescapeString(button[1]))
				}
				want := map[string][]string{"链接": {img.URL}, "Markdown": {"![" + alt + "](" + img.URL + ")"}}
				for _, u := range img.AlternateURLs {
					want["链接"] = append(want["链接"], u)
					want["Markdown"] = append(want["Markdown"], "!["+alt+"]("+u+")")
				}
				if len(got) != len(want) {
					t.Fatalf("%s: unexpected copy options: %v", page, got)
				}
				for label, values := range want {
					if strings.Join(got[label], "\n") != strings.Join(values, "\n") {
						t.Errorf("%s %s: got %q want %q", page, label, got[label], values)
					}
				}
			}
		})
	}
}

func TestAdminInviteLimitsAndAuditClear(t *testing.T) {
	env := newTestEnv(t, nil)
	_, client := adminSession(t, env)
	csrf := env.csrf(t, client)
	noRedir := noRedirectClient(client)
	for _, tc := range []struct {
		raw       string
		unlimited bool
		want      int64
	}{{"", false, 1}, {"3", false, 3}, {"", true, 0}} {
		form := url.Values{"csrf": {csrf}, "max_uses": {tc.raw}}
		if tc.unlimited {
			form.Set("unlimited", "1")
		}
		resp, err := noRedir.PostForm(env.ts.URL+"/admin/invites", form)
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Location") != "" || !strings.Contains(body, "新邀请码") {
			t.Fatalf("create invite status=%d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
		}
		var n int
		if err := env.db.QueryRow(`SELECT count(*) FROM invites WHERE max_uses=?`, tc.want).Scan(&n); err != nil || n != 1 {
			t.Fatalf("invite limit=%d count=%d err=%v", tc.want, n, err)
		}
	}
	for _, raw := range []string{"-1", "0", "1.5", "1000001"} {
		r, err := noRedir.PostForm(env.ts.URL+"/admin/invites", url.Values{"csrf": {csrf}, "max_uses": {raw}})
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		assertFlashRedirect(t, r, "/admin", "使用次数需在 1 到 1000000 之间，或选择无限次。")
	}
	var n int
	if err := env.db.QueryRow(`SELECT count(*) FROM invites`).Scan(&n); err != nil || n != 3 {
		t.Fatal("invalid limits saved")
	}
	ordinary := env.newClient()
	env.register(t, ordinary, "ordinary@example.test", "password123", "")
	for _, tc := range []struct {
		c    *http.Client
		csrf string
	}{{ordinary, env.csrf(t, ordinary)}, {client, "invalid"}} {
		r, err := tc.c.PostForm(env.ts.URL+"/admin/audit/clear", url.Values{"csrf": {tc.csrf}})
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 403 {
			t.Fatal("unauthorized clear allowed")
		}
	}
	logs, err := env.store.ListAudit(context.Background(), 100)
	if err != nil || len(logs) == 0 {
		t.Fatal("unauthorized request cleared audit")
	}
	resp, err := noRedir.PostForm(env.ts.URL+"/admin/audit/clear", url.Values{"csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	assertFlashRedirect(t, resp, "/admin", "审计日志已清空。")
	logs, err = env.store.ListAudit(context.Background(), 100)
	if err != nil || len(logs) != 1 || logs[0].Action != "admin.audit_clear" || logs[0].ActorID == nil {
		t.Fatal("clear failed")
	}
	if count, err := env.store.CountUsers(context.Background()); err != nil || count != 2 {
		t.Fatal("clear altered users")
	}
	if err := env.store.AddAudit(context.Background(), &model.AuditLog{ID: "after-clear", Action: "test"}); err != nil {
		t.Fatal(err)
	}
	logs, err = env.store.ListAudit(context.Background(), 100)
	if err != nil || len(logs) != 2 {
		t.Fatal("audit cannot resume")
	}
}

func TestImageAliasLinksReadsAndPurge(t *testing.T) {
	const alias = "https://alt.example.test"
	env := newTestEnv(t, func(c *config.Config) { c.PublicBaseAliases = []string{alias} })
	env.register(t, env.client, "alias@example.test", "password123", "")
	resp, img := env.upload(t, env.client, makePNG(t, 2, 2, false), "alias.png", env.csrf(t, env.client), "")
	if resp.StatusCode != 201 {
		t.Fatal("upload failed")
	}
	path := strings.TrimPrefix(img.URL, env.ts.URL)
	if len(img.AlternateURLs) != 1 || img.AlternateURLs[0] != alias+path {
		t.Fatal("upload omitted alternate URL")
	}
	for _, endpoint := range []string{"/api/v1/images/" + img.ID, "/api/v1/images"} {
		r, err := env.client.Get(env.ts.URL + endpoint)
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK || !strings.Contains(body, alias+path) {
			t.Fatalf("API omitted alternate URL: %s status=%d", endpoint, r.StatusCode)
		}
	}
	r, err := env.client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusOK || !strings.Contains(body, `data-copy="`+alias+path+`"`) {
		t.Fatalf("gallery lacks alternate URL: status=%d", r.StatusCode)
	}
	for _, method := range []string{"GET", "HEAD"} {
		req := mustNewRequest(t, method, env.ts.URL+path, nil)
		req.Host = "alt.example.test"
		req.Header.Set("Cookie", "irrelevant=1")
		req.Header.Set("Authorization", "Bearer invalid")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 200 || r.Header.Get("Set-Cookie") != "" || r.Header.Get("Cache-Control") != "public, max-age=0, must-revalidate" {
			t.Fatal("alias read contract failed")
		}
	}
	for _, endpoint := range []string{"/login", "/admin", "/api/v1/me"} {
		req := mustNewRequest(t, "GET", env.ts.URL+endpoint, nil)
		req.Host = "alt.example.test"
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 404 || r.Header.Get("Set-Cookie") != "" {
			t.Fatal("alias exposed website")
		}
	}
	rangeReq := mustNewRequest(t, "GET", env.ts.URL+path, nil)
	rangeReq.Host = "alt.example.test"
	rangeReq.Header.Set("Range", "bytes=0-3")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody := readBody(t, rangeResp.Body)
	rangeResp.Body.Close()
	if rangeResp.StatusCode != 206 || len(rangeBody) != 4 {
		t.Fatal("alias Range failed")
	}
	req := mustNewRequest(t, "POST", env.ts.URL+path, nil)
	req.Host = "alt.example.test"
	r, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 404 {
		t.Fatal("alias accepted write")
	}
	// URLs must never be derived from a forged request host.
	req = mustNewRequest(t, "GET", env.ts.URL+"/api/v1/images/"+img.ID, nil)
	req.Host = "untrusted.example.test"
	for _, cookie := range env.client.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	r, err = env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var detail struct {
		URL           string
		AlternateURLs []string `json:"alternate_urls"`
	}
	err = json.NewDecoder(r.Body).Decode(&detail)
	r.Body.Close()
	if r.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("detail status=%d err=%v", r.StatusCode, err)
	}
	if detail.URL != img.URL || len(detail.AlternateURLs) != 1 || detail.AlternateURLs[0] != alias+path {
		t.Fatal("host influenced generated URL")
	}
	_, admin := adminSession(t, env)
	r, err = admin.PostForm(env.ts.URL+"/admin/images/"+img.ID+"/delete", url.Values{"csrf": {env.csrf(t, admin)}})
	if err != nil {
		t.Fatal(err)
	}
	delBody := readBody(t, r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Request.URL.Path != "/admin/images" || !strings.Contains(delBody, "图片已删除，CDN 缓存清除已排队。") {
		t.Fatalf("admin delete status=%d path=%s", r.StatusCode, r.Request.URL.Path)
	}
	rows, err := env.db.Query(`SELECT url FROM cdn_purges ORDER BY url`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	urls := map[string]bool{}
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			t.Fatal(err)
		}
		urls[u] = true
	}
	if len(urls) != 2 || !urls[img.URL] || !urls[alias+path] {
		t.Fatalf("purge missing domain: %v", urls)
	}
	req = mustNewRequest(t, "GET", env.ts.URL+path, nil)
	req.Host = "alt.example.test"
	r, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 404 {
		t.Fatal("deleted image still served")
	}
}
