package worker

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"time"

	"fujipic/internal/imagefile"
	"fujipic/internal/media"
	"fujipic/internal/store"
	"golang.org/x/image/draw"
)

// Only decode the bounded PNG from the converter, never the original upload.
func galleryThumbnail(info *imagefile.Info) ([]byte, error) {
	const edge = 480
	w, h := info.Width, info.Height
	if max(w, h) <= edge {
		return nil, nil
	}
	f, err := os.Open(info.TempPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if cfg.Width != w || cfg.Height != h || max(w, h) > 2048 {
		return nil, imagefile.ErrDimensions
	}
	if _, err = f.Seek(0, 0); err != nil {
		return nil, err
	}
	src, err := png.Decode(f)
	if err != nil {
		return nil, err
	}
	dst := image.NewNRGBA(image.Rect(0, 0, max(1, w*edge/max(w, h)), max(1, h*edge/max(w, h))))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	var b bytes.Buffer
	if err := png.Encode(&b, dst); err != nil {
		return nil, err
	}
	if int64(b.Len()) >= info.Size {
		return nil, nil
	}
	return b.Bytes(), nil
}

func (m *Media) backfillOne(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	job, err := m.Store.ClaimLegacyThumbnail(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		m.log().Error("claim legacy thumbnail", "err", err)
		return
	}
	if err = m.backfillThumbnail(ctx, job); err != nil {
		m.log().Warn("legacy thumbnail deferred", "image", job.ImageID, "attempt", job.Attempts, "err", err)
	}
}

func (m *Media) backfillThumbnail(ctx context.Context, j *store.LegacyThumbnail) error {
	objects, err := m.Buckets.Resolve(ctx, j.BucketID)
	if err != nil {
		return err
	}
	obj, err := objects.Get(ctx, j.PreviewKey, "")
	if err != nil {
		return err
	}
	defer obj.Body.Close()
	info, err := imagefile.Process(obj.Body, m.TempDir, min(j.PreviewBytes, media.MaxPreviewBytes), 2048*2048, 2048)
	if err != nil {
		return err
	}
	defer info.Cleanup()
	if info.Size != j.PreviewBytes || info.MIME != "image/png" {
		return imagefile.ErrUnsupported
	}
	thumb, err := galleryThumbnail(info)
	if err != nil {
		return err
	}
	if len(thumb) == 0 {
		return m.Store.FinishLegacyThumbnail(ctx, j, 0)
	}
	size := int64(len(thumb))
	err = objects.Put(ctx, j.ThumbKey, bytes.NewReader(thumb), size, "image/png")
	if err == nil {
		err = m.Store.FinishLegacyThumbnail(ctx, j, size)
	}
	if err != nil {
		// A deletion may have drained the staged key while PUT was in flight.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if e := m.Store.AddPendingDelete(cleanup, j.ThumbKey, j.BucketID); e != nil {
			return errors.Join(err, e)
		}
	}
	return err
}
