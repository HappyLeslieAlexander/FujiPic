package server_test

import (
	"fujipic/internal/config"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestLoginAttackerCannotLockDifferentNetwork(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.TrustProxy = true
		c.TrustedProxyCIDRs = []string{"127.0.0.0/8"}
		c.ClientIPHeader = "X-Test-IP"
	})
	env.register(t, env.client, "victim@example.test", "password123", "")
	client := env.newClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	csrf := env.csrf(t, client)
	for i := 0; i < 7; i++ {
		password, ip := "wrong-password", "192.0.2.1"
		if i == 6 {
			password, ip = "password123", "198.51.100.1"
		}
		req, err := http.NewRequest("POST", env.ts.URL+"/login", strings.NewReader(url.Values{"csrf": {csrf}, "email": {"victim@example.test"}, "password": {password}}.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Test-IP", ip)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body := readBody(t, resp.Body)
		resp.Body.Close()
		switch {
		case i < 5:
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "邮箱或密码不正确。") {
				t.Fatalf("attempt %d: status=%d body=%s", i, resp.StatusCode, truncate(body, 300))
			}
		case i == 5:
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "尝试次数过多，请稍后再试。") {
				t.Fatalf("attempt 5 rate limit missing: status=%d body=%s", resp.StatusCode, truncate(body, 300))
			}
		case i == 6:
			if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/dashboard" {
				t.Fatalf("victim locked or wrong redirect: status=%d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
			}
		}
	}
}

func TestInvalidInviteDoesNotRevealExistingEmail(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "known@example.test", "password123", "")
	env.cfg.AllowOpenRegistration = false
	client := env.newClient()
	csrf := env.csrf(t, client)
	resp, err := client.PostForm(env.ts.URL+"/register", url.Values{"csrf": {csrf}, "email": {"known@example.test"}, "password": {"password123"}, "invite": {"invalid"}})
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(body, "该邮箱已注册") || !strings.Contains(body, "邀请码无效") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
}

func TestWebDeepPageRejected(t *testing.T) {
	env := newTestEnv(t, nil)
	_, client := adminSession(t, env)
	for _, path := range []string{"/dashboard", "/admin", "/admin/images"} {
		resp, err := client.Get(env.ts.URL + path + "?page=1001")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatal(path, resp.StatusCode)
		}
	}
}
