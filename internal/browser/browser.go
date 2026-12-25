package browser

import "context"

// StateOptions configures how a browser page snapshot is captured.
type StateOptions struct {
	Diff     bool
	Depth    int
	Selector string
}

// StateResult contains the current page metadata and accessibility snapshot.
type StateResult struct {
	URL      string `json:"url"`
	Title    string `json:"title"`
	Snapshot string `json:"snapshot"`
	IsDiff   bool   `json:"is_diff"`
	Warning  string `json:"warning,omitempty"`
}

// ClickRequest identifies an element to click via ref or semantic locator.
type ClickRequest struct {
	Ref   string `json:"ref,omitempty"`
	Role  string `json:"role,omitempty"`
	Name  string `json:"name,omitempty"`
	Text  string `json:"text,omitempty"`
	Label string `json:"label,omitempty"`
	Exact bool   `json:"exact,omitempty"`
}

// WaitRequest specifies a condition to wait for in the browser.
type WaitRequest struct {
	Ref       string `json:"ref,omitempty"`
	Text      string `json:"text,omitempty"`
	URL       string `json:"url,omitempty"`
	Load      string `json:"load,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
}

// DialogRequest describes how to handle a JavaScript alert, confirm, or prompt dialog.
type DialogRequest struct {
	Action string `json:"action"`
	Text   string `json:"text,omitempty"`
}

// ActionResult reports the outcome and resulting page context of a browser action.
type ActionResult struct {
	OK           bool   `json:"ok"`
	URL          string `json:"url,omitempty"`
	Title        string `json:"title,omitempty"`
	DialogOpened bool   `json:"dialog_opened,omitempty"`
	Warning      string `json:"warning,omitempty"`
}

// NetworkOptions filters captured browser network inspection entries.
type NetworkOptions struct {
	Filter string `json:"filter,omitempty"`
	Status string `json:"status,omitempty"`
	Method string `json:"method,omitempty"`
}

// Browser defines the browser automation backend used by the HTTP control server.
type Browser interface {
	Start(ctx context.Context) error
	State(ctx context.Context, opts StateOptions) (StateResult, error)
	Open(ctx context.Context, targetURL string) (ActionResult, error)
	Click(ctx context.Context, req ClickRequest) (ActionResult, error)
	Fill(ctx context.Context, ref, value string) (ActionResult, error)
	Press(ctx context.Context, key string) (ActionResult, error)
	Select(ctx context.Context, ref, value string) (ActionResult, error)
	Wait(ctx context.Context, req WaitRequest) (ActionResult, error)
	Dialog(ctx context.Context, req DialogRequest) (ActionResult, error)
	Screenshot(ctx context.Context) ([]byte, error)
	DebugConsole(ctx context.Context) (string, error)
	DebugNetwork(ctx context.Context, opts NetworkOptions) (string, error)
	Detach(ctx context.Context) error
}
