package server_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"fujipic/internal/config"
)

func TestLogoutRateLimitNormalizesIPv6AndMappedIPv4(t *testing.T) {
	for _, tc := range []struct {
		name string
		ip   func(i int) string
	}{
		{
			name: "ipv6_same_64",
			ip:   func(i int) string { return fmt.Sprintf("2001:db8:1:2::%x", i+1) },
		},
		{
			name: "ipv4_mapped_ipv6",
			ip: func(i int) string {
				if i%2 == 0 {
					return "::ffff:192.0.2.55"
				}
				return "192.0.2.55"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, func(c *config.Config) {
				c.TrustProxy = true
				c.TrustedProxyCIDRs = []string{"127.0.0.0/8"}
				c.ClientIPHeader = "CF-Connecting-IP"
			})
			env.register(t, env.client, "logout@example.com", "password123", "")
			csrf := env.csrf(t, env.client)
			env.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

			for i := 0; i < 30; i++ {
				req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/logout", strings.NewReader("csrf="+url.QueryEscape(csrf)))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("CF-Connecting-IP", tc.ip(i))
				resp, err := env.client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode == http.StatusTooManyRequests {
					t.Fatalf("request %d hit 429 unexpectedly", i+1)
				}
			}

			req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/logout", strings.NewReader("csrf="+url.QueryEscape(csrf)))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("CF-Connecting-IP", tc.ip(30))
			resp, err := env.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("31st logout status=%d want=429 (%s)", resp.StatusCode, string(body))
			}
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("missing Retry-After on 429 logout")
			}
			if strings.Contains(resp.Header.Get("Content-Type"), "application/json") || json.Valid(body) {
				t.Fatalf("web logout 429 leaked JSON: %s", string(body))
			}
		})
	}
}

func TestTurnstile403SetsCSRFCookieAndClearsFlash(t *testing.T) {
	csrfInputRE := regexp.MustCompile(`<input[^>]+name="csrf"[^>]+value="([^"]+)"`)

	for _, path := range []string{"/login", "/register"} {
		t.Run(path, func(t *testing.T) {
			env := newTestEnv(t, func(c *config.Config) {
				c.TurnstileSiteKey = "public-test-site"
				c.TurnstileSecret = "private-test-secret"
				c.TurnstileHostnames = []string{"pic.example.test"}
			})
			client := &http.Client{
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			form := url.Values{
				"csrf":     {"short-csrf"},
				"email":    {"user@example.test"},
				"password": {"password123"},
			}
			req, err := http.NewRequest(http.MethodPost, env.ts.URL+path, strings.NewReader(form.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.AddCookie(&http.Cookie{Name: "fujipic_csrf", Value: "short-csrf"})
			req.AddCookie(&http.Cookie{Name: "fujipic_flash", Value: base64.RawURLEncoding.EncodeToString([]byte("stale flash"))})

			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status=%d want=403", resp.StatusCode)
			}
			if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
				t.Fatalf("Content-Type=%q want text/html", resp.Header.Get("Content-Type"))
			}
			if resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control=%q want no-store", resp.Header.Get("Cache-Control"))
			}

			var csrfCookieVal string
			var flashCleared bool
			for _, c := range resp.Cookies() {
				switch c.Name {
				case "fujipic_csrf":
					csrfCookieVal = c.Value
				case "fujipic_flash":
					flashCleared = c.MaxAge < 0 && c.Value == ""
				}
			}
			if len(csrfCookieVal) < 20 {
				t.Fatalf("rotated CSRF cookie missing or too short on 403: %q", csrfCookieVal)
			}
			if !flashCleared {
				t.Fatal("flash cookie was not cleared on Turnstile 403")
			}
			match := csrfInputRE.FindSubmatch(body)
			if match == nil || string(match[1]) != csrfCookieVal {
				t.Fatalf("rendered hidden CSRF input %v does not match Set-Cookie %q", match, csrfCookieVal)
			}
		})
	}
}

func TestWebRoutesReturnLocalizedTextNotJSON(t *testing.T) {
	t.Run("login_429_and_413", func(t *testing.T) {
		env := newTestEnv(t, nil)
		csrf := env.csrf(t, env.client)
		// Oversized body triggers 413 in withRequestLimits.
		big := strings.NewReader("csrf=" + url.QueryEscape(csrf) + "&email=" + strings.Repeat("a", 1<<20))
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/login", big)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept-Language", "en")
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("login oversized status=%d want=413", resp.StatusCode)
		}
		if strings.Contains(resp.Header.Get("Content-Type"), "application/json") || json.Valid(body) {
			t.Fatalf("web 413 returned JSON: %s", string(body))
		}

		// Rate limit on POST /login returns text/plain 429 + Retry-After.
		for i := 0; i < 11; i++ {
			r, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/login", strings.NewReader("csrf="+url.QueryEscape(csrf)))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Accept-Language", "en")
			res, err := env.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if i == 10 {
				if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") != "60" {
					t.Fatalf("11th login status=%d retry=%q", res.StatusCode, res.Header.Get("Retry-After"))
				}
				if strings.Contains(res.Header.Get("Content-Type"), "application/json") || json.Valid(b) {
					t.Fatalf("web login 429 returned JSON: %s", string(b))
				}
			}
		}
	})

	t.Run("register_429_and_413", func(t *testing.T) {
		env := newTestEnv(t, nil)
		csrf := env.csrf(t, env.client)
		for i := 0; i < 21; i++ {
			r, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/register", strings.NewReader("csrf="+url.QueryEscape(csrf)))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Accept-Language", "en")
			res, err := env.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if i == 20 {
				if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") != "60" {
					t.Fatalf("21st register status=%d retry=%q", res.StatusCode, res.Header.Get("Retry-After"))
				}
				if strings.Contains(res.Header.Get("Content-Type"), "application/json") || json.Valid(b) {
					t.Fatalf("web register 429 returned JSON: %s", string(b))
				}
			}
		}
	})

	t.Run("dashboard_and_settings_tokens_429_vs_api_json", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.register(t, env.client, "limits@example.com", "password123", "")
		csrf := env.csrf(t, env.client)

		// Exhaust /settings/tokens credential bucket (30/min).
		for i := 0; i < 31; i++ {
			req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/settings/tokens", strings.NewReader("csrf="+url.QueryEscape(csrf)+"&scopes=read"))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Accept-Language", "en")
			resp, err := env.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if i == 30 {
				if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
					t.Fatalf("web tokens status=%d retry=%q", resp.StatusCode, resp.Header.Get("Retry-After"))
				}
				if strings.Contains(resp.Header.Get("Content-Type"), "application/json") || json.Valid(b) {
					t.Fatalf("web tokens 429 returned JSON: %s", string(b))
				}
			}
		}

		// /api/v1/tokens shares the credential bucket and MUST still return JSON.
		apiReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/tokens", bytes.NewBufferString(`{"scopes":"read"}`))
		apiReq.Header.Set("Content-Type", "application/json")
		apiReq.Header.Set("X-CSRF-Token", csrf)
		apiResp, err := env.client.Do(apiReq)
		if err != nil {
			t.Fatal(err)
		}
		apiBody, _ := io.ReadAll(apiResp.Body)
		apiResp.Body.Close()
		if apiResp.StatusCode != http.StatusTooManyRequests || !strings.Contains(apiResp.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("api tokens status=%d ct=%q", apiResp.StatusCode, apiResp.Header.Get("Content-Type"))
		}
		var errPayload struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(apiBody, &errPayload); err != nil || errPayload.Error.Code != "rate_limited" {
			t.Fatalf("api error JSON mismatch: %s (%v)", string(apiBody), err)
		}

		// Exhaust /dashboard pages bucket (120/min).
		for i := 0; i < 121; i++ {
			req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/dashboard", nil)
			req.Header.Set("Accept-Language", "en")
			resp, err := env.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if i == 120 {
				if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
					t.Fatalf("dashboard 121 status=%d retry=%q", resp.StatusCode, resp.Header.Get("Retry-After"))
				}
				if strings.Contains(resp.Header.Get("Content-Type"), "application/json") || json.Valid(b) {
					t.Fatalf("dashboard 429 returned JSON: %s", string(b))
				}
			}
		}
	})
}

func TestHandleImageConditionalGetUsesHeadWithoutStorageGet(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "cond@example.com", "password123", "")
	csrf := env.csrf(t, env.client)
	_, up := env.upload(t, env.client, makePNG(t, 4, 4, false), "cond.png", csrf, "")

	firstResp, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	firstBody, _ := io.ReadAll(firstResp.Body)
	firstResp.Body.Close()
	if firstResp.StatusCode != http.StatusOK || len(firstBody) == 0 {
		t.Fatalf("initial get status=%d len=%d", firstResp.StatusCode, len(firstBody))
	}
	etag := firstResp.Header.Get("ETag")
	lastModified := firstResp.Header.Get("Last-Modified")
	if etag == "" || lastModified == "" {
		t.Fatalf("missing validators etag=%q lastModified=%q", etag, lastModified)
	}

	getsBefore := env.objects.Gets()

	// Conditional GET with If-None-Match (no Range) must return 304 without calling storage.Get.
	reqETag, _ := http.NewRequest(http.MethodGet, up.URL, nil)
	reqETag.Header.Set("If-None-Match", etag)
	respETag, err := http.DefaultClient.Do(reqETag)
	if err != nil {
		t.Fatal(err)
	}
	bodyETag, _ := io.ReadAll(respETag.Body)
	respETag.Body.Close()
	if respETag.StatusCode != http.StatusNotModified || len(bodyETag) != 0 {
		t.Fatalf("If-None-Match status=%d bodyLen=%d", respETag.StatusCode, len(bodyETag))
	}
	if env.objects.Gets() != getsBefore {
		t.Fatalf("storage.Get called on If-None-Match 304: before=%d after=%d", getsBefore, env.objects.Gets())
	}

	// Conditional GET with If-Modified-Since (no Range) must also return 304 without calling storage.Get.
	reqIMS, _ := http.NewRequest(http.MethodGet, up.URL, nil)
	reqIMS.Header.Set("If-Modified-Since", lastModified)
	respIMS, err := http.DefaultClient.Do(reqIMS)
	if err != nil {
		t.Fatal(err)
	}
	bodyIMS, _ := io.ReadAll(respIMS.Body)
	respIMS.Body.Close()
	if respIMS.StatusCode != http.StatusNotModified || len(bodyIMS) != 0 {
		t.Fatalf("If-Modified-Since status=%d bodyLen=%d", respIMS.StatusCode, len(bodyIMS))
	}
	if env.objects.Gets() != getsBefore {
		t.Fatalf("storage.Get called on If-Modified-Since 304: before=%d after=%d", getsBefore, env.objects.Gets())
	}

	// Non-matching If-None-Match proceeds to storage.Get and returns 200.
	reqMiss, _ := http.NewRequest(http.MethodGet, up.URL, nil)
	reqMiss.Header.Set("If-None-Match", `"does-not-match"`)
	respMiss, err := http.DefaultClient.Do(reqMiss)
	if err != nil {
		t.Fatal(err)
	}
	bodyMiss, _ := io.ReadAll(respMiss.Body)
	respMiss.Body.Close()
	if respMiss.StatusCode != http.StatusOK || len(bodyMiss) == 0 {
		t.Fatalf("mismatched If-None-Match status=%d bodyLen=%d", respMiss.StatusCode, len(bodyMiss))
	}
	if env.objects.Gets() != getsBefore+1 {
		t.Fatalf("expected 1 storage.Get on 200 miss: before=%d after=%d", getsBefore, env.objects.Gets())
	}
}
