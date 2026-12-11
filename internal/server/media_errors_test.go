package server

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"fujipic/internal/config"
	"fujipic/internal/imagefile"
	"fujipic/internal/media"
	"fujipic/internal/store"
	"fujipic/internal/upload"
)

func TestClassifiedUploadErrors(t *testing.T) {
	t.Parallel()
	s := &Server{
		cfg: &config.Config{MaxUploadBytes: 123},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, tc := range []struct {
		name        string
		err         error
		status      int
		code        string
		rawMsg      string
		retryAfter  string
		wantMaxByte float64
	}{
		{"too_large", imagefile.ErrTooLarge, 413, "file_too_large", "图片超过大小限制", "", 123},
		{"unsupported", imagefile.ErrUnsupported, 415, "unsupported_media_type", "图片格式不支持、内容不安全或文件损坏", "", 0},
		{"dimensions", imagefile.ErrDimensions, 422, "image_too_large", "图片像素或边长超过限制", "", 0},
		{"quota_exceeded", store.ErrQuotaExceeded, 403, "quota_exceeded", "存储配额不足", "", 0},
		{"no_capacity", upload.ErrNoCapacity, 507, "storage_full", "所有存储桶容量已满", "", 0},
		{"only_public", upload.ErrOnlyPublic, 400, "bad_visibility", "v1 只支持 public", "", 0},
		{"storage", upload.ErrStorage, 502, "storage_error", "存储服务暂时不可用", "", 0},
		{"unavailable", media.ErrUnavailable, 503, "converter_unavailable", "图片处理服务繁忙或不可用，请稍后重试", "", 0},
		{"feature", media.ErrFeature, 415, "unsupported_image_variant", uploadErrorMessage(media.ErrFeature), "", 0},
		{"svg_feature", media.ErrSVGFeature, 415, "unsupported_svg_feature", uploadErrorMessage(media.ErrSVGFeature), "", 0},
		{"svg_size", media.ErrSVGSize, 413, "svg_too_large", uploadErrorMessage(media.ErrSVGSize), "", 4 << 20},
		{"svg_complexity", media.ErrSVGComplexity, 422, "svg_too_complex", uploadErrorMessage(media.ErrSVGComplexity), "", 0},
		{"busy", media.ErrBusy, 503, "converter_busy", uploadErrorMessage(media.ErrBusy), "5", 0},
		{"default", errors.New("boom"), 500, "internal_error", "上传失败", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			w.Header().Set("Content-Language", "en")
			s.writeUploadError(w, tc.err)
			var body struct {
				Error struct {
					Code    string         `json:"code"`
					Message string         `json:"message"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			wantMsg := translate("en", tc.rawMsg)
			if w.Code != tc.status || body.Error.Code != tc.code || body.Error.Message != wantMsg {
				t.Fatalf("got status=%d code=%q msg=%q, want status=%d code=%q msg=%q",
					w.Code, body.Error.Code, body.Error.Message, tc.status, tc.code, wantMsg)
			}
			if gotRetry := w.Header().Get("Retry-After"); gotRetry != tc.retryAfter {
				t.Fatalf("Retry-After = %q, want %q", gotRetry, tc.retryAfter)
			}
			if tc.wantMaxByte > 0 {
				if got, ok := body.Error.Details["max_bytes"].(float64); !ok || got != tc.wantMaxByte {
					t.Fatalf("details.max_bytes = %v, want %v", body.Error.Details["max_bytes"], tc.wantMaxByte)
				}
			}
		})
	}
}
