// Package server wires the HTTP API, the web UI and the CDN origin endpoint.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"fujipic/internal/bucket"
	"fujipic/internal/cdn"
	"fujipic/internal/config"
	"fujipic/internal/id"
	"fujipic/internal/model"
	"fujipic/internal/store"
	"fujipic/internal/upload"
	"fujipic/web"
)

const (
	sessionCookie = "fujipic_session"
	csrfCookie    = "fujipic_csrf"
	flashCookie   = "fujipic_flash"
)

type Server struct {
	cfg             *config.Config
	store           *store.Store
	buckets         *bucket.Registry
	uploads         *upload.Service
	purger          cdn.Purger
	log             *slog.Logger
	tmpl            *template.Template
	limiter         *limiter
	started         time.Time
	turnstileClient *http.Client
	uploadSlots     chan struct{}
	uploadMu        sync.Mutex
	uploadUsers     map[string]int
	readyMu         sync.Mutex
	readyAt         time.Time
	readyDB         bool
	readyStorage    bool
}

func New(cfg *config.Config, st *store.Store, buckets *bucket.Registry, up *upload.Service, purger cdn.Purger, log *slog.Logger) (*Server, error) {
	assetURLs := make(map[string]string)
	for _, name := range []string{"app.css", "app.js"} {
		body, err := web.FS.ReadFile("static/" + name)
		if err != nil {
			return nil, fmt.Errorf("read static asset: %w", err)
		}
		assetURLs[name] = fmt.Sprintf("/static/%s?v=%x", name, sha256.Sum256(body))
	}
	funcs := template.FuncMap{
		"jsonMessages": func(messages map[string]string) string {
			data, _ := json.Marshal(messages)
			return string(data)
		},
		"markdownFor": markdownFor,
		"assetURL":    func(name string) string { return assetURLs[name] },
		"formatBytes": formatBytes,
		"formatTime":  formatTime,
		"formatTimePtr": func(v *int64) string {
			if v == nil {
				return ""
			}
			return formatTime(*v)
		},
		"quotaMB": quotaMiB,
		"maxGB":   capacityGiB,
		"maskKey": func(s string) string {
			if len(s) <= 4 {
				return "…"
			}
			return s[:4] + "…"
		},
		"pct": quotaPercent,
	}
	tmpl, err := template.New("").Funcs(funcs).ParseFS(web.FS, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	return &Server{
		cfg:         cfg,
		store:       st,
		buckets:     buckets,
		uploads:     up,
		purger:      purger,
		log:         log,
		tmpl:        tmpl,
		limiter:     newLimiter(),
		uploadSlots: make(chan struct{}, 8),
		started:     time.Now(),
		turnstileClient: &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := s.routes()
	var h http.Handler = mux
	h = s.withRequestLimits(h)
	h = s.withAuth(h)
	h = s.withImageAlias(h)
	h = s.withOriginSecret(h)
	h = s.withLanguage(h)
	h = s.withSecurityHeaders(h)
	h = s.withRecovery(h)
	h = s.withAccessLog(h)
	h = s.withRequestID(h)
	return h
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)

	staticFS, _ := fs.Sub(web.FS, "static")
	staticHandler := http.FileServer(http.FS(staticFS))
	mux.Handle("GET /static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/static/")
		entry, err := fs.Stat(staticFS, name)
		if err != nil || entry.IsDir() {
			http.NotFound(w, r)
			return
		}
		// Shared, language-neutral assets can be cached by browsers and the CDN.
		w.Header().Set("Cache-Control", "public, max-age=604800")
		http.StripPrefix("/static/", staticHandler).ServeHTTP(w, r)
	}))

	mux.HandleFunc("GET /i/{key...}", s.handleImage)

	mux.HandleFunc("GET /{$}", s.handleRoot)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotFound, "not_found", "接口不存在", nil)
	})
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("GET /register", s.handleRegisterPage)
	mux.HandleFunc("POST /register", s.handleRegister)
	mux.HandleFunc("POST /logout", s.handleLogout)
	mux.HandleFunc("POST /language", s.handleLanguage)
	mux.HandleFunc("GET /dashboard", s.handleDashboard)
	mux.HandleFunc("POST /images/{id}/preview/retry", s.handlePreviewRetry)
	mux.HandleFunc("POST /upload", s.handleWebUpload)
	mux.HandleFunc("GET /settings", s.handleSettings)
	mux.HandleFunc("POST /settings/sessions/revoke-others", s.handleSessionRevoke)
	mux.HandleFunc("POST /settings/sessions/{id}/revoke", s.handleSessionRevoke)
	mux.HandleFunc("POST /settings/password", s.handlePasswordChange)
	mux.HandleFunc("POST /settings/tokens", s.handleTokenCreateWeb)
	mux.HandleFunc("POST /settings/tokens/{id}/delete", s.handleTokenDeleteWeb)
	mux.HandleFunc("GET /admin", s.handleAdmin)
	mux.HandleFunc("GET /admin/images", s.handleAdminImages)
	mux.HandleFunc("POST /admin/images/delete", s.handleAdminImagesDelete)
	mux.HandleFunc("POST /admin/images/{id}/delete", s.handleAdminImageDelete)
	mux.HandleFunc("POST /admin/users", s.handleAdminUserCreate)
	mux.HandleFunc("POST /admin/audit/clear", s.handleAdminAuditClear)
	mux.HandleFunc("POST /admin/buckets", s.handleAdminBucketCreate)
	mux.HandleFunc("POST /admin/buckets/{id}", s.handleAdminBucketUpdate)
	mux.HandleFunc("POST /admin/buckets/{id}/delete", s.handleAdminBucketDelete)
	mux.HandleFunc("POST /admin/users/{id}/status", s.handleAdminUserStatus)
	mux.HandleFunc("POST /admin/users/{id}/quota", s.handleAdminUserQuota)
	mux.HandleFunc("POST /admin/invites", s.handleAdminInvite)
	mux.HandleFunc("POST /admin/invites/{code}/delete", s.handleAdminInviteDelete)

	mux.HandleFunc("POST /api/v1/upload", s.handleAPIUpload)
	mux.HandleFunc("GET /api/v1/images", s.handleAPIListImages)
	mux.HandleFunc("GET /api/v1/images/{id}", s.handleAPIImage)
	mux.HandleFunc("DELETE /api/v1/images/{id}", s.handleAPIDeleteImage)
	mux.HandleFunc("GET /api/v1/me", s.handleAPIMe)
	mux.HandleFunc("GET /api/v1/tokens", s.handleAPITokens)
	mux.HandleFunc("POST /api/v1/tokens", s.handleAPITokenCreate)
	mux.HandleFunc("DELETE /api/v1/tokens/{id}", s.handleAPITokenDelete)

	return mux
}

// ---- context / auth ----

type ctxKey int

const (
	ctxAuth ctxKey = iota
	ctxRequestID
	ctxAccessLog
)

type accessLogIdentity struct{ userID string }

type authInfo struct {
	User      *model.User
	SessionID string
	Token     *model.APIToken
	ViaBearer bool
}

func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if skipAuth(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		info, err := s.authenticate(w, r)
		if err == nil && info != nil {
			if entry, ok := r.Context().Value(ctxAccessLog).(*accessLogIdentity); ok {
				entry.userID = info.User.ID
			}
			r = r.WithContext(context.WithValue(r.Context(), ctxAuth, info))
		}
		next.ServeHTTP(w, r)
	})
}

func skipAuth(path string) bool {
	return strings.HasPrefix(path, "/static/") ||
		strings.HasPrefix(path, "/i/") ||
		path == "/healthz" || path == "/readyz"
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (*authInfo, error) {
	if len(r.CookiesNamed(sessionCookie)) > 1 || len(r.CookiesNamed(csrfCookie)) > 1 {
		return nil, errors.New("ambiguous authentication cookies")
	}
	if h := r.Header.Get("Authorization"); h != "" {
		// RFC 7235 allows one or more spaces or tabs between the
		// case-insensitive auth-scheme and the token68 credentials.
		fields := strings.Fields(h)
		if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
			return nil, errors.New("unsupported authorization scheme")
		}
		raw := fields[1]
		user, token, err := s.store.TokenUser(r.Context(), id.Hash(raw))
		if err != nil {
			return nil, err
		}
		s.store.TouchToken(r.Context(), token.ID)
		return &authInfo{User: user, Token: token, ViaBearer: true}, nil
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, nil
	}
	user, sessionID, err := s.store.SessionUser(r.Context(), id.Hash(c.Value))
	if err != nil {
		return nil, err
	}
	if _, renewed := s.store.TouchSession(r.Context(), sessionID, s.cfg.SessionTTL); renewed {
		// Sliding sessions only work if the browser cookie is refreshed
		// alongside the database expiry.
		s.setSessionCookie(w, c.Value, int(s.cfg.SessionTTL/time.Second))
	}
	return &authInfo{User: user, SessionID: sessionID}, nil
}

func authFrom(r *http.Request) *authInfo {
	info, _ := r.Context().Value(ctxAuth).(*authInfo)
	return info
}

func userFrom(r *http.Request) *model.User {
	if info := authFrom(r); info != nil {
		return info.User
	}
	return nil
}

// webUserFrom is the web-console counterpart of userFrom. API Bearer
// credentials are machine credentials; they must not be treated as an
// interactive browser session for dashboard, settings or admin pages.
func webUserFrom(r *http.Request) *model.User {
	if info := authFrom(r); info != nil && !info.ViaBearer {
		return info.User
	}
	return nil
}

// requireWebUser gives web handlers a cookie-session-only authenticated
// user. Bearer tokens receive a direct 403 so the distinction is visible to
// non-browser callers and cannot be confused with missing login state.
func (s *Server) requireWebUser(w http.ResponseWriter, r *http.Request) *model.User {
	if info := authFrom(r); info != nil && info.ViaBearer {
		http.Error(w, "API tokens cannot access the web console", http.StatusForbidden)
		return nil
	}
	user := webUserFrom(r)
	if user == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return nil
	}
	return user
}

func (s *Server) createSession(ctx context.Context, w http.ResponseWriter, r *http.Request, userID string) error {
	raw := id.Random(32)
	now := time.Now()
	sess := &model.Session{
		ID:         id.New("ses"),
		UserID:     userID,
		TokenHash:  id.Hash(raw),
		IP:         s.clientIP(r),
		UserAgent:  truncate(r.UserAgent(), 300),
		CreatedAt:  now.Unix(),
		LastSeenAt: now.Unix(),
		ExpiresAt:  now.Add(s.cfg.SessionTTL).Unix(),
	}
	if err := s.store.CreateSession(ctx, sess); err != nil {
		return err
	}
	s.setSessionCookie(w, raw, int(s.cfg.SessionTTL/time.Second))
	// Entering the authenticated state is a privilege boundary: rotate CSRF
	// even if a client-supplied cookie already exists.
	s.rotateCSRF(w, r)
	return nil
}

// setSessionCookie writes the browser session cookie. maxAge is the number of
// seconds until the database session expires; renewal reissues the same token
// with a fresh lifetime.
func (s *Server) setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
}

func (s *Server) destroySession(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if info := authFrom(r); info != nil && info.SessionID != "" {
		_ = s.store.DeleteSession(ctx, info.SessionID)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: s.cfg.SecureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
	// The CSRF cookie is also retired at logout so a fixed value cannot live
	// on with the browser session.
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: s.cfg.SecureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}

// ---- CSRF ----

func (s *Server) ensureCSRF(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(csrfCookie); err == nil && len(r.CookiesNamed(csrfCookie)) == 1 && len(c.Value) >= 20 {
		return c.Value
	}
	return s.rotateCSRF(w, r)
}

func (s *Server) rotateCSRF(w http.ResponseWriter, r *http.Request) string {
	// Privilege transitions always replace the CSRF value, rather than
	// reusing a potentially fixed client-supplied cookie.
	token := id.Random(32)
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 3600,
	})
	return token
}

func (s *Server) validCSRFHeader(r *http.Request) bool {
	if len(r.CookiesNamed(csrfCookie)) != 1 {
		return false
	}
	c, err := r.Cookie(csrfCookie)
	if err != nil || c.Value == "" {
		return false
	}
	supplied := r.Header.Get("X-CSRF-Token")
	if supplied == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(supplied)) == 1
}

func (s *Server) validCSRF(r *http.Request) bool {
	if len(r.CookiesNamed(csrfCookie)) != 1 {
		return false
	}
	if !s.validOrigin(r) {
		return false
	}
	c, err := r.Cookie(csrfCookie)
	if err != nil || c.Value == "" {
		return false
	}
	// Header-based CSRF does not make a malformed/oversized form valid.
	// Parse before accepting the header so handlers never use partial values.
	if err := r.ParseForm(); err != nil {
		return false
	}
	if s.validCSRFHeader(r) {
		return true
	}
	// Do not let FormValue implicitly parse an unbounded multipart body.
	supplied := r.PostForm.Get("csrf")
	return supplied != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(supplied)) == 1
}

// validOrigin rejects cross-origin browser POSTs. Non-browser clients that
// omit Origin are still protected by the CSRF token. Origins are compared by
// scheme, host and effective port rather than by string: browsers omit
// default ports from the Origin header, so an APP_BASE_URL ending in :443 or
// :80 must still match the same-origin request.
func (s *Server) validOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	base, err := url.Parse(s.cfg.AppBaseURL)
	if err != nil {
		return false
	}
	got, err := url.Parse(origin)
	if err != nil || got.Host == "" {
		return false
	}
	return strings.EqualFold(got.Scheme, base.Scheme) &&
		strings.EqualFold(got.Hostname(), base.Hostname()) &&
		effectivePort(got) == effectivePort(base)
}

// tokenExpiry accepts validated days: -1 never expires, 0 uses TOKEN_TTL,
// and a positive value sets an explicit lifetime.
func (s *Server) tokenExpiry(days int) *int64 {
	if days == -1 {
		return nil
	}
	now := time.Now()
	if days > 0 {
		v := now.Add(time.Duration(days) * 24 * time.Hour).Unix()
		return &v
	}
	if s.cfg.TokenTTL > 0 {
		v := now.Add(s.cfg.TokenTTL).Unix()
		return &v
	}
	return nil
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// maxRequestBytes adds multipart framing overhead to the image size limit.
// The addition saturates at math.MaxInt64 so an operator-configured limit
// near the integer maximum cannot wrap into a negative MaxBytesReader limit.
func maxRequestBytes(limit int64) int64 {
	const overhead = 1 << 20
	if limit > math.MaxInt64-overhead {
		return math.MaxInt64
	}
	return limit + overhead
}

// ---- flash messages ----

func (s *Server) setFlash(w http.ResponseWriter, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name:     flashCookie,
		Value:    base64.RawURLEncoding.EncodeToString([]byte(msg)),
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies(),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   120,
	})
}

func (s *Server) popFlash(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(flashCookie)
	if err != nil || c.Value == "" {
		return ""
	}
	http.SetCookie(w, &http.Cookie{
		Name: flashCookie, Value: "", Path: "/", HttpOnly: true,
		Secure: s.cfg.SecureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return ""
	}
	return string(raw)
}

// ---- middleware ----

func (s *Server) withRequestLimits(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user := userFrom(r); user != nil {
			family, limit := "", 0
			switch {
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/images/"):
				family, limit = "delete", 60
			case strings.HasPrefix(r.URL.Path, "/settings/tokens"), strings.HasPrefix(r.URL.Path, "/settings/sessions"), strings.HasPrefix(r.URL.Path, "/api/v1/tokens"):
				family, limit = "credentials", 30
			case r.Method == http.MethodGet && (r.URL.Path == "/dashboard" || strings.HasPrefix(r.URL.Path, "/admin")):
				family, limit = "pages", 120
			}
			if limit > 0 && !s.limiter.allow(family+":"+user.ID, limit, time.Minute) {
				tooManyFor(w, r, 60)
				return
			}
		}
		if r.Method == http.MethodPost && r.URL.Path != "/upload" && r.URL.Path != "/api/v1/upload" {
			limit := int64(64 << 10)
			if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/admin/images/delete" {
				limit = 1 << 20
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			if r.ContentLength > limit {
				if isAPIRequest(r) {
					writeAPIError(w, http.StatusRequestEntityTooLarge, "body_too_large", "请求体过大", nil)
				} else {
					localizedError(w, "请求体过大", http.StatusRequestEntityTooLarge)
				}
				return
			}
			if !strings.HasPrefix(r.URL.Path, "/api/") {
				mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if mediaType != "application/x-www-form-urlencoded" && (r.ContentLength != 0 || mediaType != "") {
					localizedError(w, "表单格式不正确", http.StatusUnsupportedMediaType)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isAPIRequest(r *http.Request) bool {
	return r == nil || r.URL == nil || strings.HasPrefix(r.URL.Path, "/api/")
}

// Reserve before multipart parsing as well as image processing, and never
// wait with an unconsumed upload body while every processing slot is occupied.
func (s *Server) acquireUpload(w http.ResponseWriter) bool {
	return s.acquireUploadFor(w, nil)
}

func (s *Server) acquireUploadFor(w http.ResponseWriter, r *http.Request) bool {
	select {
	case s.uploadSlots <- struct{}{}:
		if !uploadSpaceAvailable(s.cfg.TmpDir, s.cfg.MaxUploadBytes) || !uploadSpaceAvailable(os.TempDir(), s.cfg.MaxUploadBytes) {
			<-s.uploadSlots
			if isAPIRequest(r) {
				writeAPIError(w, http.StatusServiceUnavailable, "temporary_storage_full", "临时存储空间不足，请稍后重试", nil)
			} else {
				localizedError(w, "临时存储空间不足，请稍后重试", http.StatusServiceUnavailable)
			}
			return false
		}
		return true
	default:
		w.Header().Set("Retry-After", "5")
		if isAPIRequest(r) {
			writeAPIError(w, http.StatusServiceUnavailable, "upload_busy", "上传繁忙，请稍后重试", nil)
		} else {
			localizedError(w, "上传繁忙，请稍后重试", http.StatusServiceUnavailable)
		}
		return false
	}
}

func (s *Server) acquireUserUpload(w http.ResponseWriter, userID string) (func(), bool) {
	return s.acquireUserUploadFor(w, nil, userID)
}

func (s *Server) acquireUserUploadFor(w http.ResponseWriter, r *http.Request, userID string) (func(), bool) {
	s.uploadMu.Lock()
	if s.uploadUsers == nil {
		s.uploadUsers = make(map[string]int)
	}
	if s.uploadUsers[userID] >= 2 {
		s.uploadMu.Unlock()
		tooManyFor(w, r, 5)
		return nil, false
	}
	s.uploadUsers[userID]++
	s.uploadMu.Unlock()
	releaseUser := func() {
		s.uploadMu.Lock()
		defer s.uploadMu.Unlock()
		s.uploadUsers[userID]--
		if s.uploadUsers[userID] == 0 {
			delete(s.uploadUsers, userID)
		}
	}
	if !s.acquireUploadFor(w, r) {
		releaseUser()
		return nil, false
	}
	return func() { <-s.uploadSlots; releaseUser() }, true
}

func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic recovered", "err", rec, "path", r.URL.Path, "stack", string(debug.Stack()))
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func validRequestID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get("X-Request-ID")
		if !validRequestID(requestID) {
			requestID = id.Random(12)
		}
		w.Header().Set("X-Request-ID", requestID)
		r = r.WithContext(context.WithValue(r.Context(), ctxRequestID, requestID))
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// HSTS applies whenever the public site is HTTPS (production enables
		// Secure cookies under the same condition). Local HTTP dev is exempt
		// so localhost development is never locked into https.
		if s.cfg.SecureCookies() {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		if strings.HasPrefix(r.URL.Path, "/i/") {
			h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		} else {
			h.Set("Cross-Origin-Resource-Policy", "same-origin")
			challengeSource := ""
			if s.cfg.TurnstileEnabled() && (r.URL.Path == "/login" || r.URL.Path == "/register") {
				challengeSource = " https://challenges.cloudflare.com"
			}
			h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: data:; style-src 'self'; script-src 'self'"+challengeSource+"; connect-src 'self'"+challengeSource+"; frame-src 'self'"+challengeSource+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withOriginSecret(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.OriginSecret == "" || r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get("X-Origin-Secret")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.OriginSecret)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity := &accessLogIdentity{}
		r = r.WithContext(context.WithValue(r.Context(), ctxAccessLog, identity))
		start := time.Now()
		rw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)
		userID := identity.userID
		if info := authFrom(r); info != nil && info.User != nil {
			userID = info.User.ID
		}
		s.log.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"user_id", userID,
			"ip", s.clientIP(r),
			"request_id", requestIDFrom(r),
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

// WriteHeader records only the first status line. net/http ignores later
// WriteHeader calls (and logs "superfluous WriteHeader"), so recording the
// last one would make the access log disagree with what clients received.
func (w *statusWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.wrote = true
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush lets http.ResponseController stream responses through this wrapper.
func (w *statusWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap exposes the underlying ResponseWriter to http.ResponseController.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func requestIDFrom(r *http.Request) string {
	v, _ := r.Context().Value(ctxRequestID).(string)
	return v
}

func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	remoteIP, parseErr := netip.ParseAddr(strings.TrimSpace(host))
	if parseErr == nil {
		remoteIP = remoteIP.Unmap()
	}
	if parseErr == nil && s.cfg.TrustProxy && s.cfg.ClientIPHeader != "" && s.cfg.IsTrustedProxy(remoteIP) {
		var parts []string
		for _, v := range r.Header.Values(s.cfg.ClientIPHeader) {
			for _, part := range strings.Split(v, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
		}
		if len(parts) > 0 {
			// Proxies append the peer address they observed, so walk from the
			// nearest hop outward and take the first address the trusted chain
			// can vouch for. Taking the leftmost entry would let a client
			// spoof its address on proxies that preserve incoming values.
			for i := len(parts) - 1; i >= 0; i-- {
				ip, err := netip.ParseAddr(parts[i])
				if err != nil {
					continue
				}
				ip = ip.Unmap()
				if !s.cfg.IsTrustedProxy(ip) {
					return ip.String()
				}
			}
			// Every hop is trusted (for example a private-network client);
			// report the original address at the left of the chain.
			for _, candidate := range parts {
				if ip, err := netip.ParseAddr(candidate); err == nil {
					return ip.Unmap().String()
				}
			}
		}
	}
	if parseErr == nil {
		return remoteIP.String()
	}
	return truncate(host, 100)
}

// Group IPv6 authentication budgets by /64 while retaining exact audit IPs.
func rateIP(raw string) string {
	if ip, err := netip.ParseAddr(raw); err == nil {
		ip = ip.Unmap()
		if ip.Is6() {
			return netip.PrefixFrom(ip, 64).Masked().String()
		}
		return ip.String()
	}
	return raw
}

// ---- rendering ----

type pageData struct {
	Language         string
	LanguageChoice   string
	LanguageReturn   string
	Messages         map[string]string
	Title            string
	User             *model.User
	CSRF             string
	Flash            string
	Error            string
	Email            string
	Invite           string
	OpenRegistration bool
	AppBaseURL       string
	MaxUploadBytes   int64
	Images           []imageView
	AdminImages      []adminImageView
	ImageFilter      adminImageFilterView
	PreviousPage     int
	NextPage         int
	ImageCount       int
	QuotaPercent     int
	Tokens           []model.APIToken
	Sessions         []model.Session
	CurrentSessionID string
	NewToken         string
	Buckets          []model.StorageBucket
	BucketEncryption bool
	Stats            store.Stats
	Users            []store.UserWithCount
	Invites          []model.Invite
	Audit            []model.AuditLog
	NewInvite        string
	Contact          string
	TurnstileSiteKey string
	TurnstileAction  string
}

type imageView struct {
	mediaView
	AlternateURLs []string
	model.Image
	URL      string
	Name     string
	Markdown string
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data pageData) {
	s.renderStatus(w, r, http.StatusOK, name, data)
}

func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, name string, data pageData) {
	if status == 0 {
		status = http.StatusOK
	}
	data.Language = responseLanguage(w)
	data.LanguageChoice = manualLanguage(r)
	if data.LanguageChoice == "" {
		data.LanguageChoice = "auto"
	}
	data.LanguageReturn = languageReturnURL(r.URL.RequestURI())
	data.Messages = clientMessages(data.Language)
	data.Title = data.T(data.Title)
	data.Error = data.T(data.Error)
	if data.User == nil {
		data.User = webUserFrom(r)
	}
	data.AppBaseURL = s.cfg.AppBaseURL
	data.MaxUploadBytes = s.cfg.MaxUploadBytes
	data.Contact = s.cfg.PublicContact
	if s.cfg.TurnstileEnabled() && (name == "login" || name == "register") {
		data.TurnstileSiteKey = s.cfg.TurnstileSiteKey
		data.TurnstileAction = "login"
		if name == "register" {
			data.TurnstileAction = "signup"
		}
	}
	if data.CSRF == "" {
		data.CSRF = s.ensureCSRF(w, r)
	}
	if data.Flash == "" {
		data.Flash = s.popFlash(w, r)
	}
	data.Flash = data.T(data.Flash)
	var buf strings.Builder
	if err := s.tmpl.ExecuteTemplate(&buf, name+".html", data); err != nil {
		w.Header().Del("Set-Cookie")
		s.log.Error("render template", "template", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(buf.String()))
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details any    `json:"details,omitempty"`
	} `json:"error"`
}

func writeAPIError(w http.ResponseWriter, status int, code, message string, details any) {
	var e apiError
	e.Error.Code = code
	e.Error.Message = translate(responseLanguage(w), message)
	e.Error.Details = details
	writeJSON(w, status, e)
}

// exactUnit formats n bytes as an exact decimal number of unit bytes. Because
// n/unit is a rational whose denominator is a power of two, it always has a
// finite decimal expansion of at most 30 fractional digits. Rendering the exact
// value means an admin form round-trips capacities above float64's 53-bit
// integer range without drifting, and tiny positive values stay nonzero.
func exactUnit(n, unit int64) string {
	if n <= 0 {
		return "0"
	}
	raw := new(big.Rat).SetFrac64(n, unit).FloatString(30)
	if i := strings.IndexByte(raw, '.'); i >= 0 {
		raw = strings.TrimSuffix(strings.TrimRight(raw, "0"), ".")
	}
	return raw
}

// capacityGiB formats a byte capacity as an exact GiB decimal for the admin
// form. A positive capacity below 0.0005 GiB stays nonzero and cannot silently
// become unlimited when the form is saved.
func capacityGiB(n int64) string { return exactUnit(n, int64(1)<<30) }

// quotaMiB formats a byte quota as an exact MiB decimal for the admin form.
// DEFAULT_QUOTA_BYTES may not be MiB-aligned; truncating it here would silently
// shrink the user's quota the next time an admin saves the form unchanged.
func quotaMiB(n int64) string { return exactUnit(n, int64(1)<<20) }

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for n/div >= unit && exp < 4 {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

func formatTime(ts int64) string {
	return time.Unix(ts, 0).Local().Format("2006-01-02 15:04")
}

func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// ---- rate limiter ----

type limiter struct {
	mu       sync.Mutex
	families map[string]*limitFamily
}

const maxLimitKeys = 16384

type limitFamily struct {
	entries       map[[32]byte]limitEntry
	nextCleanup   time.Time
	nextFullSweep time.Time
}

type limitEntry struct {
	reset time.Time
	count int
}

func newLimiter() *limiter {
	return &limiter{families: make(map[string]*limitFamily)}
}

func sweepExpiredLocked(f *limitFamily, now time.Time) time.Time {
	var minReset time.Time
	for k, entry := range f.entries {
		if !now.Before(entry.reset) {
			delete(f.entries, k)
		} else if minReset.IsZero() || entry.reset.Before(minReset) {
			minReset = entry.reset
		}
	}
	return minReset
}

func (l *limiter) allow(key string, limit int, window time.Duration) bool {
	// Exact fixed-size fingerprints isolate budgets instead of folding them into
	// 4096 counters. Bound each policy independently; never evict live budgets
	// (which would allow churn to reset limits). Families are code constants.
	family, _, _ := strings.Cut(key, ":")
	family = fmt.Sprintf("%s/%d/%d", family, limit, window)
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.families[family]
	if f == nil {
		f = &limitFamily{entries: make(map[[32]byte]limitEntry)}
		l.families[family] = f
	}
	if !now.Before(f.nextCleanup) {
		sweepExpiredLocked(f, now)
		f.nextCleanup = now.Add(time.Minute)
	}
	fingerprint := sha256.Sum256([]byte(key))
	e, exists := f.entries[fingerprint]
	if !exists || !now.Before(e.reset) {
		if !exists && len(f.entries) >= maxLimitKeys {
			if !now.Before(f.nextFullSweep) {
				minReset := sweepExpiredLocked(f, now)
				f.nextCleanup = now.Add(time.Minute)
				if len(f.entries) >= maxLimitKeys {
					next := now.Add(time.Second)
					if !minReset.IsZero() && minReset.After(now) && minReset.Before(next) {
						next = minReset
					}
					f.nextFullSweep = next
				}
			}
			if len(f.entries) >= maxLimitKeys {
				return false
			}
		}
		f.entries[fingerprint] = limitEntry{reset: now.Add(window), count: 1}
		return true
	}
	if e.count >= limit {
		return false
	}
	e.count++
	f.entries[fingerprint] = e
	return true
}

func tooMany(w http.ResponseWriter, retryAfter int) {
	tooManyFor(w, nil, retryAfter)
}

func tooManyFor(w http.ResponseWriter, r *http.Request, retryAfter int) {
	w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
	if isAPIRequest(r) {
		writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "请求过于频繁，请稍后再试", nil)
		return
	}
	localizedError(w, "请求过于频繁，请稍后再试", http.StatusTooManyRequests)
}
