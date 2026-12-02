package sensenova

// apiImageRequest is the SenseNova request body shared by
// /v1/images/generations and /v1/images/edits.
//
// The API is JSON rather than the multipart body the OpenAI edits endpoint
// uses, and reference images are passed as an array of objects.
type apiImageRequest struct {
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	Images         []apiImageInput `json:"images,omitempty"`
	N              int             `json:"n,omitempty"`
	Size           string          `json:"size,omitempty"`
	OutputFormat   string          `json:"output_format,omitempty"`
	ResponseFormat string          `json:"response_format,omitempty"`
	Watermark      *bool           `json:"watermark,omitempty"`
	PromptExtend   *bool           `json:"prompt_extend,omitempty"`
	SelfCorrection *bool           `json:"self_correction,omitempty"`
}

// apiImageInput is one reference image for an edit. SenseNova accepts a public
// URL or a full data URL, never a bare base64 string.
type apiImageInput struct {
	ImageURL string `json:"image_url"`
}

// apiImageResponse is the SenseNova response envelope. data[] carries exactly
// one of url and b64_json, depending on response_format.
type apiImageResponse struct {
	Created      int64          `json:"created"`
	Data         []apiImage     `json:"data"`
	OutputFormat string         `json:"output_format"`
	Size         string         `json:"size"`
	Usage        *apiImageUsage `json:"usage,omitempty"`
}

// apiImage is one generated image.
type apiImage struct {
	URL     string `json:"url"`
	B64JSON string `json:"b64_json"`
}

// apiImageUsage is the token accounting SenseNova returns. It is decoded so a
// future change of shape cannot break the response, but the gateway does not
// forward it because Open WebUI ignores it.
type apiImageUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}
