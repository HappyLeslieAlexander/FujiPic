package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fujipic/internal/bucket"
	"fujipic/internal/config"
	"fujipic/internal/db"
	"fujipic/internal/storage"
	"fujipic/internal/store"
)

func TestLimiterSweepsExpiredEntriesWhenTableFullWithoutResettingLiveBudgets(t *testing.T) {
	t.Parallel()
	l := newLimiter()
	now := time.Now()
	const half = maxLimitKeys / 2

	for i := 0; i < half; i++ {
		if !l.allow(fmt.Sprintf("login:expired-%d", i), 1, time.Minute) {
			t.Fatalf("expired seed %d rejected", i)
		}
		if !l.allow(fmt.Sprintf("login:live-%d", i), 1, time.Minute) {
			t.Fatalf("live seed %d rejected", i)
		}
	}

	l.mu.Lock()
	f := l.families[fmt.Sprintf("login/1/%d", time.Minute)]
	if len(f.entries) != maxLimitKeys {
		l.mu.Unlock()
		t.Fatalf("entries=%d want=%d", len(f.entries), maxLimitKeys)
	}
	f.nextCleanup = now.Add(time.Minute)
	for i := 0; i < half; i++ {
		// Force half of the entries to be expired while keeping nextCleanup in the future.
		fp := sha256.Sum256([]byte(fmt.Sprintf("login:expired-%d", i)))
		entry := f.entries[fp]
		entry.reset = now.Add(-time.Second)
		f.entries[fp] = entry
	}
	l.mu.Unlock()

	if !l.allow("login:new-legit", 1, time.Minute) {
		t.Fatal("new key rejected despite expired entries available to sweep")
	}
	if l.allow("login:live-0", 1, time.Minute) {
		t.Fatal("live budget was evicted or reset during full-table sweep")
	}

	// Refill back to maxLimitKeys with exclusively live entries; overflow must still fail closed.
	for i := 0; i < half-1; i++ {
		if !l.allow(fmt.Sprintf("login:refill-%d", i), 1, time.Minute) {
			t.Fatalf("refill %d rejected", i)
		}
	}
	if l.allow("login:still-full-1", 1, time.Minute) {
		t.Fatal("overflow key allowed when table is genuinely full of live entries")
	}
	if l.allow("login:still-full-2", 1, time.Minute) {
		t.Fatal("throttled second overflow key allowed when table is full")
	}
	if l.allow("login:live-0", 1, time.Minute) {
		t.Fatal("live budget evicted under live saturation")
	}
}

func TestLimiterFullTableSweepConcurrentRace(t *testing.T) {
	t.Parallel()
	l := newLimiter()
	for i := 0; i < maxLimitKeys; i++ {
		if !l.allow(fmt.Sprintf("login:init-%d", i), 1, 20*time.Millisecond) {
			t.Fatalf("init %d rejected", i)
		}
	}
	// Keep nextCleanup well in the future so concurrent callers must rely on on-demand sweep.
	l.mu.Lock()
	f := l.families[fmt.Sprintf("login/1/%d", 20*time.Millisecond)]
	f.nextCleanup = time.Now().Add(time.Minute)
	l.mu.Unlock()

	time.Sleep(35 * time.Millisecond)

	var wg sync.WaitGroup
	var allowed atomic.Int32
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if l.allow(fmt.Sprintf("login:race-%d-%d", id, j), 1, time.Minute) {
					allowed.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	if allowed.Load() == 0 {
		t.Fatal("expected concurrent keys after expiration to be admitted")
	}
}

type mockHealthStore struct {
	storage.Store
	fn func(context.Context) error
}

func (m *mockHealthStore) Health(ctx context.Context) error { return m.fn(ctx) }

func TestReadyzDecouplesClientCancellationAndDoesNotCacheCanceled(t *testing.T) {
	t.Parallel()
	database, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st := store.New(database)

	var calls atomic.Int32
	var sawCanceled atomic.Bool
	obj := &mockHealthStore{
		Store: storage.NewMemory(),
		fn: func(ctx context.Context) error {
			n := calls.Add(1)
			if ctx.Err() != nil {
				sawCanceled.Store(true)
			}
			if n == 1 {
				// Simulate a backend/probe returning context.Canceled.
				return context.Canceled
			}
			return nil
		},
	}
	buckets, err := bucket.NewRegistry(st, obj, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: st, buckets: buckets}

	// First request has an already-canceled client context AND gets context.Canceled from Health.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	r1 := httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(canceledCtx)
	w1 := httptest.NewRecorder()
	s.handleReadyz(w1, r1)
	if w1.Code != http.StatusServiceUnavailable {
		t.Fatalf("first status=%d want=503", w1.Code)
	}
	if sawCanceled.Load() {
		t.Fatal("probe context inherited client cancellation")
	}

	// Because the first probe failed with context.Canceled, it must NOT be cached for 10s.
	r2 := httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(canceledCtx)
	w2 := httptest.NewRecorder()
	s.handleReadyz(w2, r2)
	if w2.Code != http.StatusOK {
		t.Fatalf("second status=%d want=200 (canceled result must not poison cache)", w2.Code)
	}
	if calls.Load() != 2 {
		t.Fatalf("health calls=%d want=2", calls.Load())
	}

	// Third call within 10s must use the cached healthy result.
	w3 := httptest.NewRecorder()
	s.handleReadyz(w3, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w3.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("third status=%d calls=%d want=200/2", w3.Code, calls.Load())
	}
}

func TestReadyzConcurrentCanceledRequestsRace(t *testing.T) {
	t.Parallel()
	database, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st := store.New(database)
	var calls atomic.Int32
	obj := &mockHealthStore{
		Store: storage.NewMemory(),
		fn: func(ctx context.Context) error {
			calls.Add(1)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			time.Sleep(5 * time.Millisecond)
			return nil
		},
	}
	buckets, err := bucket.NewRegistry(st, obj, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: st, buckets: buckets}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			if i%2 == 0 {
				cancel()
			} else {
				defer cancel()
			}
			w := httptest.NewRecorder()
			s.handleReadyz(w, httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(ctx))
			if w.Code != http.StatusOK {
				t.Errorf("status=%d want=200", w.Code)
			}
		}(i)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("calls=%d want=1", calls.Load())
	}
}

func TestWithRequestIDSanitization(t *testing.T) {
	t.Parallel()
	s := &Server{}
	maxValid := strings.Repeat("a", 128)
	for _, valid := range []string{"req_123.abc-XYZ", "A", maxValid} {
		var gotCtx string
		h := s.withRequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			gotCtx = requestIDFrom(r)
		}))
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Request-ID", valid)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Header().Get("X-Request-ID"); got != valid || gotCtx != valid {
			t.Fatalf("valid %q: header=%q ctx=%q", valid, got, gotCtx)
		}
	}

	tooLong := strings.Repeat("a", 129)
	for _, invalid := range []string{"", tooLong, "bad id", "bad/id", "bad\"quote", "bad;semi", "请求", "bad<tag>"} {
		var gotCtx string
		h := s.withRequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			gotCtx = requestIDFrom(r)
		}))
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if invalid != "" {
			r.Header.Set("X-Request-ID", invalid)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		got := w.Header().Get("X-Request-ID")
		if got == invalid || !validRequestID(got) || gotCtx != got {
			t.Fatalf("invalid %q was not replaced safely: got=%q ctx=%q", invalid, got, gotCtx)
		}
	}
}

func TestUploadAdmissionErrorFormats(t *testing.T) {
	t.Parallel()
	s := &Server{
		cfg:         &config.Config{TmpDir: t.TempDir(), MaxUploadBytes: 1 << 20},
		uploadSlots: make(chan struct{}, 2),
		log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	// API compatibility wrappers (r == nil) still return JSON.
	rel1, ok := s.acquireUserUpload(httptest.NewRecorder(), "u1")
	if !ok {
		t.Fatal("first slot failed")
	}
	defer rel1()
	rel2, ok := s.acquireUserUpload(httptest.NewRecorder(), "u1")
	if !ok {
		t.Fatal("second slot failed")
	}
	defer rel2()

	wAPIRate := httptest.NewRecorder()
	if _, ok := s.acquireUserUpload(wAPIRate, "u1"); ok {
		t.Fatal("third concurrent upload allowed")
	}
	if wAPIRate.Code != http.StatusTooManyRequests || wAPIRate.Header().Get("Retry-After") != "5" {
		t.Fatalf("api rate status=%d retry=%q", wAPIRate.Code, wAPIRate.Header().Get("Retry-After"))
	}
	if ct := wAPIRate.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("expected JSON content-type, got %q", ct)
	}

	// Web request (/upload) returns localized plain text, NOT JSON, preserving 429 + Retry-After.
	wWebRate := httptest.NewRecorder()
	wWebRate.Header().Set("Content-Language", "en")
	webReq := httptest.NewRequest(http.MethodPost, "/upload", nil)
	if _, ok := s.acquireUserUploadFor(wWebRate, webReq, "u1"); ok {
		t.Fatal("web third concurrent upload allowed")
	}
	if wWebRate.Code != http.StatusTooManyRequests || wWebRate.Header().Get("Retry-After") != "5" {
		t.Fatalf("web rate status=%d retry=%q", wWebRate.Code, wWebRate.Header().Get("Retry-After"))
	}
	if ct := wWebRate.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("expected text/plain on web /upload, got %q", ct)
	}
	if json.Valid(wWebRate.Body.Bytes()) {
		t.Fatalf("web /upload returned JSON body: %s", wWebRate.Body.String())
	}

	// Global slots exhausted on web /upload returns text/plain 503 + Retry-After: 5.
	wWebBusy := httptest.NewRecorder()
	wWebBusy.Header().Set("Content-Language", "en")
	if s.acquireUploadFor(wWebBusy, webReq) {
		t.Fatal("expected busy rejection when global slots full")
	}
	if wWebBusy.Code != http.StatusServiceUnavailable || wWebBusy.Header().Get("Retry-After") != "5" {
		t.Fatalf("web busy status=%d retry=%q", wWebBusy.Code, wWebBusy.Header().Get("Retry-After"))
	}
	if ct := wWebBusy.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("expected text/plain on busy web /upload, got %q", ct)
	}
	if errors.Is(context.Canceled, context.DeadlineExceeded) {
		t.Fatal("unreachable")
	}
}
