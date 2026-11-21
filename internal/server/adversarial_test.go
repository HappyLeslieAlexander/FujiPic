package server_test

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestDashboardHasUsableNoScriptPicker(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "noscript@example.com", "password-12345", "")
	resp, err := env.client.Get(env.ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard = %d, want 200", resp.StatusCode)
	}
	picker := regexp.MustCompile(`<input[^>]*id="file-input"[^>]*>`).FindString(string(body))
	if picker == "" || strings.Contains(picker, " hidden") || strings.Contains(picker, " disabled") {
		t.Fatalf("no-JS file picker unusable: %s", picker)
	}
}

func TestImageConditionsPrecedeRange(t *testing.T) {
	env := newTestEnv(t, nil)
	env.register(t, env.client, "range@example.com", "password-12345", "")
	_, img := env.upload(t, env.client, makePNG(t, 2, 2, false), "test.png", env.csrf(t, env.client), "")
	resp, err := http.Head(img.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD %s = %d, want 200", img.URL, resp.StatusCode)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("HEAD image response missing ETag")
	}
	for _, r := range []string{"bytes=0-1", "bytes=999999-"} {
		for _, condition := range []string{"etag", "date"} {
			t.Run(r+condition, func(t *testing.T) {
				req := mustNewRequest(t, http.MethodGet, img.URL, nil)
				req.Header.Set("Range", r)
				if condition == "etag" {
					req.Header.Set("If-None-Match", etag)
				} else {
					req.Header.Set("If-Modified-Since", resp.Header.Get("Last-Modified"))
				}
				got, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer got.Body.Close()
				body, err := io.ReadAll(got.Body)
				if err != nil {
					t.Fatal(err)
				}
				if got.StatusCode != http.StatusNotModified || len(body) != 0 {
					t.Errorf("status=%d body=%q", got.StatusCode, body)
				}
				if v := got.Header.Get("Content-Range"); v != "" {
					t.Errorf("304 has partial Content-Range=%q", v)
				}
			})
		}
	}
}
