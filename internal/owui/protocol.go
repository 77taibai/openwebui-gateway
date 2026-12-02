// Package owui implements the two HTTP endpoints Open WebUI expects from an
// `external` web search provider.
//
// Open WebUI is deliberately strict about these shapes:
//
//   - both responses must be a top-level JSON array;
//   - POST /search items need a non-null `link`, otherwise Open WebUI throws
//     away the whole response;
//   - POST /fetch items must echo the requested URL verbatim in
//     metadata.source, otherwise Open WebUI drops the page;
//   - any non-2xx response makes Open WebUI discard the request, so failures
//     are reported as 200 with an empty array and logged on this side.
package owui

// Image endpoint paths, appended to the base URL configured in Open WebUI.
// They mirror the OpenAI images API so Open WebUI needs no special case.
const (
	ImageGenerationsPath = "/images/generations"
	ImageEditsPath       = "/images/edits"
	ModelsPath           = "/models"
	ModelInfoPath        = "/model/info"
)

// SearchRequest is the body Open WebUI posts to the search endpoint.
type SearchRequest struct {
	Query string `json:"query"`
	Count int    `json:"count"`
}

// SearchResult is one element of the search response array. Only these three
// fields are read by Open WebUI; anything else is discarded.
type SearchResult struct {
	Link    string  `json:"link"`
	Title   *string `json:"title"`
	Snippet *string `json:"snippet"`
}

// FetchRequest is the body Open WebUI posts to the loader endpoint.
type FetchRequest struct {
	URLs []string `json:"urls"`
}

// FetchResult is one element of the loader response array.
type FetchResult struct {
	PageContent string        `json:"page_content"`
	Metadata    FetchMetadata `json:"metadata"`
}

// FetchMetadata carries the source URL that Open WebUI matches against the
// links it asked for.
type FetchMetadata struct {
	Source string `json:"source"`
	Title  string `json:"title,omitempty"`
}

// ImageRequest is the JSON body Open WebUI posts to /images/generations.
// Unknown fields are ignored, so extra OpenAI parameters such as quality or
// style do not fail the request.
type ImageRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	ResponseFormat string `json:"response_format"`
	// Quality, Style, Background and OutputFormat are accepted so a caller that
	// sends them is not rejected; SenseNova has no equivalent and they are
	// dropped.
	Quality      string `json:"quality"`
	Style        string `json:"style"`
	Background   string `json:"background"`
	OutputFormat string `json:"output_format"`
}

// ImageEditRequest is the multipart form Open WebUI posts to /images/edits.
// Images are data URLs or public URLs, one per uploaded file field.
type ImageEditRequest struct {
	Model          string
	Prompt         string
	N              int
	Size           string
	ResponseFormat string
	Images         []string
}

// ImageResponse is the OpenAI images response. Open WebUI reads only data[],
// taking b64_json when present and otherwise fetching url.
type ImageResponse struct {
	Created int64        `json:"created"`
	Data    []ImageDatum `json:"data"`
}

// ImageDatum is one generated image.
type ImageDatum struct {
	B64JSON string `json:"b64_json,omitempty"`
	URL     string `json:"url,omitempty"`
}

// ImageModel is one entry in the /models response. Open WebUI lists image
// models through /models and, optionally, /model/info.
type ImageModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// ImageModelList is the /models response envelope.
type ImageModelList struct {
	Object string       `json:"object"`
	Data   []ImageModel `json:"data"`
}

// ImageModelInfo is one entry in the /model/info response, which is how an
// OpenAI-compatible server tells Open WebUI that a model can generate images
// and/or edit them.
type ImageModelInfo struct {
	ModelName string                `json:"model_name"`
	ModelInfo ImageModelInfoDetails `json:"model_info"`
}

// ImageModelInfoDetails carries the capability flags Open WebUI reads.
type ImageModelInfoDetails struct {
	Mode               string   `json:"mode"`
	SupportedEndpoints []string `json:"supported_endpoints"`
}

// ImageModelInfoList is the /model/info response envelope.
type ImageModelInfoList struct {
	Data []ImageModelInfo `json:"data"`
}
