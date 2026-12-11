package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"fujipic/internal/config"
	"fujipic/internal/imagefile"
	"fujipic/internal/media"
)

type testInspector struct{}

func (testInspector) Inspect(_ context.Context, _, format string, _ int64, _ int) (imagefile.Metadata, error) {
	return imagefile.Metadata{Format: format, Width: 10, Height: 10}, nil
}

func TestExtendedOriginalAndPreviewDelivery(t *testing.T) {
	env := newTestEnv(t, nil)
	u, client := adminSession(t, env)
	env.uploads.Inspector = testInspector{}
	ctx := context.Background()
	for _, ext := range []string{"avif", "bmp", "tif", "svg", "raw", "nef", "dng", "cr2"} {
		res, err := env.uploads.Upload(ctx, u, strings.NewReader("validated-in-isolated-decoder-"+ext), "test."+ext, "public")
		if err != nil {
			t.Fatal(ext, err)
		}
		resp, err := client.Get(env.ts.URL + "/" + res.Image.ObjectKey)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("CDN-Cache-Control"); got != "public, max-age=31536000" {
			t.Fatalf("original CDN cache policy: %q", got)
		}
		if resp.StatusCode != 200 || resp.Header.Get("Content-Disposition") != "attachment" || resp.Header.Get("Content-Type") != "application/octet-stream" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") || len(resp.Cookies()) != 0 || resp.Header.Get("CDN-Cache-Control") == "" {
			t.Fatalf("unsafe original %s: %d %v", ext, resp.StatusCode, resp.Header)
		}
		j, err := env.store.ClaimMedia(ctx)
		if err != nil {
			t.Fatal(err)
		}
		key := strings.TrimSuffix(res.Image.ObjectKey, "."+imagefile.ExtendedFormat(res.Image.ObjectKey)) + "-abcdefghijklmnopqrstuv.preview.png"
		png := makePNG(t, 2, 2, false)
		thumbKey := strings.TrimSuffix(key, ".preview.png") + ".thumb.png"
		if err := env.store.ReservePreviewPair(ctx, *j, key, int64(len(png)), thumbKey, int64(len(png))); err != nil {
			t.Fatal(err)
		}
		if err := env.objects.Put(ctx, key, strings.NewReader(string(png)), int64(len(png)), "image/png"); err != nil {
			t.Fatal(err)
		}
		resp, err = client.Get(env.ts.URL + "/" + key)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal("unpublished preview cacheable")
		}
		if err := env.store.CompletePreview(ctx, *j); err != nil {
			t.Fatal(err)
		}
		if err := env.objects.Put(ctx, thumbKey, bytes.NewReader(png), int64(len(png)), "image/png"); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{key, thumbKey} {
			head, err := client.Head(env.ts.URL + "/" + path)
			if err != nil {
				t.Fatal(err)
			}
			head.Body.Close()
			etag := head.Header.Get("ETag")
			if head.StatusCode != 200 || etag == "" {
				t.Fatal("missing validator", head.StatusCode)
			}
			r := mustNewRequest(t, "GET", env.ts.URL+"/"+path, nil)
			r.Header.Set("If-None-Match", etag)
			cached, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			cached.Body.Close()
			if cached.StatusCode != 304 || cached.Header.Get("Cache-Control") != "public, max-age=0, must-revalidate" || cached.Header.Get("CDN-Cache-Control") != "public, max-age=31536000" || len(cached.Cookies()) != 0 {
				t.Fatalf("conditional preview response: %d %v", cached.StatusCode, cached.Header)
			}
		}
		req, _ := http.NewRequest("GET", env.ts.URL+"/"+key, nil)
		req.Header.Set("Range", "bytes=0-7")
		resp, err = client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := resp.Header.Get("CDN-Cache-Control"); got != "public, max-age=31536000" {
			t.Fatalf("preview CDN cache policy: %q", got)
		}
		if resp.StatusCode != 206 || len(body) != 8 || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("Content-Disposition") != "inline" {
			t.Fatalf("preview range: %d %v", resp.StatusCode, resp.Header)
		}
		if err := env.uploads.Delete(ctx, u.ID, res.Image.ID, ""); err != nil {
			t.Fatal(err)
		}
		resp, err = client.Get(env.ts.URL + "/" + key)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatal("deleted preview visible")
		}
	}
}

type failIfCalledInspector struct{ t *testing.T }

func (f failIfCalledInspector) Inspect(_ context.Context, _, _ string, _ int64, _ int) (imagefile.Metadata, error) {
	f.t.Fatal("inspector must not be called for >4 MiB SVG")
	return imagefile.Metadata{}, nil
}

func TestUploadSVGOver4MiBRejectedBeforeInspector(t *testing.T) {
	env := newTestEnv(t, func(cfg *config.Config) {
		cfg.MaxUploadBytes = 10 << 20
	})
	_, client := adminSession(t, env)
	env.uploads.Inspector = failIfCalledInspector{t: t}

	payload := bytes.Repeat([]byte(" "), int(media.MaxSVGBytes)+1)
	copy(payload, `<svg xmlns="http://www.w3.org/2000/svg">`)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "huge.svg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-CSRF-Token", env.csrf(t, client))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s, want 413", resp.StatusCode, body)
	}
	var errResp struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]int `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &errResp); err != nil {
		t.Fatalf("unmarshal error body %q: %v", body, err)
	}
	if errResp.Error.Code != "svg_too_large" || int64(errResp.Error.Details["max_bytes"]) != media.MaxSVGBytes {
		t.Fatalf("error payload = %+v, want svg_too_large with max_bytes=%d", errResp, media.MaxSVGBytes)
	}
}

func TestExtendedMediaViewAndPreviewAliases(t *testing.T) {
	aliases := []string{"https://cn1.example.test", "https://cn2.example.test"}
	env := newTestEnv(t, func(cfg *config.Config) {
		cfg.PublicBaseAliases = append([]string(nil), aliases...)
	})
	_, client := adminSession(t, env)
	env.uploads.Inspector = testInspector{}
	csrf := env.csrf(t, client)
	ctx := context.Background()

	uploadExtended := func(filename, payload string) struct {
		ID              string   `json:"id"`
		URL             string   `json:"url"`
		OriginalURL     string   `json:"original_url"`
		PreviewURL      string   `json:"preview_url"`
		ProcessingState string   `json:"processing_state"`
		AlternateURLs   []string `json:"alternate_urls"`
		Markdown        string   `json:"markdown"`
		HTML            string   `json:"html"`
	} {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, payload); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/upload", &buf)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-CSRF-Token", csrf)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("upload %s status=%d body=%s", filename, resp.StatusCode, raw)
		}
		var out struct {
			ID              string   `json:"id"`
			URL             string   `json:"url"`
			OriginalURL     string   `json:"original_url"`
			PreviewURL      string   `json:"preview_url"`
			ProcessingState string   `json:"processing_state"`
			AlternateURLs   []string `json:"alternate_urls"`
			Markdown        string   `json:"markdown"`
			HTML            string   `json:"html"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal %s: %v (%s)", filename, err, raw)
		}
		return out
	}

	type apiImage struct {
		ID              string   `json:"id"`
		URL             string   `json:"url"`
		OriginalURL     string   `json:"original_url"`
		PreviewURL      string   `json:"preview_url"`
		ProcessingState string   `json:"processing_state"`
		AlternateURLs   []string `json:"alternate_urls"`
	}
	fetchImage := func(id string) apiImage {
		t.Helper()
		resp, err := client.Get(env.ts.URL + "/api/v1/images/" + id)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/images/%s status=%d body=%s", id, resp.StatusCode, raw)
		}
		var item apiImage
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		return item
	}
	fetchList := func() map[string]apiImage {
		t.Helper()
		resp, err := client.Get(env.ts.URL + "/api/v1/images")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/images status=%d body=%s", resp.StatusCode, raw)
		}
		var list struct {
			Items []apiImage `json:"items"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		byID := make(map[string]apiImage, len(list.Items))
		for _, it := range list.Items {
			byID[it.ID] = it
		}
		return byID
	}
	fetchDashboard := func() string {
		t.Helper()
		resp, err := client.Get(env.ts.URL + "/dashboard")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /dashboard status=%d", resp.StatusCode)
		}
		return string(raw)
	}

	// 1. Pending state after POST /api/v1/upload
	up1 := uploadExtended("sample.svg", `<svg xmlns="http://www.w3.org/2000/svg"></svg>`)
	if up1.OriginalURL == "" || up1.URL != up1.OriginalURL {
		t.Fatalf("pending upload URLs mismatch: url=%q original_url=%q", up1.URL, up1.OriginalURL)
	}
	if up1.ProcessingState != "pending" || up1.PreviewURL != "" || len(up1.AlternateURLs) != 0 || up1.Markdown != "" || up1.HTML != "" {
		t.Fatalf("unexpected pending upload payload: %+v", up1)
	}
	gotPending := fetchImage(up1.ID)
	if gotPending.OriginalURL != up1.OriginalURL || gotPending.ProcessingState != "pending" || gotPending.PreviewURL != "" || len(gotPending.AlternateURLs) != 0 {
		t.Fatalf("pending GET /api/v1/images/{id} mismatch: %+v", gotPending)
	}
	if item := fetchList()[up1.ID]; item.ProcessingState != "pending" || item.PreviewURL != "" || len(item.AlternateURLs) != 0 || item.OriginalURL != up1.OriginalURL {
		t.Fatalf("pending GET /api/v1/images mismatch: %+v", item)
	}
	dashPending := fetchDashboard()
	if !strings.Contains(dashPending, `data-media-state="pending"`) || !strings.Contains(dashPending, `href="`+up1.OriginalURL+`"`) || strings.Contains(dashPending, "https://cn1.example.test") {
		t.Fatalf("pending dashboard mismatch:\n%s", dashPending)
	}

	// 2. Transition job 1 to ready with a .preview.png object and verify Primary + Alias URLs
	job1, err := env.store.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if job1.ImageID != up1.ID {
		t.Fatalf("claimed job image=%q, want %q", job1.ImageID, up1.ID)
	}
	objKey1 := strings.TrimPrefix(up1.OriginalURL, env.ts.URL+"/")
	previewKey1 := strings.TrimSuffix(objKey1, "."+imagefile.ExtendedFormat(objKey1)) + "-abcdefghijklmnopqrstuv.preview.png"
	pngBytes := makePNG(t, 2, 2, false)
	if err := env.store.ReservePreview(ctx, *job1, previewKey1, int64(len(pngBytes))); err != nil {
		t.Fatal(err)
	}
	if err := env.objects.Put(ctx, previewKey1, bytes.NewReader(pngBytes), int64(len(pngBytes)), "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := env.store.CompletePreview(ctx, *job1); err != nil {
		t.Fatal(err)
	}

	wantPreviewURL := env.ts.URL + "/" + previewKey1
	wantAliases := []string{
		"https://cn1.example.test/" + previewKey1,
		"https://cn2.example.test/" + previewKey1,
	}
	gotReady := fetchImage(up1.ID)
	if gotReady.OriginalURL != up1.OriginalURL || gotReady.URL != up1.OriginalURL || gotReady.ProcessingState != "ready" || gotReady.PreviewURL != wantPreviewURL || !reflect.DeepEqual(gotReady.AlternateURLs, wantAliases) {
		t.Fatalf("ready GET /api/v1/images/{id} = %+v, want preview=%q aliases=%v", gotReady, wantPreviewURL, wantAliases)
	}
	gotReadyList := fetchList()[up1.ID]
	if gotReadyList.OriginalURL != up1.OriginalURL || gotReadyList.ProcessingState != "ready" || gotReadyList.PreviewURL != wantPreviewURL || !reflect.DeepEqual(gotReadyList.AlternateURLs, wantAliases) {
		t.Fatalf("ready GET /api/v1/images = %+v, want preview=%q aliases=%v", gotReadyList, wantPreviewURL, wantAliases)
	}
	dashReady := fetchDashboard()
	for _, want := range []string{
		`src="` + wantPreviewURL + `"`,
		`href="` + up1.OriginalURL + `"`,
		`data-copy="` + wantPreviewURL + `"`,
		`data-copy="` + wantAliases[0] + `"`,
		`data-copy="` + wantAliases[1] + `"`,
		`data-copy="![sample.svg](` + wantAliases[0] + `)"`,
		`data-copy="![sample.svg](` + wantAliases[1] + `)"`,
	} {
		if !strings.Contains(dashReady, want) {
			t.Fatalf("ready dashboard missing %q", want)
		}
	}

	// Alias host serves the .preview.png directly with 200 image/png and no cookies.
	aliasReq, err := http.NewRequest(http.MethodGet, env.ts.URL+"/"+previewKey1, nil)
	if err != nil {
		t.Fatal(err)
	}
	aliasReq.Host = "cn1.example.test"
	aliasResp, err := http.DefaultClient.Do(aliasReq)
	if err != nil {
		t.Fatal(err)
	}
	aliasBody, err := io.ReadAll(aliasResp.Body)
	aliasResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if aliasResp.StatusCode != http.StatusOK || aliasResp.Header.Get("Content-Type") != "image/png" || len(aliasResp.Cookies()) != 0 || !bytes.Equal(aliasBody, pngBytes) {
		t.Fatalf("alias preview GET status=%d type=%q cookies=%v", aliasResp.StatusCode, aliasResp.Header.Get("Content-Type"), aliasResp.Cookies())
	}

	// 3. Second extended upload transitions to failed state
	up2 := uploadExtended("broken.bmp", "extended-bmp-payload-for-failure")
	job2, err := env.store.ClaimMedia(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if job2.ImageID != up2.ID {
		t.Fatalf("claimed second job image=%q, want %q", job2.ImageID, up2.ID)
	}
	if err := env.store.FailPreview(ctx, *job2, true); err != nil {
		t.Fatal(err)
	}
	gotFailed := fetchImage(up2.ID)
	if gotFailed.OriginalURL != up2.OriginalURL || gotFailed.ProcessingState != "failed" || gotFailed.PreviewURL != "" || len(gotFailed.AlternateURLs) != 0 {
		t.Fatalf("failed GET /api/v1/images/{id} = %+v", gotFailed)
	}
	if item := fetchList()[up2.ID]; item.ProcessingState != "failed" || item.PreviewURL != "" || len(item.AlternateURLs) != 0 {
		t.Fatalf("failed GET /api/v1/images = %+v", item)
	}
	dashFailed := fetchDashboard()
	if !strings.Contains(dashFailed, `data-media-state="failed"`) {
		t.Fatal("failed dashboard missing data-media-state=failed")
	}
}
