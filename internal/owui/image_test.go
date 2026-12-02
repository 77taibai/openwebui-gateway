package owui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

type fakeImageService struct {
	generated []provider.ImageResult
	edited    []provider.ImageResult
	err       error
	gotGen    ImageRequest
	gotEdit   ImageEditRequest
}

func (f *fakeImageService) Generate(_ *http.Request, req ImageRequest) ([]provider.ImageResult, error) {
	f.gotGen = req
	return f.generated, f.err
}

func (f *fakeImageService) Edit(_ *http.Request, req ImageEditRequest) ([]provider.ImageResult, error) {
	f.gotEdit = req
	return f.edited, f.err
}

func newImageHandler(fake *fakeImageService, opts Options) http.Handler {
	h := NewHandler(nil, nil, opts).WithImages(NewImageService(
		func(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
			return fake.Generate(nil, ImageRequest{
				Model: req.Model, Prompt: req.Prompt, Size: req.Size, N: req.N,
			})
		},
		func(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
			return fake.Edit(nil, ImageEditRequest{
				Model: req.Model, Prompt: req.Prompt, Size: req.Size, N: req.N, Images: req.Images,
			})
		},
	))
	mux := h.Routes("/search", "/fetch", "/healthz")
	h.ImageRoutes(mux)
	return mux
}

func postJSON(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGenerateReturnsOpenAIShape(t *testing.T) {
	fake := &fakeImageService{generated: []provider.ImageResult{{B64JSON: "aGk="}}}
	h := newImageHandler(fake, Options{})

	rec := postJSON(t, h, ImageGenerationsPath, `{"model":"m","prompt":"a seal","n":1,"size":"2048x2048"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var got ImageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Data) != 1 || got.Data[0].B64JSON != "aGk=" {
		t.Fatalf("unexpected response: %+v", got)
	}
	if fake.gotGen.Prompt != "a seal" || fake.gotGen.Size != "2048x2048" {
		t.Fatalf("forwarded request = %+v", fake.gotGen)
	}
}

// Open WebUI shows the provider's error message, so a failure must not be
// reported as an empty success the way search failures are.
func TestGenerateFailureReturnsErrorStatus(t *testing.T) {
	fake := &fakeImageService{err: errors.New("upstream rejected: Invalid size")}
	h := newImageHandler(fake, Options{})

	rec := postJSON(t, h, ImageGenerationsPath, `{"prompt":"x"}`)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Invalid size") {
		t.Fatalf("body = %q, want the upstream reason", rec.Body.String())
	}
}

func TestGenerateRequiresPrompt(t *testing.T) {
	fake := &fakeImageService{}
	h := newImageHandler(fake, Options{})

	rec := postJSON(t, h, ImageGenerationsPath, `{"prompt":"   "}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestGenerateRejectsEmptyUpstreamResult(t *testing.T) {
	fake := &fakeImageService{}
	h := newImageHandler(fake, Options{})

	rec := postJSON(t, h, ImageGenerationsPath, `{"prompt":"x"}`)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

// Open WebUI always posts edits as multipart, uploading each reference image
// as "image" or "image[]". The gateway turns them into data URLs because
// SenseNova rejects bare base64.
func TestEditReadsMultipartImages(t *testing.T) {
	fake := &fakeImageService{edited: []provider.ImageResult{{URL: "https://cdn.example/1.png"}}}
	h := newImageHandler(fake, Options{})

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	_ = mw.WriteField("model", "sensenova-u1.6-lite")
	_ = mw.WriteField("prompt", "make it snowy")
	_ = mw.WriteField("size", "auto")
	if err := writeFile(mw, "image", "a.png", "image/png", []byte("PNGDATA")); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := writeFile(mw, "image[]", "b.jpg", "image/jpeg", []byte("JPGDATA")); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, ImageEditsPath, body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if fake.gotEdit.Prompt != "make it snowy" {
		t.Fatalf("prompt = %q", fake.gotEdit.Prompt)
	}
	if len(fake.gotEdit.Images) != 2 {
		t.Fatalf("images = %v", fake.gotEdit.Images)
	}
	if fake.gotEdit.Images[0] != "data:image/png;base64,UE5HREFUQQ==" {
		t.Fatalf("first image = %q", fake.gotEdit.Images[0])
	}
	if fake.gotEdit.Images[1] != "data:image/jpeg;base64,SlBHREFUQQ==" {
		t.Fatalf("second image = %q", fake.gotEdit.Images[1])
	}
}

func TestEditRequiresAnImage(t *testing.T) {
	fake := &fakeImageService{}
	h := newImageHandler(fake, Options{})

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	_ = mw.WriteField("prompt", "x")
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, ImageEditsPath, body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestEditCapsReferenceImages(t *testing.T) {
	fake := &fakeImageService{edited: []provider.ImageResult{{URL: "u"}}}
	h := newImageHandler(fake, Options{MaxEditImages: 2})

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	_ = mw.WriteField("prompt", "x")
	for i := range 5 {
		if err := writeFile(mw, "image[]", "a.png", "image/png", []byte{byte(i)}); err != nil {
			t.Fatalf("write file: %v", err)
		}
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, ImageEditsPath, body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if len(fake.gotEdit.Images) != 2 {
		t.Fatalf("forwarded %d images, want 2", len(fake.gotEdit.Images))
	}
}

func TestEditRejectsOversizedImage(t *testing.T) {
	fake := &fakeImageService{edited: []provider.ImageResult{{URL: "u"}}}
	h := newImageHandler(fake, Options{MaxImageBytes: 4, MaxImageBodyBytes: 1 << 20})

	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	_ = mw.WriteField("prompt", "x")
	if err := writeFile(mw, "image", "a.png", "image/png", []byte("too large")); err != nil {
		t.Fatalf("write file: %v", err)
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, ImageEditsPath, body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// Without an image service the endpoints must say so, not pretend success.
func TestImageEndpointsDisabledWithoutService(t *testing.T) {
	h := NewHandler(nil, nil, Options{})
	mux := h.Routes("/search", "/fetch", "/healthz")
	h.ImageRoutes(mux)

	rec := postJSON(t, mux, ImageGenerationsPath, `{"prompt":"x"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestModelsAndModelInfo(t *testing.T) {
	h := NewHandler(nil, nil, Options{ImageModels: []string{"sensenova-u1.6-lite"}})
	mux := h.Routes("/search", "/fetch", "/healthz")
	h.ImageRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ModelsPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("models status = %d", rec.Code)
	}
	var list ImageModelList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if len(list.Data) != 1 || list.Data[0].ID != "sensenova-u1.6-lite" {
		t.Fatalf("unexpected models: %+v", list)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ModelInfoPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("model/info status = %d", rec.Code)
	}
	var info ImageModelInfoList
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode model info: %v", err)
	}
	if len(info.Data) != 1 || info.Data[0].ModelInfo.Mode != "image_generation" {
		t.Fatalf("unexpected model info: %+v", info)
	}
	if len(info.Data[0].ModelInfo.SupportedEndpoints) != 2 {
		t.Fatalf("supported endpoints = %v, want both generation and edits", info.Data[0].ModelInfo.SupportedEndpoints)
	}
}

func TestImageRoutesRequireAuth(t *testing.T) {
	h := NewHandler(nil, nil, Options{APIKeys: []string{"secret"}}).WithImages(NewImageService(nil, nil))
	mux := h.Routes("/search", "/fetch", "/healthz")
	h.ImageRoutes(mux)

	rec := postJSON(t, mux, ImageGenerationsPath, `{"prompt":"x"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

// writeFile adds one file part with an explicit content type.
func writeFile(mw *multipart.Writer, field, name, contentType string, data []byte) error {
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="`+field+`"; filename="`+name+`"`)
	h.Set("Content-Type", contentType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	_, err = part.Write(data)
	return err
}
