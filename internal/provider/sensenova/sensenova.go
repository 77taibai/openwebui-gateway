// Package sensenova adapts SenseNova's image generation and editing APIs to the
// gateway's provider interfaces.
//
// SenseNova differs from the OpenAI images API in two ways that matter here:
// both endpoints take a JSON body (no multipart), and reference images are
// passed as an array of {"image_url": ...} objects that must be a public URL or
// a full data URL. The gateway translates between the two shapes so Open WebUI
// can keep speaking plain OpenAI.
package sensenova

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/httpx"
	"github.com/77taibai/openwebui-gateway/internal/keypool"
	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// Name is the identifier used in GATEWAY_IMAGE_SOURCES.
const Name = "sensenova"

// BaseURL is the documented SenseNova endpoint
// (https://platform.sensenova.cn/doc). It is fixed rather than configurable for
// the same reason as the search upstreams: a deployment that silently points
// somewhere else is both a credential risk and an unexplained failure mode.
const BaseURL = "https://token.sensenova.cn"

// Upstream limits.
const (
	// MaxEditImages is how many reference images one edit call accepts; the
	// first one is the main image.
	MaxEditImages = 5
	// maxImagesPerRequest is the documented cap on generated images.
	maxImagesPerRequest = 1
)

// Options is the resolved SenseNova configuration.
type Options struct {
	APIKeys        []string
	Model          string
	Size           string
	OutputFormat   string
	ResponseFormat string
	Watermark      bool
	PromptExtend   bool
	SelfCorrection bool
	ImageTimeout   time.Duration
}

// Provider is a configured SenseNova source.
type Provider struct {
	opts   Options
	client *httpx.Client
	log    *slog.Logger

	// baseURL is a field rather than a constant at the call site so tests can
	// target a local server; New always sets it to BaseURL.
	baseURL string
}

// New builds the source from its environment namespace, e.g.
// SENSENOVA_API_KEY.
func New(env provider.Env) (provider.Provider, error) {
	opts := Options{
		APIKeys:        apiKeys(env),
		Model:          env.String("IMAGE_MODEL", "sensenova-u1.6-lite"),
		Size:           env.String("IMAGE_SIZE", ""),
		OutputFormat:   env.OneOf("IMAGE_OUTPUT_FORMAT", "png", "png", "jpeg", "webp"),
		ResponseFormat: env.OneOf("IMAGE_RESPONSE_FORMAT", "b64_json", "b64_json", "url"),
		Watermark:      env.Bool("IMAGE_WATERMARK", true),
		PromptExtend:   env.Bool("IMAGE_PROMPT_EXTEND", true),
		SelfCorrection: env.Bool("IMAGE_SELF_CORRECTION", true),
		ImageTimeout:   env.Duration("IMAGE_TIMEOUT", 180*time.Second),
	}

	validate(env, opts)

	if err := env.Err(); err != nil {
		return nil, err
	}

	return &Provider{
		opts:    opts,
		client:  httpx.NewClient(opts.ImageTimeout),
		log:     slog.Default(),
		baseURL: BaseURL,
	}, nil
}

// apiKeys reads the key pool. Duplicates are dropped so a repeated key does not
// cause a pointless retry.
func apiKeys(env provider.Env) []string {
	keys := env.JSONList("API_KEY", nil, ",")
	if len(keys) == 0 {
		env.Addf("%s is required", env.Key("API_KEY"))
		return nil
	}
	out := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// validate reports contradictory or out-of-range options.
func validate(env provider.Env, opts Options) {
	if opts.Model == "" {
		env.Addf("%s must not be empty", env.Key("IMAGE_MODEL"))
	}
	if opts.ImageTimeout <= 0 {
		env.Addf("%s must be positive", env.Key("IMAGE_TIMEOUT"))
	}
	if opts.Size != "" && opts.Size != "auto" {
		if err := ValidateSize(opts.Size); err != nil {
			env.Addf("%s %v", env.Key("IMAGE_SIZE"), err)
		}
	}
}

// ValidateSize checks a "WIDTHxHEIGHT" size against SenseNova's documented
// rules: multiples of 32 between 512 and 4096, with an aspect ratio no wider
// than 3:1 in either direction.
func ValidateSize(size string) error {
	var w, h int
	if _, err := fmt.Sscanf(size, "%dx%d", &w, &h); err != nil {
		return fmt.Errorf("must look like WIDTHxHEIGHT, got %q", size)
	}
	if strings.Count(strings.ToLower(size), "x") != 1 {
		return fmt.Errorf("must look like WIDTHxHEIGHT, got %q", size)
	}
	for _, v := range []int{w, h} {
		if v < 512 || v > 4096 {
			return fmt.Errorf("dimensions must be between 512 and 4096, got %q", size)
		}
		if v%32 != 0 {
			return fmt.Errorf("dimensions must be multiples of 32, got %q", size)
		}
	}
	if w > 3*h || h > 3*w {
		return fmt.Errorf("aspect ratio must not exceed 3:1, got %q", size)
	}
	return nil
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Generate implements provider.ImageGenerator.
func (p *Provider) Generate(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
	return p.call(ctx, "generations", req, false)
}

// Edit implements provider.ImageEditor.
func (p *Provider) Edit(ctx context.Context, req provider.ImageRequest) ([]provider.ImageResult, error) {
	return p.call(ctx, "edits", req, true)
}

// call performs one SenseNova image request.
func (p *Provider) call(ctx context.Context, endpoint string, req provider.ImageRequest, edit bool) ([]provider.ImageResult, error) {
	body := p.buildRequest(req, edit)

	target := strings.TrimRight(p.baseURL, "/") + "/v1/images/" + endpoint
	payload, err := keypool.Do(ctx, p.log, Name, "image_"+endpoint, p.opts.APIKeys, func(key string) (*apiImageResponse, error) {
		httpReq, err := httpx.NewJSONRequest(ctx, http.MethodPost, target, body)
		if err != nil {
			return nil, fmt.Errorf("sensenova: cannot build request: %w", err)
		}
		httpReq.Header.Set("Authorization", "Bearer "+key)

		var out apiImageResponse
		if err := httpx.DoJSON(p.client, httpReq, Name, &out); err != nil {
			return nil, err
		}
		return &out, nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]provider.ImageResult, 0, len(payload.Data))
	for _, img := range payload.Data {
		if img.B64JSON == "" && img.URL == "" {
			continue
		}
		out = append(out, provider.ImageResult{
			B64JSON: img.B64JSON,
			URL:     img.URL,
			Format:  payload.OutputFormat,
			Size:    payload.Size,
		})
	}
	return out, nil
}

// buildRequest maps a normalised request onto the SenseNova body, filling the
// fields Open WebUI has no UI for from configuration.
func (p *Provider) buildRequest(req provider.ImageRequest, edit bool) apiImageRequest {
	body := apiImageRequest{
		Model:          firstNonEmpty(req.Model, p.opts.Model),
		Prompt:         req.Prompt,
		Size:           firstNonEmpty(req.Size, p.opts.Size),
		OutputFormat:   p.opts.OutputFormat,
		ResponseFormat: p.opts.ResponseFormat,
		Watermark:      ptr(p.opts.Watermark),
		PromptExtend:   ptr(p.opts.PromptExtend),
	}

	// The documented cap is one image per call; asking for more would be
	// rejected, so the request is normalised instead.
	if req.N > 0 && req.N <= maxImagesPerRequest {
		body.N = req.N
	}

	// self_correction is documented for generation only.
	if !edit {
		body.SelfCorrection = ptr(p.opts.SelfCorrection)
	}

	if edit {
		images := req.Images
		if len(images) > MaxEditImages {
			images = images[:MaxEditImages]
		}
		body.Images = make([]apiImageInput, 0, len(images))
		for _, img := range images {
			if img = strings.TrimSpace(img); img != "" {
				body.Images = append(body.Images, apiImageInput{ImageURL: img})
			}
		}
	}
	return body
}

func ptr[T any](v T) *T { return &v }

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
