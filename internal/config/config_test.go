package config

import (
	"math"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"
)

func validConfig() *Config {
	return &Config{
		AppEnv:            "development",
		AppBaseURL:        "http://localhost:8080",
		DatabasePath:      "./data/fujipic.db",
		TmpDir:            "/tmp",
		StorageDriver:     "memory",
		PublicBaseURL:     "https://img.example.com",
		MaxUploadBytes:    10 << 20,
		MaxImagePixels:    50_000_000,
		MaxImageDimension: 12000,
		DefaultQuotaBytes: 1 << 30,
		SessionTTL:        24 * 60 * 60 * 1e9,
		CDNPurgeProvider:  "none",
		OriginSecret:      "test-origin-secret-at-least-32-bytes",
	}
}

func TestValidateValid(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func TestValidateErrors(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"bad env", func(c *Config) { c.AppEnv = "staging" }, "APP_ENV"},
		{"bad app url", func(c *Config) { c.AppBaseURL = "ftp://x" }, "APP_BASE_URL"},
		{"app with path", func(c *Config) { c.AppBaseURL = "https://pic.example.com/prefix" }, "APP_BASE_URL must not contain a path"},
		{"app with query", func(c *Config) { c.AppBaseURL = "https://pic.example.com?x=1" }, "APP_BASE_URL must not contain a path"},
		{"app with credentials", func(c *Config) { c.AppBaseURL = "https://user:pass@pic.example.com" }, "credentials"},
		{"missing public", func(c *Config) { c.PublicBaseURL = "" }, "PUBLIC_BASE_URL is required"},
		{"public with path", func(c *Config) { c.PublicBaseURL = "https://img.example.com/prefix" }, "must not contain a path"},
		{"public with query", func(c *Config) { c.PublicBaseURL = "https://img.example.com?x=1" }, "must not contain a path"},
		{"public with credentials", func(c *Config) { c.PublicBaseURL = "https://user:pass@img.example.com" }, "credentials"},
		{"zero upload", func(c *Config) { c.MaxUploadBytes = 0 }, "MAX_UPLOAD_BYTES"},
		{"bad storage", func(c *Config) { c.StorageDriver = "ftp" }, "STORAGE_DRIVER"},
		{"bad storage key", func(c *Config) { c.StorageEncryptionKey = "not-a-32-byte-key" }, "STORAGE_ENCRYPTION_KEY"},
		{"s3 missing creds", func(c *Config) { c.StorageDriver = "s3" }, "S3_BUCKET"},
		{"cloudflare missing zone", func(c *Config) { c.CDNPurgeProvider = "cloudflare" }, "CDN_ZONE_ID"},
		{"generic missing endpoint", func(c *Config) { c.CDNPurgeProvider = "generic" }, "CDN_PURGE_ENDPOINT"},
		{"bootstrap without password", func(c *Config) { c.BootstrapAdminEmail = "a@b.com" }, "BOOTSTRAP_ADMIN_PASSWORD"},
		{"trust proxy requires cidr", func(c *Config) { c.TrustProxy = true }, "TRUSTED_PROXY_CIDRS is required"},
		{"bad trusted cidr", func(c *Config) {
			c.TrustProxy = true
			c.TrustedProxyCIDRs = []string{"not-a-cidr"}
		}, "TRUSTED_PROXY_CIDRS invalid"},
		{"negative token ttl", func(c *Config) { c.TokenTTL = -time.Hour }, "TOKEN_TTL"},
		{"zero max dimension", func(c *Config) { c.MaxImageDimension = 0 }, "MAX_IMAGE_DIMENSION"},
		{"invalid cloudflare zone slash", func(c *Config) {
			c.CDNPurgeProvider = "cloudflare"
			c.CDNZoneID = "bad/zone"
			c.CDNPurgeToken = "tok"
		}, "CDN_ZONE_ID"},
		{"invalid cloudflare zone dotdot", func(c *Config) {
			c.CDNPurgeProvider = "cloudflare"
			c.CDNZoneID = ".."
			c.CDNPurgeToken = "tok"
		}, "CDN_ZONE_ID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestTrustedProxyMatching(t *testing.T) {
	c := validConfig()
	c.TrustProxy = true
	c.TrustedProxyCIDRs = []string{"127.0.0.0/8", "10.0.0.1", "::ffff:192.0.2.0/120"}
	if err := c.Validate(); err != nil {
		t.Fatalf("trusted config rejected: %v", err)
	}
	if !c.IsTrustedProxy(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("loopback proxy not trusted")
	}
	if !c.IsTrustedProxy(netip.MustParseAddr("::ffff:127.0.0.1")) {
		t.Fatal("IPv4-mapped loopback proxy not trusted")
	}
	if !c.IsTrustedProxy(netip.MustParseAddr("10.0.0.1")) {
		t.Fatal("single-IP trusted proxy not trusted")
	}
	if !c.IsTrustedProxy(netip.MustParseAddr("::ffff:10.0.0.1")) {
		t.Fatal("IPv4-mapped single-IP trusted proxy not trusted")
	}
	if !c.IsTrustedProxy(netip.MustParseAddr("192.0.2.42")) {
		t.Fatal("IPv4 address matching IPv4-mapped CIDR not trusted")
	}
	if c.IsTrustedProxy(netip.MustParseAddr("203.0.113.10")) {
		t.Fatal("public direct source unexpectedly trusted")
	}
	if c.IsTrustedProxy(netip.MustParseAddr("::ffff:203.0.113.10")) {
		t.Fatal("IPv4-mapped public direct source unexpectedly trusted")
	}
}

func TestContactEmail(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("APP_BASE_URL", "http://localhost:8080")
	t.Setenv("PUBLIC_BASE_URL", "https://img.example.com")
	t.Setenv("STORAGE_DRIVER", "memory")

	t.Setenv("CONTACT_EMAIL", "abuse@example.com")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublicContact != "abuse@example.com" {
		t.Fatalf("PublicContact = %q", cfg.PublicContact)
	}

	t.Setenv("CONTACT_EMAIL", "not-an-email")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "CONTACT_EMAIL") {
		t.Fatalf("invalid contact error = %v", err)
	}

	t.Setenv("CONTACT_EMAIL", "")
	if _, err := Load(); err != nil {
		t.Fatalf("empty contact must be allowed: %v", err)
	}
}

func TestInvalidEnvironmentValuesFailLoad(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("APP_BASE_URL", "http://localhost:8080")
	t.Setenv("PUBLIC_BASE_URL", "https://img.example.com")
	t.Setenv("STORAGE_DRIVER", "memory")

	for key, value := range map[string]string{
		"ALLOW_OPEN_REGISTRATION": "yes",
		"MAX_UPLOAD_BYTES":        "20MB",
		"SESSION_TTL":             "not-a-duration",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("Load() = %v, want error mentioning %s", err, key)
			}
		})
	}
}

func TestLoadFromEnv(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("APP_BASE_URL", "http://localhost:9999")
	t.Setenv("PUBLIC_BASE_URL", "https://img.example.com")
	t.Setenv("STORAGE_DRIVER", "memory")
	t.Setenv("MAX_UPLOAD_BYTES", "2048")
	t.Setenv("ALLOW_OPEN_REGISTRATION", "true")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxUploadBytes != 2048 || !c.AllowOpenRegistration {
		t.Fatalf("loaded config = %+v", c)
	}
	if c.SecureCookies() {
		t.Fatal("development HTTP should not force secure cookies")
	}
}

func TestDefaultQuotaIsOneGiB(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("APP_BASE_URL", "http://localhost:8080")
	t.Setenv("PUBLIC_BASE_URL", "https://img.example.com")
	t.Setenv("STORAGE_DRIVER", "memory")
	t.Setenv("DEFAULT_QUOTA_BYTES", "")

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DefaultQuotaBytes != 1<<30 {
		t.Fatalf("DefaultQuotaBytes = %d, want %d (1 GiB)", c.DefaultQuotaBytes, int64(1<<30))
	}
}

func TestSecureCookies(t *testing.T) {
	c := validConfig()
	c.AppEnv = "production"
	if !c.SecureCookies() {
		t.Fatal("production should use secure cookies")
	}
	c.AppEnv = "development"
	for _, u := range []string{"https://pic.example.com", "HTTPS://pic.example.com", "Https://pic.example.com"} {
		c.AppBaseURL = u
		if !c.SecureCookies() {
			t.Fatalf("%q base URL should use secure cookies", u)
		}
	}
}

func TestTokenTTLAllowsZeroRejectsNegativeLoad(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("APP_BASE_URL", "http://localhost:8080")
	t.Setenv("PUBLIC_BASE_URL", "https://img.example.com")
	t.Setenv("STORAGE_DRIVER", "memory")

	t.Setenv("TOKEN_TTL", "0")
	c, err := Load()
	if err != nil {
		t.Fatalf("TOKEN_TTL=0 rejected: %v", err)
	}
	if c.TokenTTL != 0 {
		t.Fatalf("TokenTTL = %v, want 0", c.TokenTTL)
	}

	t.Setenv("TOKEN_TTL", "-1h")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TOKEN_TTL") {
		t.Fatalf("negative TOKEN_TTL error = %v, want TOKEN_TTL error", err)
	}
}

func TestMaxImageDimensionAndZoneIDAndSameOrigin(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("APP_BASE_URL", "http://localhost:8080")
	t.Setenv("PUBLIC_BASE_URL", "http://localhost:8080")
	t.Setenv("STORAGE_DRIVER", "memory")

	for _, bad := range []string{"0", "-1", "4294967296", strconv.FormatInt(math.MaxInt64, 10)} {
		t.Setenv("MAX_IMAGE_DIMENSION", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MAX_IMAGE_DIMENSION") {
			t.Fatalf("MAX_IMAGE_DIMENSION=%s unexpectedly accepted: %v", bad, err)
		}
	}
	for _, good := range []string{"1", strconv.Itoa(math.MaxInt32)} {
		t.Setenv("MAX_IMAGE_DIMENSION", good)
		if _, err := Load(); err != nil {
			t.Fatalf("MAX_IMAGE_DIMENSION=%s rejected: %v", good, err)
		}
	}
	// Validate() also catches direct struct MaxImageDimension > math.MaxInt32 on 64-bit platforms.
	if strconv.IntSize == 64 {
		c := validConfig()
		c.MaxImageDimension = int(int64(math.MaxInt32) + 1)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "MAX_IMAGE_DIMENSION") {
			t.Fatalf("Validate accepted MaxImageDimension > MaxInt32: %v", err)
		}
	}

	// PUBLIC_BASE_URL == APP_BASE_URL remains valid in both dev and HTTPS prod.
	c := validConfig()
	c.AppEnv = "production"
	c.AppBaseURL = "https://pic.example.com"
	c.PublicBaseURL = "https://pic.example.com"
	c.StorageDriver = "s3"
	c.S3Bucket, c.S3AccessKeyID, c.S3SecretAccessKey = "b", "k", "s"
	if err := c.Validate(); err != nil {
		t.Fatalf("same-origin production config rejected: %v", err)
	}

	// Valid cloudflare zone IDs succeed, invalid ones fail.
	c.CDNPurgeProvider = "cloudflare"
	c.CDNPurgeToken = "tok"
	for _, good := range []string{"zone123", "abc_def-1.2"} {
		c.CDNZoneID = good
		if err := c.Validate(); err != nil {
			t.Fatalf("valid CDNZoneID %q rejected: %v", good, err)
		}
	}
	for _, bad := range []string{"zone?x=1", "zone#frag", "zone id", "."} {
		c.CDNZoneID = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "CDN_ZONE_ID") {
			t.Fatalf("invalid CDNZoneID %q accepted: %v", bad, err)
		}
	}
}
