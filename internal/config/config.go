// Package config loads and validates all runtime configuration from the
// environment. Secrets are never logged or returned through the API.
package config

import (
	"errors"
	"fmt"
	"math"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fujipic/internal/secrets"
)

type Config struct {
	AppEnv       string
	AppBaseURL   string
	ListenAddr   string
	DatabasePath string
	TmpDir       string
	MediaSocket  string

	StorageDriver string

	S3Endpoint        string
	S3Region          string
	S3Bucket          string
	S3AccessKeyID     string
	S3SecretAccessKey string
	S3ForcePathStyle  bool

	// StorageEncryptionKey protects admin-added bucket credentials in SQLite.
	// Empty disables custom buckets but keeps the S3_* default bucket working.
	StorageEncryptionKey string

	PublicBaseURL     string
	PublicBaseAliases []string

	MaxUploadBytes    int64
	MaxImagePixels    int64
	MaxImageDimension int

	DefaultQuotaBytes     int64
	AllowOpenRegistration bool

	BootstrapAdminEmail    string
	BootstrapAdminPassword string

	PublicContact string // abuse-report email shown in page footers; empty hides it

	TrustProxy        bool
	TrustedProxyCIDRs []string
	ClientIPHeader    string
	OriginSecret      string

	SessionTTL time.Duration
	TokenTTL   time.Duration

	TurnstileSiteKey   string
	TurnstileSecret    string
	TurnstileHostnames []string

	CDNPurgeProvider string
	CDNPurgeEndpoint string
	CDNPurgeToken    string
	CDNZoneID        string

	LogLevel string
}

// Load reads configuration from the process environment.
func Load() (*Config, error) {
	var parseErrs []error
	boolValue := func(key string, def bool) bool {
		value, err := envBool(key, def)
		if err != nil {
			parseErrs = append(parseErrs, err)
		}
		return value
	}
	intValue := func(key string, def int64) int64 {
		value, err := envInt64(key, def)
		if err != nil {
			parseErrs = append(parseErrs, err)
		}
		return value
	}
	durationValue := func(key string, def time.Duration) time.Duration {
		value, err := envDuration(key, def)
		if err != nil {
			parseErrs = append(parseErrs, err)
		}
		return value
	}
	maxImageDimension := intValue("MAX_IMAGE_DIMENSION", 12000)
	if maxImageDimension < 1 || maxImageDimension > math.MaxInt32 {
		parseErrs = append(parseErrs, fmt.Errorf("MAX_IMAGE_DIMENSION must be between 1 and %d", math.MaxInt32))
		maxImageDimension = 0
	}
	c := &Config{
		AppEnv:                 env("APP_ENV", "production"),
		AppBaseURL:             strings.TrimRight(env("APP_BASE_URL", "http://localhost:8080"), "/"),
		ListenAddr:             env("LISTEN_ADDR", ":8080"),
		DatabasePath:           env("DATABASE_PATH", "./data/fujipic.db"),
		TmpDir:                 env("TMP_DIR", os.TempDir()),
		MediaSocket:            env("MEDIA_SOCKET", ""),
		StorageDriver:          env("STORAGE_DRIVER", "s3"),
		S3Endpoint:             env("S3_ENDPOINT", ""),
		S3Region:               env("S3_REGION", "auto"),
		S3Bucket:               env("S3_BUCKET", ""),
		S3AccessKeyID:          env("S3_ACCESS_KEY_ID", ""),
		S3SecretAccessKey:      env("S3_SECRET_ACCESS_KEY", ""),
		S3ForcePathStyle:       boolValue("S3_FORCE_PATH_STYLE", false),
		StorageEncryptionKey:   env("STORAGE_ENCRYPTION_KEY", ""),
		PublicBaseURL:          strings.TrimRight(env("PUBLIC_BASE_URL", ""), "/"),
		PublicBaseAliases:      envStringList("PUBLIC_BASE_ALIASES"),
		MaxUploadBytes:         intValue("MAX_UPLOAD_BYTES", 10<<20),
		MaxImagePixels:         intValue("MAX_IMAGE_PIXELS", 50_000_000),
		MaxImageDimension:      int(maxImageDimension),
		DefaultQuotaBytes:      intValue("DEFAULT_QUOTA_BYTES", 1<<30),
		AllowOpenRegistration:  boolValue("ALLOW_OPEN_REGISTRATION", false),
		BootstrapAdminEmail:    env("BOOTSTRAP_ADMIN_EMAIL", ""),
		BootstrapAdminPassword: env("BOOTSTRAP_ADMIN_PASSWORD", ""),
		PublicContact:          env("CONTACT_EMAIL", ""),
		TrustProxy:             boolValue("TRUST_PROXY", false),
		TrustedProxyCIDRs:      envStringList("TRUSTED_PROXY_CIDRS"),
		ClientIPHeader:         env("CLIENT_IP_HEADER", "CF-Connecting-IP"),
		OriginSecret:           env("ORIGIN_SHARED_SECRET", ""),
		SessionTTL:             durationValue("SESSION_TTL", 30*24*time.Hour),
		TokenTTL:               durationValue("TOKEN_TTL", 90*24*time.Hour),
		TurnstileSiteKey:       env("TURNSTILE_SITE_KEY", ""),
		TurnstileSecret:        env("TURNSTILE_SECRET", ""),
		TurnstileHostnames:     envStringList("TURNSTILE_HOSTNAMES"),
		CDNPurgeProvider:       strings.ToLower(env("CDN_PURGE_PROVIDER", "none")),
		CDNPurgeEndpoint:       env("CDN_PURGE_ENDPOINT", ""),
		CDNPurgeToken:          env("CDN_PURGE_TOKEN", ""),
		CDNZoneID:              env("CDN_ZONE_ID", ""),
		LogLevel:               env("LOG_LEVEL", "info"),
	}

	if len(parseErrs) > 0 {
		return nil, errors.Join(parseErrs...)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) Validate() error {
	var errs []error
	if c.IsProduction() {
		for name, raw := range map[string]string{"APP_BASE_URL": c.AppBaseURL, "PUBLIC_BASE_URL": c.PublicBaseURL} {
			if u, err := url.Parse(raw); err == nil && u.Scheme != "https" {
				errs = append(errs, fmt.Errorf("%s must use HTTPS in production", name))
			}
		}
		if len(c.OriginSecret) < 32 {
			errs = append(errs, errors.New("ORIGIN_SHARED_SECRET must contain at least 32 bytes in production"))
		}
	}
	if c.MediaSocket != "" && (!filepath.IsAbs(c.MediaSocket) || len(c.MediaSocket) > 100) {
		errs = append(errs, errors.New("MEDIA_SOCKET must be an absolute Unix socket path of at most 100 bytes"))
	}
	if err := c.validateTurnstile(); err != nil {
		errs = append(errs, err)
	}
	if c.AppEnv != "production" && c.AppEnv != "development" {
		errs = append(errs, fmt.Errorf("APP_ENV must be production or development, got %q", c.AppEnv))
	}
	if err := validHTTPURL(c.AppBaseURL); err != nil {
		errs = append(errs, fmt.Errorf("APP_BASE_URL: %w", err))
	} else if u, _ := url.Parse(c.AppBaseURL); (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		errs = append(errs, errors.New("APP_BASE_URL must not contain a path, query or fragment"))
	}
	if c.PublicBaseURL != "" {
		if err := validHTTPURL(c.PublicBaseURL); err != nil {
			errs = append(errs, fmt.Errorf("PUBLIC_BASE_URL: %w", err))
		} else if u, _ := url.Parse(c.PublicBaseURL); (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			errs = append(errs, errors.New("PUBLIC_BASE_URL must not contain a path, query or fragment"))
		}
	} else {
		errs = append(errs, errors.New("PUBLIC_BASE_URL is required (CDN image domain)"))
	}
	seenAliases := make(map[string]bool)
	if primary, err := url.Parse(c.PublicBaseURL); err == nil {
		seenAliases[NormalizeHostname(primary.Host)] = true
	}
	for i, raw := range c.PublicBaseAliases {
		alias := strings.TrimRight(strings.TrimSpace(raw), "/")
		if err := validHTTPURL(alias); err != nil {
			errs = append(errs, fmt.Errorf("PUBLIC_BASE_ALIASES: %w", err))
			continue
		}
		u, _ := url.Parse(alias)
		if u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			errs = append(errs, errors.New("PUBLIC_BASE_ALIASES must not contain a path, query or fragment"))
		}
		if c.IsProduction() && u.Scheme != "https" {
			errs = append(errs, errors.New("PUBLIC_BASE_ALIASES must use HTTPS in production"))
		}
		app, _ := url.Parse(c.AppBaseURL)
		if app != nil && NormalizeHostname(app.Host) == NormalizeHostname(u.Host) {
			errs = append(errs, errors.New("PUBLIC_BASE_ALIASES must not use the website host"))
		}
		alias = strings.ToLower(alias)
		if seenAliases[NormalizeHostname(u.Host)] {
			errs = append(errs, errors.New("PUBLIC_BASE_ALIASES contains a duplicate image origin"))
		}
		seenAliases[NormalizeHostname(u.Host)] = true
		c.PublicBaseAliases[i] = alias
	}
	if c.MaxUploadBytes <= 0 {
		errs = append(errs, errors.New("MAX_UPLOAD_BYTES must be positive"))
	}
	if c.MaxImagePixels <= 0 || c.MaxImageDimension <= 0 || int64(c.MaxImageDimension) > math.MaxInt32 {
		errs = append(errs, fmt.Errorf("MAX_IMAGE_PIXELS and MAX_IMAGE_DIMENSION must be positive (dimension <= %d)", math.MaxInt32))
	}
	if c.DefaultQuotaBytes <= 0 {
		errs = append(errs, errors.New("DEFAULT_QUOTA_BYTES must be positive"))
	}
	if c.SessionTTL <= 0 {
		errs = append(errs, errors.New("SESSION_TTL must be positive"))
	}
	if c.TokenTTL < 0 {
		errs = append(errs, errors.New("TOKEN_TTL must be non-negative"))
	}
	switch c.StorageDriver {
	case "s3":
		if c.S3Endpoint != "" {
			if err := validHTTPURL(c.S3Endpoint); err != nil {
				errs = append(errs, fmt.Errorf("S3_ENDPOINT: %w", err))
			} else if u, _ := url.Parse(c.S3Endpoint); c.IsProduction() && u.Scheme != "https" {
				errs = append(errs, errors.New("S3_ENDPOINT must use HTTPS in production"))
			}
		}
		if c.S3Bucket == "" || c.S3AccessKeyID == "" || c.S3SecretAccessKey == "" {
			errs = append(errs, errors.New("S3_BUCKET, S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY are required when STORAGE_DRIVER=s3"))
		}
	case "memory":
		// Used by tests and local demos; no credentials needed.
		if c.IsProduction() {
			errs = append(errs, errors.New("STORAGE_DRIVER=memory is only supported outside production"))
		}
	default:
		errs = append(errs, fmt.Errorf("STORAGE_DRIVER must be s3 or memory, got %q", c.StorageDriver))
	}
	if c.StorageEncryptionKey != "" {
		if _, err := secrets.DecodeKey(c.StorageEncryptionKey); err != nil {
			errs = append(errs, fmt.Errorf("STORAGE_ENCRYPTION_KEY: %w", err))
		}
	}
	switch c.CDNPurgeProvider {
	case "none", "":
	case "cloudflare":
		if c.CDNZoneID == "" || c.CDNPurgeToken == "" {
			errs = append(errs, errors.New("CDN_PURGE_PROVIDER=cloudflare requires CDN_ZONE_ID and CDN_PURGE_TOKEN"))
		} else if !validZoneID(c.CDNZoneID) {
			errs = append(errs, errors.New("CDN_ZONE_ID contains invalid characters"))
		}
	case "generic":
		if err := validHTTPURL(c.CDNPurgeEndpoint); err != nil {
			errs = append(errs, fmt.Errorf("CDN_PURGE_ENDPOINT: %w", err))
		} else if u, _ := url.Parse(c.CDNPurgeEndpoint); u.Fragment != "" || (c.IsProduction() && u.Scheme != "https") {
			errs = append(errs, errors.New("CDN_PURGE_ENDPOINT must have no fragment and use HTTPS in production"))
		}
		if c.CDNPurgeEndpoint == "" || c.CDNPurgeToken == "" {
			errs = append(errs, errors.New("CDN_PURGE_PROVIDER=generic requires CDN_PURGE_ENDPOINT and CDN_PURGE_TOKEN"))
		}
	default:
		errs = append(errs, fmt.Errorf("CDN_PURGE_PROVIDER must be none, cloudflare or generic, got %q", c.CDNPurgeProvider))
	}
	if c.BootstrapAdminEmail != "" && c.BootstrapAdminPassword == "" {
		errs = append(errs, errors.New("BOOTSTRAP_ADMIN_PASSWORD is required when BOOTSTRAP_ADMIN_EMAIL is set"))
	}
	if c.PublicContact != "" {
		addr, err := mail.ParseAddress(c.PublicContact)
		if err != nil || addr.Address != c.PublicContact {
			errs = append(errs, fmt.Errorf("CONTACT_EMAIL must be a single mailbox address, got %q", c.PublicContact))
		}
	}
	if c.TrustProxy && len(c.TrustedProxyCIDRs) == 0 {
		errs = append(errs, errors.New("TRUSTED_PROXY_CIDRS is required when TRUST_PROXY=true"))
	}
	for _, cidr := range c.TrustedProxyCIDRs {
		if _, err := parseTrustedPrefix(cidr); err != nil {
			errs = append(errs, fmt.Errorf("TRUSTED_PROXY_CIDRS invalid %q: %w", cidr, err))
		}
	}
	return errors.Join(errs...)
}

func validZoneID(id string) bool {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	return !strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-')
	})
}

func parseTrustedPrefix(raw string) (netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Prefix{}, fmt.Errorf("empty CIDR")
	}
	if strings.Contains(raw, "/") {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return netip.Prefix{}, err
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		return p, nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// IsTrustedProxy reports whether the direct peer is an allow-listed proxy.
func (c *Config) IsTrustedProxy(remoteIP netip.Addr) bool {
	if !remoteIP.IsValid() {
		return false
	}
	remoteIP = remoteIP.Unmap()
	for _, raw := range c.TrustedProxyCIDRs {
		if prefix, err := parseTrustedPrefix(raw); err == nil && prefix.Contains(remoteIP) {
			return true
		}
	}
	return false
}

func envStringList(key string) []string {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func (c *Config) SecureCookies() bool {
	return c.AppEnv == "production" || strings.HasPrefix(strings.ToLower(c.AppBaseURL), "https://")
}

func (c *Config) IsProduction() bool { return c.AppEnv == "production" }

// NormalizeHostname identifies an image-only host independently of the port,
// case and DNS root dot. A reverse proxy may preserve any of these spellings.
func NormalizeHostname(authority string) string {
	u := url.URL{Host: authority}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	return host
}

func validHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("must start with http:// or https://, got %q", raw)
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("missing host in %q", raw)
	}
	if u.User != nil {
		return fmt.Errorf("must not contain credentials in %q", raw)
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("port must be between 1 and 65535")
		}
	}
	return nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return def, fmt.Errorf("%s: invalid boolean: %w", key, err)
	}
	return b, nil
}

func envInt64(key string, def int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return def, fmt.Errorf("%s: invalid integer: %w", key, err)
	}
	return n, nil
}

func envDuration(key string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return def, fmt.Errorf("%s: invalid duration: %w", key, err)
	}
	return d, nil
}
