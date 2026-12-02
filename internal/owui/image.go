package owui

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// ImageGenerator creates an image from a text prompt.
type ImageGenerator interface {
	Generate(r *http.Request, req ImageRequest) ([]provider.ImageResult, error)
}

// ImageEditor modifies an image from a prompt and reference images.
type ImageEditor interface {
	Edit(r *http.Request, req ImageEditRequest) ([]provider.ImageResult, error)
}

// ImageService adapts an orchestrator to the image-facing interfaces.
type ImageService struct {
	generate func(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error)
	edit     func(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error)
}

// NewImageService wires the image handler to the given routing functions.
// Either function may be nil, in which case that endpoint reports 503.
func NewImageService(
	generate func(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error),
	edit func(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error),
) *ImageService {
	return &ImageService{generate: generate, edit: edit}
}

// Generate implements ImageGenerator.
func (s *ImageService) Generate(r *http.Request, req ImageRequest) ([]provider.ImageResult, error) {
	if s.generate == nil {
		return nil, errors.New("image generation is not configured")
	}
	return s.generate(RequestContext(r), provider.ImageRequest{
		Prompt: req.Prompt,
		Model:  req.Model,
		Size:   req.Size,
		N:      req.N,
		Caller: CallerFrom(r),
	})
}

// Edit implements ImageEditor.
func (s *ImageService) Edit(r *http.Request, req ImageEditRequest) ([]provider.ImageResult, error) {
	if s.edit == nil {
		return nil, errors.New("image editing is not configured")
	}
	return s.edit(RequestContext(r), provider.ImageRequest{
		Prompt: req.Prompt,
		Model:  req.Model,
		Size:   req.Size,
		N:      req.N,
		Images: req.Images,
		Caller: CallerFrom(r),
	})
}

// handleImageGenerations serves POST /images/generations.
//
// Unlike the search endpoints, Open WebUI surfaces a non-2xx status to the user
// and shows the provider's error message, so failures are reported honestly
// instead of being turned into an empty success.
func (h *Handler) handleImageGenerations(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if !h.allowMethod(w, r) {
		return
	}

	var req ImageRequest
	if err := h.decode(w, r, &req); err != nil {
		h.writeImageError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" {
		h.writeImageError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	if h.images == nil {
		h.writeImageError(w, http.StatusServiceUnavailable, "image generation is not configured")
		return
	}

	results, err := h.images.Generate(r, req)
	if err != nil {
		h.log.Error("image generation failed", "error", err)
		h.writeImageError(w, http.StatusBadGateway, err.Error())
		return
	}
	if len(results) == 0 {
		h.writeImageError(w, http.StatusBadGateway, "upstream returned no images")
		return
	}

	h.log.Info("image generation response",
		"model", req.Model,
		"size", req.Size,
		"images", len(results),
		"duration", time.Since(start).Round(time.Millisecond),
	)
	writeImageResponse(w, results)
}

// handleImageEdits serves POST /images/edits.
//
// Open WebUI always sends multipart form data here, even for servers that would
// accept JSON, because that is what the OpenAI edits API documents. The
// reference images arrive as data URLs and are forwarded to the upstream as
// such.
func (h *Handler) handleImageEdits(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if !h.allowMethod(w, r) {
		return
	}
	if h.images == nil {
		h.writeImageError(w, http.StatusServiceUnavailable, "image editing is not configured")
		return
	}

	req, err := h.decodeEdit(w, r)
	if err != nil {
		h.writeImageError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Images) == 0 {
		h.writeImageError(w, http.StatusBadRequest, "at least one image is required")
		return
	}

	results, err := h.images.Edit(r, req)
	if err != nil {
		h.log.Error("image edit failed", "error", err)
		h.writeImageError(w, http.StatusBadGateway, err.Error())
		return
	}
	if len(results) == 0 {
		h.writeImageError(w, http.StatusBadGateway, "upstream returned no images")
		return
	}

	h.log.Info("image edit response",
		"model", req.Model,
		"size", req.Size,
		"inputs", len(req.Images),
		"images", len(results),
		"duration", time.Since(start).Round(time.Millisecond),
	)
	writeImageResponse(w, results)
}

// decodeEdit reads the multipart body Open WebUI posts to /images/edits.
func (h *Handler) decodeEdit(w http.ResponseWriter, r *http.Request) (ImageEditRequest, error) {
	// MaxBytesReader still needs a ceiling for the form fields that are parsed
	// into memory; the image parts are streamed to disk by ParseMultipartForm.
	r.Body = http.MaxBytesReader(w, r.Body, h.opts.MaxImageBodyBytes)
	if err := r.ParseMultipartForm(h.opts.MaxImageMemoryBytes); err != nil {
		return ImageEditRequest{}, errors.New("invalid multipart body: " + err.Error())
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	req := ImageEditRequest{
		Model:          strings.TrimSpace(r.FormValue("model")),
		Prompt:         strings.TrimSpace(r.FormValue("prompt")),
		Size:           strings.TrimSpace(r.FormValue("size")),
		ResponseFormat: strings.TrimSpace(r.FormValue("response_format")),
	}
	if n, err := strconv.Atoi(strings.TrimSpace(r.FormValue("n"))); err == nil {
		req.N = n
	}
	if req.Prompt == "" {
		return ImageEditRequest{}, errors.New("prompt is required")
	}

	images, err := h.readImageParts(r.MultipartForm)
	if err != nil {
		return ImageEditRequest{}, err
	}
	req.Images = images
	return req, nil
}

// readImageParts turns uploaded files into data URLs.
//
// Open WebUI uploads each reference image as "image" (single) or "image[]"
// (multiple). Both names are read, in form order, so a mixed request still
// works. SenseNova requires a data URL or a public URL and rejects bare base64,
// so the content type is preserved in the data URL prefix.
func (h *Handler) readImageParts(form *multipart.Form) ([]string, error) {
	if form == nil {
		return nil, nil
	}

	var files []*multipart.FileHeader
	files = append(files, form.File["image"]...)
	files = append(files, form.File["image[]"]...)

	out := make([]string, 0, len(files))
	for _, fh := range files {
		if h.opts.MaxEditImages > 0 && len(out) >= h.opts.MaxEditImages {
			break
		}
		url, err := dataURL(fh, h.opts.MaxImageBytes)
		if err != nil {
			return nil, fmt.Errorf("image %q: %w", fh.Filename, err)
		}
		out = append(out, url)
	}
	return out, nil
}

// dataURL reads an uploaded image and renders it as a data URL.
func dataURL(fh *multipart.FileHeader, limit int64) (string, error) {
	if limit > 0 && fh.Size > limit {
		return "", fmt.Errorf("image is larger than %d bytes", limit)
	}

	f, err := fh.Open()
	if err != nil {
		return "", err
	}
	defer f.Close()

	var reader io.Reader = f
	if limit > 0 {
		reader = io.LimitReader(f, limit+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	if limit > 0 && int64(len(data)) > limit {
		return "", fmt.Errorf("image is larger than %d bytes", limit)
	}

	contentType := fh.Header.Get("Content-Type")
	if contentType == "" || contentType == "application/octet-stream" {
		contentType = mime.TypeByExtension(ext(fh.Filename))
	}
	if contentType == "" {
		contentType = "image/png"
	}

	return "data:" + contentType + ";base64," + base64Encode(data), nil
}

func ext(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return strings.ToLower(name[i:])
	}
	return ""
}

// base64Encode renders bytes as standard base64, which is what a data URL uses.
func base64Encode(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// handleModels serves GET /models. Open WebUI lists image models from this
// endpoint when a connection has no explicit model IDs.
func (h *Handler) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	data := make([]ImageModel, 0, len(h.opts.ImageModels))
	for _, id := range h.opts.ImageModels {
		data = append(data, ImageModel{ID: id, Object: "model", OwnedBy: "sensenova"})
	}
	writeJSON(w, http.StatusOK, ImageModelList{Object: "list", Data: data})
}

// handleModelInfo serves GET /model/info. Open WebUI reads it, when present, to
// learn which models can generate images and which can edit them. Advertising
// both endpoints is what makes the edit UI appear for this model.
func (h *Handler) handleModelInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	data := make([]ImageModelInfo, 0, len(h.opts.ImageModels))
	for _, id := range h.opts.ImageModels {
		data = append(data, ImageModelInfo{
			ModelName: id,
			ModelInfo: ImageModelInfoDetails{
				Mode:               "image_generation",
				SupportedEndpoints: []string{"/images/generations", "/images/edits"},
			},
		})
	}
	writeJSON(w, http.StatusOK, ImageModelInfoList{Data: data})
}

// writeImageResponse writes the OpenAI images response envelope. A data URL
// b64_json is returned as-is, because that is what the upstream already
// produced and what Open WebUI expects.
func writeImageResponse(w http.ResponseWriter, results []provider.ImageResult) {
	out := ImageResponse{
		Created: time.Now().Unix(),
		Data:    make([]ImageDatum, 0, len(results)),
	}
	for _, res := range results {
		switch {
		case res.B64JSON != "":
			out.Data = append(out.Data, ImageDatum{B64JSON: res.B64JSON})
		case res.URL != "":
			out.Data = append(out.Data, ImageDatum{URL: res.URL})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// writeImageError writes an OpenAI-shaped error so Open WebUI shows the reason
// instead of a generic failure.
func (h *Handler) writeImageError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "upstream_error",
			"code":    status,
		},
	})
}
