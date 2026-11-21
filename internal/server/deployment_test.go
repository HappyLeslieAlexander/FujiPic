package server_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"fujipic/internal/config"
)

// Exercise login through a proxy carrying the deployment's origin secret.
// ReverseProxy substitutes for Cloudflare's header transform plus Caddy;
// this does not exercise Docker, TLS, or the Cloudflare peer-IP gate.
func TestOriginAuthenticatedProxyLogin(t *testing.T) {
	const secret = "test-login-origin-secret"
	env := newTestEnv(t, func(c *config.Config) {
		c.OriginSecret = secret
	})
	target, err := url.Parse(env.ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	direct := rp.Director
	rp.Director = func(r *http.Request) {
		direct(r)
		r.Header.Set("X-Origin-Secret", secret)
	}
	proxy := httptest.NewServer(rp)
	defer proxy.Close()
	env.cfg.AppBaseURL = proxy.URL
	// Existing registration/login helpers now send requests through the proxy.
	proxyEnv := *env
	proxyEnv.ts = proxy
	resp, err := env.client.Get(proxy.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated proxy GET /login = %d, want 200", resp.StatusCode)
	}
	proxyEnv.register(t, env.client, "readme-proxy@example.test", "password123", "")
	other := env.newClient()
	proxyEnv.login(t, other, "readme-proxy@example.test", "password123")
	t.Log("origin-authenticated proxy: GET /login, POST /register, POST /login and authenticated GET /dashboard passed")
}

func TestProxyOriginSecretInjection(t *testing.T) {
	const secret = "test-origin-secret"
	env := newTestEnv(t, func(c *config.Config) { c.OriginSecret = secret })
	target, err := url.Parse(env.ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, inject := range []bool{false, true} {
		name := "without injection"
		if inject {
			name = "matching injection"
		}
		t.Run(name, func(t *testing.T) {
			rp := httputil.NewSingleHostReverseProxy(target)
			if inject {
				direct := rp.Director
				rp.Director = func(r *http.Request) {
					direct(r)
					// Overwrite, never append to a caller-supplied value.
					r.Header.Set("X-Origin-Secret", secret)
				}
			}
			proxy := httptest.NewServer(rp)
			defer proxy.Close()
			for _, tc := range []struct {
				path   string
				status int
			}{
				{"/healthz", http.StatusOK},
				{"/readyz", http.StatusOK},
				{"/login", http.StatusOK},
				{"/static/app.js", http.StatusOK},
				{"/api/v1/me", http.StatusUnauthorized},
				{"/i/2026/11/aaaaaaaaaaaaaaaaaaaaaaaaaa.png", http.StatusNotFound},
			} {
				req, err := http.NewRequest(http.MethodGet, proxy.URL+tc.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Origin-Secret", "untrusted-client-value")
				resp, err := proxy.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				want := tc.status
				if !inject && tc.path != "/healthz" && tc.path != "/readyz" {
					want = http.StatusForbidden
				}
				if resp.StatusCode != want {
					t.Errorf("GET %s = %d, want %d", tc.path, resp.StatusCode, want)
				}
			}
		})
	}
}

// Static guards complement scripts/test-cloudflare-proxy.py, which exercises
// the actual Caddy routing with a native binary. Neither deploys Docker/OCI.
func TestCloudflareDeploymentContract(t *testing.T) {
	t.Parallel()
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile("../../" + path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	compose := read("deploy/compose.cloudflare.yml")
	for _, want := range []string{
		"APP_BASE_URL: https://${APP_HOST:?set APP_HOST}",
		"PUBLIC_BASE_URL: https://${IMAGE_HOST:?set IMAGE_HOST}",
		"TRUSTED_PROXY_CIDRS: 172.30.84.2/32",
		"ipv4_address: 172.30.84.2",
		"CLIENT_IP_HEADER: CF-Connecting-IP",
		"ORIGIN_SHARED_SECRET: ${ORIGIN_SHARED_SECRET:?",
		"CDN_PURGE_PROVIDER: cloudflare",
		"ALLOW_OPEN_REGISTRATION: \"false\"",
		"\"443:8443/tcp\"",
		"S3_ENDPOINT: ${S3_ENDPOINT:-}",
		"S3_FORCE_PATH_STYLE: ${S3_FORCE_PATH_STYLE:-true}",
		"/tmp:rw,noexec,nosuid,nodev,size=${APP_TMPFS_SIZE:-512m},mode=1777",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("Cloudflare Compose missing %q", want)
		}
	}
	if strings.Contains(compose, "size=256m") {
		t.Error("Cloudflare Compose still uses undersized 256m /tmp tmpfs")
	}
	if len(regexp.MustCompile(`(?m)^    ports:$`).FindAllString(compose, -1)) != 1 {
		t.Fatal("review unexpected published port declarations")
	}
	if strings.Contains(compose, "8080:8080") || strings.Contains(compose, "/var/run/docker.sock") {
		t.Fatal("app port or Docker socket must not be published")
	}
	for _, want := range []string{"read_only: true", "cap_drop: [ALL]", "security_opt: [\"no-new-privileges:true\"]", "user: \"65532:65532\""} {
		if len(regexp.MustCompile(`(?m)^    `+regexp.QuoteMeta(want)+`$`).FindAllString(compose, -1)) != 2 {
			t.Errorf("both containers must use %q", want)
		}
	}
	caddy := read("deploy/Caddyfile.cloudflare")
	for _, want := range []string{
		"https://{$APP_HOST}:8443", "https://{$IMAGE_HOST}:8443",
		"tls /etc/caddy/origin/cert.pem /etc/caddy/origin/key.pem",
		"respond @not_cloudflare \"Forbidden\" 403",
		"path /i/*", "method GET HEAD", "request_header -Cookie",
		"request_header -Authorization", "admin off", "auto_https off",
		"X-Content-Type-Options nosniff", "X-Frame-Options DENY",
		"Referrer-Policy strict-origin-when-cross-origin", "-Server",
	} {
		if !strings.Contains(caddy, want) {
			t.Errorf("Cloudflare Caddyfile missing %q", want)
		}
	}
	if strings.Count(caddy, "import origin_gate") != 2 || strings.Contains(caddy, "header_up X-Origin-Secret") {
		t.Fatal("both hosts must use the origin gate; only Cloudflare may inject the secret")
	}
	if !strings.Contains(read("deploy/cloudflare-ips.caddy"), "not remote_ip ") {
		t.Fatal("source gate must use the actual TCP peer, not a forwarded IP")
	}
}

func TestCloudflareHostDeploymentContract(t *testing.T) {
	t.Parallel()
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile("../../" + path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	compose := read("deploy/compose.cloudflare-host.yml")
	for _, want := range []string{
		"name: fujipic-cloudflare", "- fujipic-data:/data",
		"\"127.0.0.1:18080:8080/tcp\"", "gateway: 172.30.84.1",
		"TRUSTED_PROXY_CIDRS: 172.30.84.1/32", "CLIENT_IP_HEADER: CF-Connecting-IP",
		"ORIGIN_SHARED_SECRET: ${ORIGIN_SHARED_SECRET:?", "CDN_PURGE_PROVIDER: cloudflare",
		"read_only: true", "cap_drop: [ALL]", "security_opt: [\"no-new-privileges:true\"]",
		"/tmp:rw,noexec,nosuid,nodev,size=${APP_TMPFS_SIZE:-512m},mode=1777",
		"S3_FORCE_PATH_STYLE: ${S3_FORCE_PATH_STYLE:-true}",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("host Compose missing %q", want)
		}
	}
	if strings.Contains(compose, "size=256m") {
		t.Error("host Compose still uses undersized 256m /tmp tmpfs")
	}
	if strings.Contains(compose, "  caddy:") || strings.Contains(compose, "8443:") {
		t.Fatal("host deployment must not start a container proxy")
	}
	if strings.Count(compose, "18080:8080") != 1 || strings.Contains(compose, "network_mode:") {
		t.Fatal("app must have exactly one loopback-only port binding")
	}
	caddy := read("deploy/Caddyfile.cloudflare-host")
	for _, want := range []string{
		"https://{$APP_HOST}:443", "https://{$IMAGE_HOST}:443",
		"reverse_proxy 127.0.0.1:18080", "respond @not_cloudflare \"Forbidden\" 403",
		"path /i/*", "method GET HEAD", "request_header -Cookie", "request_header -Authorization",
		"X-Content-Type-Options nosniff", "X-Frame-Options DENY",
		"Referrer-Policy strict-origin-when-cross-origin", "-Server",
	} {
		if !strings.Contains(caddy, want) {
			t.Errorf("host Caddy missing %q", want)
		}
	}
	aliasCaddy := read("deploy/Caddyfile.image-alias")
	for _, want := range []string{
		"X-Content-Type-Options nosniff", "X-Frame-Options DENY",
		"Referrer-Policy strict-origin-when-cross-origin", "-Server",
	} {
		if !strings.Contains(aliasCaddy, want) {
			t.Errorf("image-alias Caddyfile missing %q", want)
		}
	}
	if strings.Count(caddy, "import fujipic_host_gate") != 2 || strings.Contains(caddy, "header_up X-Origin-Secret") {
		t.Fatal("both hosts must use the source gate without injecting the origin secret")
	}
	// The legacy host variant keeps its OCI-specific endpoint setting;
	// the standalone variant also supports AWS defaults.
	old := read("deploy/compose.cloudflare.yml")
	settings := regexp.MustCompile(`(?m)^      ([A-Z][A-Z0-9_]*): (.*)$`)
	for _, match := range settings.FindAllStringSubmatch(old, -1) {
		if match[1] == "APP_HOST" || match[1] == "IMAGE_HOST" || match[1] == "TRUSTED_PROXY_CIDRS" || match[1] == "S3_ENDPOINT" {
			continue
		}
		if !strings.Contains(compose, match[0]) {
			t.Errorf("host Compose changed app setting %s", match[1])
		}
	}
}

func TestProdAndMediaDeploymentContract(t *testing.T) {
	t.Parallel()
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile("../../" + path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	prod := read("deploy/compose.prod.yml")
	for _, want := range []string{
		"/tmp:rw,noexec,nosuid,nodev,size=${APP_TMPFS_SIZE:-512m},mode=1777",
		"GOMEMLIMIT: 1536MiB",
		"GOMAXPROCS: \"1\"",
		"MAX_IMAGE_PIXELS: ${MAX_IMAGE_PIXELS:-50000000}",
		"MAX_IMAGE_DIMENSION: ${MAX_IMAGE_DIMENSION:-12000}",
		"image: caddy:2.11.9-alpine",
		"user: \"65532:65532\"",
		"/tmp:rw,noexec,nosuid,nodev,size=32m,mode=1777",
		"/data:rw,noexec,nosuid,nodev,size=16m,uid=65532,gid=65532,mode=0700",
		"/config:rw,noexec,nosuid,nodev,size=16m,uid=65532,gid=65532,mode=0700",
		"CLIENT_IP_HEADER: ${CLIENT_IP_HEADER:-X-Forwarded-For}",
	} {
		if !strings.Contains(prod, want) {
			t.Errorf("compose.prod.yml missing %q", want)
		}
	}
	for _, forbid := range []string{"size=256m", "caddy:2-alpine", "caddy-data", "caddy-config"} {
		if strings.Contains(prod, forbid) {
			t.Errorf("compose.prod.yml must not contain %q", forbid)
		}
	}

	media := read("deploy/compose.media.yml")
	for _, want := range []string{
		"condition: service_healthy",
		"healthcheck:",
		"AF_UNIX",
		"/run/media/decoder.sock",
	} {
		if !strings.Contains(media, want) {
			t.Errorf("compose.media.yml missing %q", want)
		}
	}
	if strings.Contains(media, "condition: service_started") {
		t.Error("compose.media.yml still uses condition: service_started")
	}
	if strings.Count(media, "- /tmp:") != 1 {
		t.Errorf("compose.media.yml must declare /tmp tmpfs only once (converter), got %d", strings.Count(media, "- /tmp:"))
	}
}

func TestVerifyCDNRetryAndCacheControlParsing(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable", tool)
		}
	}

	runScenario := func(t *testing.T, scenario string) (string, error) {
		t.Helper()
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "sleep"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(tmp, "state")
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		imgFile := filepath.Join(tmp, "test.png")
		if err := os.WriteFile(imgFile, makePNG(t, 1, 1, false), 0o600); err != nil {
			t.Fatal(err)
		}
		mockCurl := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
state_dir=%q
scenario=%q
img_file=%q
method="GET"
out_file=""
dump_file=""
write_fmt=""
target=""
has_range="0"
has_inm="0"
head_only="0"
while [[ $# -gt 0 ]]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    -o) out_file="$2"; shift 2 ;;
    -D) dump_file="$2"; shift 2 ;;
    -w) write_fmt="$2"; shift 2 ;;
    -I) head_only="1"; method="HEAD"; shift ;;
    -H)
      if [[ "$2" == Range:* ]]; then has_range="1"; fi
      if [[ "$2" == If-None-Match:* ]]; then has_inm="1"; fi
      shift 2
      ;;
    -F) shift 2 ;;
    --max-time) shift 2 ;;
    -sS|-s|-S) shift ;;
    *) target="$1"; shift ;;
  esac
done

write_out() {
  local data="$1"
  if [[ -n "$out_file" && "$out_file" != "/dev/null" ]]; then
    printf '%%s' "$data" > "$out_file"
  fi
}

if [[ "$method" == "POST" && "$target" == */api/v1/upload ]]; then
  write_out '{"id":"img1","url":"https://img.example.test/i/a.png","alternate_urls":["https://alias.example.test/i/a.png"]}'
  if [[ "$write_fmt" == "%%{http_code}" ]]; then printf '201'; fi
  exit 0
fi

if [[ "$target" == */api/v1/me ]]; then
  if [[ "$scenario" == "conflicting-cc" ]]; then
    printf 'HTTP/1.1 200 OK\r\nCache-Control: public, max-age=60\r\nCache-Control: no-store\r\n\r\n'
  else
    printf 'HTTP/1.1 302 Found\r\nCache-Control: private\r\n\r\nHTTP/1.1 200 OK\r\nCache-Control:no-store\r\ncache-control:  No-Store \r\n\r\n'
  fi
  exit 0
fi

if [[ "$method" == "DELETE" && "$target" == */api/v1/images/img1 ]]; then
  touch "$state_dir/deleted"
  if [[ "$write_fmt" == "%%{http_code}" ]]; then printf '204'; fi
  exit 0
fi

if [[ -f "$state_dir/deleted" ]]; then
  key=$(printf '%%s' "$target" | tr -c 'A-Za-z0-9' '_')
  cnt_file="$state_dir/cnt_$key"
  cnt=0
  if [[ -f "$cnt_file" ]]; then cnt=$(cat "$cnt_file"); fi
  cnt=$((cnt + 1))
  printf '%%s' "$cnt" > "$cnt_file"
  if [[ "$scenario" == "all-curl-errors" ]]; then
    exit 28
  fi
  if [[ "$cnt" -eq 1 ]]; then
    exit 28
  elif [[ "$cnt" -eq 2 ]]; then
    if [[ "$write_fmt" == "%%{http_code}" ]]; then printf '200'; fi
    exit 0
  else
    if [[ "$write_fmt" == "%%{http_code}" ]]; then printf '404'; fi
    exit 0
  fi
fi

if [[ "$head_only" == "1" ]]; then
  if [[ -n "$out_file" && "$out_file" != "/dev/null" ]]; then
    printf 'HTTP/1.1 200 OK\r\netag:"abc"\r\n\r\n' > "$out_file"
  fi
  if [[ "$write_fmt" == "%%{http_code}" ]]; then printf '200'; fi
  exit 0
fi

if [[ "$has_range" == "1" ]]; then
  write_out '0123456789'
  if [[ "$write_fmt" == "%%{http_code}" ]]; then printf '206'; fi
  exit 0
fi

if [[ "$has_inm" == "1" ]]; then
  if [[ "$write_fmt" == "%%{http_code}" ]]; then printf '304'; fi
  exit 0
fi

if [[ -n "$dump_file" ]]; then
  printf 'HTTP/1.1 200 OK\r\nCF-Cache-Status: HIT\r\n\r\n' > "$dump_file"
fi
if [[ -n "$out_file" && "$out_file" != "/dev/null" ]]; then
  cat "$img_file" > "$out_file"
fi
`, stateDir, scenario, imgFile)
		if err := os.WriteFile(filepath.Join(binDir, "curl"), []byte(mockCurl), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "../../scripts/verify-cdn.sh", "https://pic.example.test", "https://img.example.test", imgFile)
		cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"), "FUJIPIC_TOKEN=test-token")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("transient curl error and multi-line cache-control passes", func(t *testing.T) {
		out, err := runScenario(t, "multi-nostore")
		if err != nil {
			t.Fatalf("expected verify-cdn.sh to succeed, got %v:\n%s", err, out)
		}
		for _, want := range []string{
			"PASS  If-None-Match status (304)",
			"PASS  API Cache-Control (no-store)",
			"PASS  image after delete (https://img.example.test/i/a.png) (404)",
			"PASS  image after delete (https://alias.example.test/i/a.png) (404)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("conflicting cache-control fails", func(t *testing.T) {
		out, err := runScenario(t, "conflicting-cc")
		if err == nil {
			t.Fatalf("expected verify-cdn.sh to fail on conflicting Cache-Control:\n%s", out)
		}
		if !strings.Contains(out, "FAIL  API Cache-Control: expected no-store, got public, max-age=60, no-store") {
			t.Fatalf("unexpected failure output:\n%s", out)
		}
	})

	t.Run("all transient curl errors fail after retries without aborting on set -e", func(t *testing.T) {
		out, err := runScenario(t, "all-curl-errors")
		if err == nil {
			t.Fatalf("expected verify-cdn.sh to fail when all retries error:\n%s", out)
		}
		if !strings.Contains(out, "FAIL  image after delete (https://img.example.test/i/a.png): expected 404, got 000") {
			t.Fatalf("unexpected failure output:\n%s", out)
		}
	})
}
