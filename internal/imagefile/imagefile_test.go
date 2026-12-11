package imagefile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 9), uint8(y * 7), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProcessPNG(t *testing.T) {
	data := encodePNG(t, 8, 6)
	info, err := Process(bytes.NewReader(data), t.TempDir(), 1<<20, 50_000_000, 12000)
	if err != nil {
		t.Fatal(err)
	}
	defer info.Cleanup()
	if info.MIME != "image/png" || info.Ext != ".png" || info.Width != 8 || info.Height != 6 {
		t.Fatalf("info = %+v", info)
	}
	if info.Size != int64(len(data)) {
		t.Fatalf("size = %d, want %d", info.Size, len(data))
	}
	if len(info.SHA256) != 64 {
		t.Fatalf("sha256 = %q", info.SHA256)
	}
	if _, err := os.Stat(info.TempPath); err != nil {
		t.Fatalf("temp file missing: %v", err)
	}
	path := info.TempPath
	info.Cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temp file not removed: %v", err)
	}
}

// TestProcessMaxInt64LimitDoesNotOverflow pins the saturating limit+1 read:
// math.MaxInt64+1 wraps to a negative LimitReader length and would reject
// every upload as empty.
func TestProcessMaxInt64LimitDoesNotOverflow(t *testing.T) {
	data := encodePNG(t, 4, 4)
	info, err := Process(bytes.NewReader(data), t.TempDir(), math.MaxInt64, 50_000_000, 12000)
	if err != nil {
		t.Fatal(err)
	}
	defer info.Cleanup()
	if info.Size != int64(len(data)) {
		t.Fatalf("size = %d, want %d", info.Size, len(data))
	}
}

func openFDCount() (int, error) {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return 0, err
	}
	return len(entries), nil
}

// TestProcessClosesTempFileDescriptor verifies PERF-01: the write handle
// used while validating is closed before Process returns, instead of being
// left for the file object's finalizer.
func TestProcessClosesTempFileDescriptor(t *testing.T) {
	before, err := openFDCount()
	if err != nil {
		t.Skipf("/dev/fd unavailable: %v", err)
	}
	data := encodePNG(t, 4, 4)
	for i := 0; i < 50; i++ {
		info, err := Process(bytes.NewReader(data), t.TempDir(), 1<<20, 50_000_000, 12000)
		if err != nil {
			t.Fatal(err)
		}
		info.Cleanup()
	}
	runtime.GC()
	after, err := openFDCount()
	if err != nil {
		t.Fatal(err)
	}
	if after > before+2 {
		t.Fatalf("open descriptors grew from %d to %d after 50 Process calls", before, after)
	}
}

func TestProcessJPEGAndGIF(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 5, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 5; x++ {
			img.Set(x, y, color.RGBA{200, 10, 10, 255})
		}
	}
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, img, nil); err != nil {
		t.Fatal(err)
	}
	info, err := Process(bytes.NewReader(jpegBuf.Bytes()), t.TempDir(), 1<<20, 50_000_000, 12000)
	if err != nil {
		t.Fatal(err)
	}
	info.Cleanup()
	if info.MIME != "image/jpeg" || info.Ext != ".jpg" {
		t.Fatalf("jpeg info = %+v", info)
	}

	var gifBuf bytes.Buffer
	if err := gif.Encode(&gifBuf, img, nil); err != nil {
		t.Fatal(err)
	}
	info, err = Process(bytes.NewReader(gifBuf.Bytes()), t.TempDir(), 1<<20, 50_000_000, 12000)
	if err != nil {
		t.Fatal(err)
	}
	info.Cleanup()
	if info.MIME != "image/gif" || info.Ext != ".gif" {
		t.Fatalf("gif info = %+v", info)
	}
}

func TestProcessRejectsUnsupported(t *testing.T) {
	for name, data := range map[string][]byte{
		"text": []byte("this is not an image"),
		"svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10"/></svg>`),
		"html": []byte("<html><body>hi</body></html>"),
	} {
		_, err := Process(bytes.NewReader(data), t.TempDir(), 1<<20, 50_000_000, 12000)
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: err = %v, want ErrUnsupported", name, err)
		}
	}
}

func TestProcessLimits(t *testing.T) {
	data := encodePNG(t, 64, 64)
	if _, err := Process(bytes.NewReader(data), t.TempDir(), 10, 50_000_000, 12000); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("size limit err = %v", err)
	}
	if _, err := Process(bytes.NewReader(data), t.TempDir(), 1<<20, 100, 12000); !errors.Is(err, ErrDimensions) {
		t.Fatalf("pixel limit err = %v", err)
	}
	if _, err := Process(bytes.NewReader(data), t.TempDir(), 1<<20, 50_000_000, 10); !errors.Is(err, ErrDimensions) {
		t.Fatalf("dimension limit err = %v", err)
	}
}

func TestBaseName(t *testing.T) {
	if got := BaseName("../../etc/passwd"); got != "passwd" {
		t.Fatalf("BaseName traversal = %q", got)
	}
	if got := BaseName(`C:\Users\Administrator\Pictures\SecretProject\design.png`); got != "design.png" {
		t.Fatalf("Windows BaseName = %q", got)
	}
	if got := BaseName(""); got != "image" {
		t.Fatalf("BaseName empty = %q", got)
	}
	if got := BaseName(strings.Repeat("汉字", 150)); utf8.RuneCountInString(got) != 200 {
		t.Fatalf("BaseName Unicode rune count = %d, want 200", utf8.RuneCountInString(got))
	}
	long := make([]byte, 300)
	for i := range long {
		long[i] = 'a'
	}
	if got := BaseName(string(long)); len(got) != 200 {
		t.Fatalf("BaseName long len = %d", len(got))
	}
}

func TestProcessWebP(t *testing.T) {
	// Minimal 1x1 lossless VP8L WebP header (RIFF size 18, VP8L size 6).
	webp := []byte{
		'R', 'I', 'F', 'F', 0x12, 0x00, 0x00, 0x00,
		'W', 'E', 'B', 'P',
		'V', 'P', '8', 'L', 0x06, 0x00, 0x00, 0x00,
		0x2f, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	info, err := Process(bytes.NewReader(webp), t.TempDir(), 1<<20, 50_000_000, 12000)
	if err != nil {
		t.Fatalf("Process WebP: %v", err)
	}
	defer info.Cleanup()
	if info.MIME != "image/webp" || info.Ext != ".webp" || info.Width != 1 || info.Height != 1 {
		t.Fatalf("webp info = %+v", info)
	}
}

func TestProcessRejectsFormatMismatch(t *testing.T) {
	// Register a test-only format with a distinct magic prefix that sniffs as
	// image/webp ("RIFF....WEBP") but decodes under a mismatched format name.
	image.RegisterFormat(
		"test-riff-mismatch",
		"RIFF????WEBPFAKE",
		func(r io.Reader) (image.Image, error) { return image.NewRGBA(image.Rect(0, 0, 1, 1)), nil },
		func(r io.Reader) (image.Config, error) { return image.Config{Width: 1, Height: 1}, nil },
	)
	dir := t.TempDir()
	data := []byte("RIFF\x00\x00\x00\x00WEBPFAKEpayload")
	if _, err := Process(bytes.NewReader(data), dir, 1<<20, 50_000_000, 12000); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("format mismatch err = %v, want ErrUnsupported", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("temp file leaked: %v", entries)
	}
}

func TestProcessHighDimensionOverflowSafePixelLimit(t *testing.T) {
	// Craft a valid PNG signature + IHDR chunk with 100000 x 100000 dimensions
	// (1e10 pixels) and test with maxDimension = math.MaxInt, maxPixels = 50_000_000.
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	var ihdr [17]byte
	copy(ihdr[0:4], "IHDR")
	binary.BigEndian.PutUint32(ihdr[4:8], 100_000)
	binary.BigEndian.PutUint32(ihdr[8:12], 100_000)
	ihdr[12] = 8 // bit depth
	ihdr[13] = 2 // RGB
	binary.Write(&buf, binary.BigEndian, uint32(13))
	buf.Write(ihdr[:])
	binary.Write(&buf, binary.BigEndian, crc32.ChecksumIEEE(ihdr[:]))

	dir := t.TempDir()
	if _, err := Process(bytes.NewReader(buf.Bytes()), dir, 1<<20, 50_000_000, math.MaxInt); !errors.Is(err, ErrDimensions) {
		t.Fatalf("high-dimension pixel check err = %v, want ErrDimensions", err)
	}
	if _, err := Process(bytes.NewReader(encodePNG(t, 2, 2)), dir, 1<<20, 0, 12000); !errors.Is(err, ErrDimensions) {
		t.Fatalf("zero maxPixels err = %v, want ErrDimensions", err)
	}
}
