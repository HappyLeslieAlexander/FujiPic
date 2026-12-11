package imagefile

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

type inspectorFunc func(context.Context, string, string, int64, int) (Metadata, error)

func (f inspectorFunc) Inspect(c context.Context, p, s string, n int64, d int) (Metadata, error) {
	return f(c, p, s, n, d)
}

func TestExtendedValidationAndCleanup(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		meta Metadata
		err  error
		size int64
		want error
	}{
		{"valid", Metadata{Format: "svg", Width: 10, Height: 10}, nil, 10, nil},
		{"oversize", Metadata{}, nil, 1, ErrTooLarge},
		{"wrong-format", Metadata{Format: "bmp", Width: 10, Height: 10}, nil, 10, ErrUnsupported},
		{"zero-height", Metadata{Format: "svg", Width: 10}, nil, 10, ErrDimensions},
		{"too-many-pixels", Metadata{Format: "svg", Width: 100, Height: 100}, nil, 10, ErrDimensions},
		{"decoder-rejected", Metadata{}, ErrUnsupported, 10, ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			inspector := inspectorFunc(func(_ context.Context, path, format string, _ int64, _ int) (Metadata, error) {
				body, err := os.ReadFile(path)
				if err != nil || string(body) != "bytes" || format != "svg" {
					t.Fatal("wrong input", err)
				}
				return tc.meta, tc.err
			})
			info, err := ProcessExtended(ctx, strings.NewReader("bytes"), dir, "svg", tc.size, 1000, 1000, inspector)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if info != nil {
				if info.Size != 5 || info.MIME != "image/svg+xml" {
					t.Fatal(info)
				}
				info.Cleanup()
			}
			files, _ := os.ReadDir(dir)
			if len(files) != 0 {
				t.Fatal("temporary file leak")
			}
		})
	}
	if _, err := ProcessExtended(ctx, strings.NewReader("bytes"), t.TempDir(), "svg", 10, 1000, 1000, nil); !errors.Is(err, ErrUnsupported) {
		t.Fatal("unverified input accepted")
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestExtendedSVGPreCheckRejectsOver4MiBBeforeInspect(t *testing.T) {
	ctx := context.Background()

	// Over 4 MiB with maxBytes = 10 MiB must return ErrSVGSize without calling inspector.
	over := make([]byte, MaxSVGBytes+1024)
	copy(over, "<svg xmlns=\"http://www.w3.org/2000/svg\">")
	cr := &countingReader{r: bytes.NewReader(over)}
	dir := t.TempDir()
	_, err := ProcessExtended(ctx, cr, dir, "svg", 10<<20, 50_000_000, 12000, inspectorFunc(func(context.Context, string, string, int64, int) (Metadata, error) {
		t.Fatal("inspector must not be called for >4 MiB SVG")
		return Metadata{}, nil
	}))
	if !errors.Is(err, ErrSVGSize) {
		t.Fatalf("err = %v, want ErrSVGSize", err)
	}
	if cr.n > MaxSVGBytes+1 {
		t.Fatalf("read %d bytes, expected stop at MaxSVGBytes+1 (%d)", cr.n, MaxSVGBytes+1)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("temp file leaked: %v", entries)
	}

	// Exactly 4 MiB must succeed and invoke inspector.
	exact := make([]byte, MaxSVGBytes)
	copy(exact, "<svg xmlns=\"http://www.w3.org/2000/svg\">")
	called := false
	info, err := ProcessExtended(ctx, bytes.NewReader(exact), t.TempDir(), "svg", 10<<20, 50_000_000, 12000, inspectorFunc(func(_ context.Context, _, format string, _ int64, _ int) (Metadata, error) {
		called = true
		return Metadata{Format: format, Width: 10, Height: 10}, nil
	}))
	if err != nil {
		t.Fatalf("exact 4 MiB SVG err = %v", err)
	}
	info.Cleanup()
	if !called || info.Size != MaxSVGBytes {
		t.Fatalf("called=%v size=%d", called, info.Size)
	}
}
