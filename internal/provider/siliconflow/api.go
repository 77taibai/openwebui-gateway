package siliconflow

import (
	"encoding/json"
	"io"
)

// maxErrorBody caps how much of a failed response body is quoted in errors.
const maxErrorBody = 512

// maxResponseBytes caps how much of a successful response is read, so a
// misbehaving endpoint cannot exhaust memory.
const maxResponseBytes = 32 << 20

// apiEmbeddingRequest is the SiliconFlow /v1/embeddings request body.
//
// The gateway always sends encoding_format "float" so the response shape does
// not depend on an undocumented base64 byte order; base64 is produced locally
// when a caller asks for it.
type apiEmbeddingRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
	User           string   `json:"user,omitempty"`
	Truncate       string   `json:"truncate,omitempty"`
}

// apiEmbeddingResponse is the SiliconFlow /v1/embeddings response envelope.
type apiEmbeddingResponse struct {
	Object string         `json:"object"`
	Model  string         `json:"model"`
	Data   []apiEmbedding `json:"data"`
	Usage  apiUsage       `json:"usage"`
}

// apiEmbedding is one embedding vector.
type apiEmbedding struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float32 `json:"embedding"`
}

// apiUsage is the token accounting. SiliconFlow also reports image_tokens for
// multimodal embedding models; it is ignored because bge-m3 is text only.
type apiUsage struct {
	PromptTokens int `json:"prompt_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// apiError is the SiliconFlow error envelope for non-string error bodies.
//
// The documented 400 shape is {"code":..., "message":..., "data":...}, while
// 401 returns a bare JSON string. Both are decoded so the message can be
// forwarded to the client.
type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data"`
}

// decodeJSON decodes one JSON value into out.
func decodeJSON(r io.Reader, out any) error {
	dec := json.NewDecoder(io.LimitReader(r, maxResponseBytes))
	if err := dec.Decode(out); err != nil {
		return err
	}
	return nil
}

// readLimited reads at most maxErrorBody bytes, for embedding in an error.
func readLimited(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, maxErrorBody))
	if err != nil {
		return ""
	}
	return string(b)
}
