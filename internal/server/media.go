package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"fujipic/internal/imagefile"
	"fujipic/internal/model"
	"fujipic/internal/store"
)

type mediaView struct {
	OriginalURL      string `json:"original_url"`
	PreviewURL       string `json:"preview_url,omitempty"`
	ThumbnailURL     string `json:"thumbnail_url,omitempty"`
	PreviewFailure   string `json:"preview_failure,omitempty"`
	PreviewRetryable bool   `json:"preview_retryable,omitempty"`
	ProcessingState  string `json:"processing_state"`
}

func (v mediaView) FailureMessage() string {
	switch v.PreviewFailure {
	case "quota":
		return "预览空间不足，请释放配额后重试。"
	case "capacity":
		return "存储桶空间不足，请联系管理员。"
	case "unsupported":
		return "此文件无法生成预览，仍可下载原图。"
	default:
		return "预览失败，原图仍可下载"
	}
}

func (s *Server) imageMedia(ctx context.Context, img *model.Image) mediaView {
	v := mediaView{OriginalURL: s.uploads.URL(img), ProcessingState: "ready"}
	if !imagefile.NeedsPreview(img.MIME) {
		v.PreviewURL = v.OriginalURL
		return v
	}
	status, err := s.store.MediaStatus(ctx, img.ID)
	if err != nil {
		v.ProcessingState = "failed"
		return v
	}
	v.ProcessingState = status.State
	if status.State == "failed" {
		switch status.Failure {
		case "quota", "capacity", "temporary":
			v.PreviewFailure = status.Failure
			v.PreviewRetryable = true
		case "attempt limit", "preview unavailable":
			v.PreviewFailure = "temporary"
			v.PreviewRetryable = true
		case "unsupported":
			v.PreviewFailure = "unsupported"
		}
	}
	if status.State == "ready" && status.PreviewKey != "" {
		v.PreviewURL = s.cfg.PublicBaseURL + "/" + status.PreviewKey
		if status.ThumbKey != "" {
			v.ThumbnailURL = s.cfg.PublicBaseURL + "/" + status.ThumbKey
		}
	}
	return v
}

func (s *Server) handlePreviewRetry(w http.ResponseWriter, r *http.Request) {
	u := s.requireWebUser(w, r)
	if u == nil {
		return
	}
	if !s.validCSRF(r) {
		localizedError(w, "CSRF 校验失败", http.StatusForbidden)
		return
	}
	if !s.limiter.allow("preview-retry:"+u.ID, 6, time.Minute) {
		w.Header().Set("Retry-After", "60")
		localizedError(w, "请求过于频繁，请稍后再试", http.StatusTooManyRequests)
		return
	}
	err := s.store.RetryPreview(r.Context(), u.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.log.Error("retry preview", "err", err)
		localizedError(w, "服务器内部错误", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func (s *Server) imageView(ctx context.Context, img model.Image) imageView {
	m := s.imageMedia(ctx, &img)
	v := imageView{Image: img, mediaView: m, URL: m.PreviewURL, Name: displayName(img.OriginalName)}
	if v.URL != "" {
		v.Markdown = markdownFor(img.OriginalName, v.URL)
		if !imagefile.NeedsPreview(img.MIME) {
			v.AlternateURLs = s.uploads.AlternateURLs(&img)
		} else {
			key := v.URL[len(s.cfg.PublicBaseURL):]
			for _, base := range s.cfg.PublicBaseAliases {
				v.AlternateURLs = append(v.AlternateURLs, base+key)
			}
		}
	}
	return v
}

func (s *Server) mediaAliases(ctx context.Context, img *model.Image) []string {
	return s.imageView(ctx, *img).AlternateURLs
}
