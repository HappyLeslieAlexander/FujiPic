package storage

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 is a deliberately small HTTP double for the slice of the S3 API used
// by this adapter. It is not a network service: it records objects in memory and requires
// an Authorization header so anonymous access is visibly separate from the
// signed adapter calls.
type fakeS3 struct {
	mu       sync.Mutex
	bucket   string
	access   string
	secret   string
	objects  map[string]*fakeS3Object
	verified int
}

type fakeS3Object struct {
	body        []byte
	contentType string
	etag        string
	modified    time.Time
}

func newFakeS3(t *testing.T, bucket string) (*fakeS3, *httptest.Server) {
	t.Helper()
	s := &fakeS3{
		bucket:  bucket,
		access:  "test-access",
		secret:  "test-secret",
		objects: make(map[string]*fakeS3Object),
	}
	ts := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(ts.Close)
	return s, ts
}

func (f *fakeS3) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(path, "/", 2)
	if parts[0] != f.bucket {
		writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket does not exist")
		return
	}

	if r.Header.Get("Authorization") == "" {
		writeFakeS3Error(w, http.StatusForbidden, "AccessDenied", "anonymous access is denied")
		return
	}
	f.verified++

	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}

	switch {
	case key == "" && r.Method == http.MethodHead:
		w.WriteHeader(http.StatusOK)
	case key == "" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>`+f.bucket+`</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
	case r.Method == http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeFakeS3Error(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		sum := md5.Sum(body)
		f.mu.Lock()
		f.objects[key] = &fakeS3Object{
			body:        body,
			contentType: r.Header.Get("Content-Type"),
			etag:        `"` + hex.EncodeToString(sum[:]) + `"`,
			modified:    time.Now().UTC(),
		}
		f.mu.Unlock()
		w.Header().Set("ETag", f.objects[key].etag)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		obj := f.object(key)
		if obj == nil {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchKey", "object does not exist")
			return
		}
		f.writeObjectHeaders(w, obj)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet:
		obj := f.object(key)
		if obj == nil {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchKey", "object does not exist")
			return
		}
		if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
			var start, end int64
			if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil || start >= int64(len(obj.body)) {
				writeFakeS3Error(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "range not satisfiable")
				return
			}
		}
		f.writeObjectHeaders(w, obj)
		_, _ = w.Write(obj.body)
	case r.Method == http.MethodDelete:
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		writeFakeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported method")
	}
}

func (f *fakeS3) object(key string) *fakeS3Object {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects[key]
}

func (f *fakeS3) writeObjectHeaders(w http.ResponseWriter, obj *fakeS3Object) {
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Last-Modified", obj.modified.Format(http.TimeFormat))
	w.Header().Set("Content-Length", strings.TrimSpace(intToString(int64(len(obj.body)))))
}

func writeFakeS3Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>`+message+`</Message></Error>`)
}

func intToString(n int64) string {
	if n == 0 {
		return "0"
	}
	digits := make([]byte, 0, 20)
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func TestS3AdapterAgainstFakePrivateBucket(t *testing.T) {
	ctx := context.Background()
	fake, ts := newFakeS3(t, "private-bucket")
	store, err := NewS3(ctx, S3Options{
		Endpoint:        ts.URL,
		Region:          "us-east-1",
		Bucket:          "private-bucket",
		AccessKeyID:     fake.access,
		SecretAccessKey: fake.secret,
		ForcePathStyle:  true,
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}

	if err := store.Health(ctx); err != nil {
		t.Fatalf("Health: %v", err)
	}

	key := "i/2026/11/test.png"
	body := strings.NewReader("fake image bytes")
	if err := store.Put(ctx, key, body, int64(len("fake image bytes")), "image/png"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	head, err := store.Head(ctx, key)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head.Size != int64(len("fake image bytes")) || head.ContentType != "image/png" || head.ETag == "" {
		t.Fatalf("unexpected Head metadata: %+v", head)
	}

	got, err := store.Get(ctx, key, "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	gotBody, err := io.ReadAll(got.Body)
	got.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(gotBody) != "fake image bytes" || got.ContentType != "image/png" || got.Size != int64(len(gotBody)) {
		t.Fatalf("unexpected Get result: body=%q metadata=%+v", gotBody, got)
	}

	anonResp, err := http.Get(ts.URL + "/private-bucket/" + key)
	if err != nil {
		t.Fatalf("anonymous probe: %v", err)
	}
	_, _ = io.Copy(io.Discard, anonResp.Body)
	anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusForbidden {
		t.Fatalf("anonymous Get status = %d, want 403", anonResp.StatusCode)
	}

	invalidRange, err := store.Get(ctx, key, "bytes=999999-1000000")
	if err != nil {
		t.Fatalf("invalid range should be represented as a 416 object, got error %v", err)
	}
	invalidRange.Body.Close()
	if invalidRange.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range status = %d, want 416", invalidRange.StatusCode)
	}

	if fake.verified == 0 {
		t.Fatal("fake S3 received no signed adapter request")
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, key, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted Get error = %v, want ErrNotFound", err)
	}
}

func TestMissingBucketIsNotMissingObject(t *testing.T) {
	_, ts := newFakeS3(t, "existing-bucket")
	s, err := NewS3(context.Background(), S3Options{
		Endpoint: ts.URL, Region: "us-east-1", Bucket: "missing-bucket",
		AccessKeyID: "test-access", SecretAccessKey: "test-secret", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(context.Background(), "image.png", ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("missing bucket must surface a storage failure: %v", err)
	}
	if err := s.Delete(context.Background(), "image.png"); err == nil {
		t.Fatal("missing bucket acknowledged deletion; retry would be lost")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewS3EmptyEndpointIgnoresConfiguredEndpoints(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "aws_config")
	if err := os.WriteFile(cfgFile, []byte("[default]\nendpoint_url = https://wrong-config.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", cfgFile)
	t.Setenv("AWS_ENDPOINT_URL", "https://wrong-env.example")
	t.Setenv("AWS_ENDPOINT_URL_S3", "https://wrong-s3-env.example")

	var gotHost string
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			gotHost = r.URL.Host
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		}),
	}
	s, err := NewS3(context.Background(), S3Options{
		Endpoint:        "",
		Region:          "us-east-1",
		Bucket:          "my-bucket",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		HTTPClient:      client,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.client.Options().BaseEndpoint != nil {
		t.Fatalf("BaseEndpoint = %v, want nil", *s.client.Options().BaseEndpoint)
	}
	_, _ = s.Head(context.Background(), "test.png")
	if strings.Contains(gotHost, "wrong") || !strings.Contains(gotHost, "amazonaws.com") {
		t.Fatalf("request targeted %q, want standard AWS endpoint without inherited override", gotHost)
	}
	s.CloseIdleConnections()
}

func TestS3ChunkedGetUnknownSizeAndNonXML416(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/chunked.png"):
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("chunk"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			_, _ = w.Write([]byte("-data"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/empty.png"):
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/range.png"):
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			_, _ = w.Write([]byte("range not satisfiable"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	ctx := context.Background()
	s, err := NewS3(ctx, S3Options{
		Endpoint: ts.URL, Region: "us-east-1", Bucket: "b",
		AccessKeyID: "ak", SecretAccessKey: "sk", ForcePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	chunked, err := s.Get(ctx, "chunked.png", "")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(chunked.Body)
	chunked.Body.Close()
	if string(body) != "chunk-data" || chunked.Size != -1 {
		t.Fatalf("chunked Get = size=%d body=%q, want size=-1 body=%q", chunked.Size, body, "chunk-data")
	}

	empty, err := s.Get(ctx, "empty.png", "")
	if err != nil {
		t.Fatal(err)
	}
	empty.Body.Close()
	if empty.Size != 0 {
		t.Fatalf("empty Get size = %d, want 0", empty.Size)
	}

	r416, err := s.Get(ctx, "range.png", "bytes=999-1000")
	if err != nil {
		t.Fatalf("non-XML 416 returned error: %v", err)
	}
	r416.Body.Close()
	if r416.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("non-XML 416 StatusCode = %d, want 416", r416.StatusCode)
	}

	// Head without Content-Length also yields Size == -1.
	noLenS3, err := NewS3(ctx, S3Options{
		Endpoint: "https://example.test", Region: "us-east-1", Bucket: "b",
		AccessKeyID: "ak", SecretAccessKey: "sk", ForcePathStyle: true,
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				h := make(http.Header)
				h.Set("Content-Type", "image/png")
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: -1,
					Header:        h,
					Body:          io.NopCloser(strings.NewReader("")),
					Request:       r,
				}, nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	headObj, err := noLenS3.Head(ctx, "head.png")
	if err != nil {
		t.Fatal(err)
	}
	headObj.Body.Close()
	if headObj.Size != -1 {
		t.Fatalf("Head without Content-Length size = %d, want -1", headObj.Size)
	}
}
