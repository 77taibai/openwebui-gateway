package owui

// UserHeaders is the user identity Open WebUI forwards on search calls.
type UserHeaders struct {
	Name   string
	ID     string
	Email  string
	Role   string
	ChatID string
}

// Header names forwarded by Open WebUI.
const (
	HeaderUserAgent = "User-Agent"
	HeaderUserName  = "X-OpenWebUI-User-Name"
	HeaderUserID    = "X-OpenWebUI-User-Id"
	HeaderUserEmail = "X-OpenWebUI-User-Email"
	HeaderUserRole  = "X-OpenWebUI-User-Role"
	HeaderChatID    = "X-OpenWebUI-Chat-Id"
)
