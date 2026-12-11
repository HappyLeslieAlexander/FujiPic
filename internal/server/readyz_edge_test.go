package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"fujipic/internal/bucket"
	"fujipic/internal/db"
	"fujipic/internal/storage"
	"fujipic/internal/store"
)

func TestReadyzHTTPDegradedAnd10sFailureCache(t *testing.T) {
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
		fn: func(context.Context) error {
			calls.Add(1)
			return errors.New("bucket unreachable")
		},
	}
	buckets, err := bucket.NewRegistry(st, obj, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: st, buckets: buckets}

	// Serve over a real httptest server using the Server mux route for /readyz.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// 1. Storage failure -> 503 degraded {"status":"degraded","db":true,"storage":false}.
	for i := range 2 {
		resp, err := http.Get(ts.URL + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Status  string `json:"status"`
			DB      bool   `json:"db"`
			Storage bool   `json:"storage"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if decErr != nil {
			t.Fatal(decErr)
		}
		if resp.StatusCode != http.StatusServiceUnavailable || payload.Status != "degraded" || !payload.DB || payload.Storage {
			t.Fatalf("call %d: status=%d payload=%+v", i+1, resp.StatusCode, payload)
		}
	}
	// Failure is cached for 10s, so the second probe does not re-hit storage.Health.
	if got := calls.Load(); got != 1 {
		t.Fatalf("storage health calls = %d, want 1 (10s failure caching)", got)
	}

	// 2. Expire readyAt and close DB -> both db=false and storage=false.
	s.readyMu.Lock()
	s.readyAt = time.Now().Add(-11 * time.Second)
	s.readyMu.Unlock()
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(ts.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Status  string `json:"status"`
		DB      bool   `json:"db"`
		Storage bool   `json:"storage"`
	}
	decErr := json.NewDecoder(resp.Body).Decode(&payload)
	resp.Body.Close()
	if decErr != nil {
		t.Fatal(decErr)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || payload.Status != "degraded" || payload.DB || payload.Storage {
		t.Fatalf("closed db: status=%d payload=%+v", resp.StatusCode, payload)
	}
}
