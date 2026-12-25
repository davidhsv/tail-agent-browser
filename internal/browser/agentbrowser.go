package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
)

const (
	agentBrowserBinary   = "agent-browser"
	attachDefaultTimeout = 30 * time.Second
	defaultWaitTimeoutMS = 10000
)

var (
	// ErrInvalidInput indicates a caller provided invalid or incomplete parameters.
	ErrInvalidInput = errors.New("invalid input")
	// ErrCommandFailed indicates an agent-browser CLI invocation failed.
	ErrCommandFailed = errors.New("agent-browser command failed")
	// ErrTabGone indicates the pinned browser tab was closed or no longer exists.
	ErrTabGone = errors.New("pinned tab was closed")
	// ErrDetached indicates the browser session has already been detached.
	ErrDetached = errors.New("browser session is detached")
)

// AgentBrowser implements Browser by invoking the agent-browser CLI.
type AgentBrowser struct {
	exec execx.Executor
	cfg  config.Config

	mu       sync.Mutex
	detached bool
}

var _ Browser = (*AgentBrowser)(nil)

// NewAgentBrowser returns a Browser backed by the agent-browser CLI.
func NewAgentBrowser(exec execx.Executor, cfg config.Config) *AgentBrowser {
	if exec == nil {
		exec = execx.NewOSExecutor()
	}
	return &AgentBrowser{
		exec: exec,
		cfg:  cfg,
	}
}

type cliEnvelope struct {
	Success      *bool           `json:"success"`
	Data         json.RawMessage `json:"data"`
	Error        string          `json:"error"`
	Code         string          `json:"code"`
	Warning      string          `json:"warning"`
	DialogOpened bool            `json:"dialogOpened"`
}

type cliResponse struct {
	envelope  cliEnvelope
	hasJSON   bool
	plainText string
}

type commandError struct {
	code    string
	message string
	cause   error
}

func (e *commandError) Error() string {
	switch {
	case e.code != "" && e.message != "":
		return fmt.Sprintf("%s (%s): %s", ErrCommandFailed.Error(), e.code, e.message)
	case e.message != "":
		return fmt.Sprintf("%s: %s", ErrCommandFailed.Error(), e.message)
	case e.cause != nil:
		return fmt.Sprintf("%s: %v", ErrCommandFailed.Error(), e.cause)
	default:
		return ErrCommandFailed.Error()
	}
}

func (e *commandError) Unwrap() []error {
	if e.cause != nil {
		return []error{ErrCommandFailed, e.cause}
	}
	return []error{ErrCommandFailed}
}

func (b *AgentBrowser) isDetached() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.detached
}

func (b *AgentBrowser) setDetached(v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.detached = v
}

func (b *AgentBrowser) baseGlobalFlags() []string {
	return []string{
		"--session", b.cfg.Session,
		"--json",
		"--content-boundaries",
	}
}

func (b *AgentBrowser) run(ctx context.Context, extraGlobalFlags []string, subcmdArgs ...string) (cliResponse, error) {
	args := make([]string, 0, 4+len(extraGlobalFlags)+len(subcmdArgs))
	args = append(args, b.baseGlobalFlags()...)
	args = append(args, extraGlobalFlags...)
	args = append(args, subcmdArgs...)

	res, runErr := b.exec.Run(ctx, agentBrowserBinary, args, nil)
	return parseCLIResponse(res, runErr)
}

func parseCLIResponse(res execx.CmdResult, runErr error) (cliResponse, error) {
	trimmedOut := bytes.TrimSpace(res.Stdout)
	trimmedErr := bytes.TrimSpace(res.Stderr)

	var env cliEnvelope
	if len(trimmedOut) > 0 && trimmedOut[0] == '{' {
		if err := json.Unmarshal(trimmedOut, &env); err == nil && env.Success != nil {
			if !*env.Success {
				msg := strings.TrimSpace(env.Error)
				if msg == "" {
					msg = string(trimmedErr)
				}
				if strings.EqualFold(env.Code, "tab_gone") {
					if msg == "" {
						return cliResponse{}, ErrTabGone
					}
					return cliResponse{}, fmt.Errorf("%w: %s", ErrTabGone, msg)
				}
				return cliResponse{}, &commandError{
					code:    env.Code,
					message: msg,
					cause:   runErr,
				}
			}
			return cliResponse{
				envelope:  env,
				hasJSON:   true,
				plainText: string(trimmedOut),
			}, nil
		}
	}

	if runErr != nil {
		msg := string(trimmedErr)
		if msg == "" {
			msg = string(trimmedOut)
		}
		if strings.Contains(strings.ToLower(msg), "tab_gone") {
			return cliResponse{}, fmt.Errorf("%w: %s", ErrTabGone, msg)
		}
		return cliResponse{}, &commandError{
			message: msg,
			cause:   runErr,
		}
	}

	return cliResponse{
		plainText: string(trimmedOut),
	}, nil
}

// Start initializes the browser session in attach or isolated mode.
func (b *AgentBrowser) Start(ctx context.Context) error {
	switch b.cfg.Mode {
	case config.ModeAttach:
		runCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			runCtx, cancel = context.WithTimeout(ctx, attachDefaultTimeout)
			defer cancel()
		}

		var flags []string
		if strings.TrimSpace(b.cfg.CDP) != "" {
			flags = append(flags, "--cdp", strings.TrimSpace(b.cfg.CDP))
		} else {
			flags = append(flags, "--auto-connect")
		}
		if b.cfg.PinTab {
			flags = append(flags, "--pin-tab")
		}
		// Never pass --allowed-domains in attach mode: agent-browser rejects it.

		if _, err := b.run(runCtx, flags, "get", "url"); err != nil {
			return err
		}
		b.setDetached(false)
		return nil

	case config.ModeIsolated:
		var flags []string
		if b.cfg.Headed {
			flags = append(flags, "--headed")
		}
		if len(b.cfg.AllowDomains) > 0 {
			flags = append(flags, "--allowed-domains", strings.Join(b.cfg.AllowDomains, ","))
		}

		if _, err := b.run(ctx, flags, "open", "about:blank"); err != nil {
			return err
		}
		b.setDetached(false)
		return nil

	default:
		return fmt.Errorf("%w: unsupported browser mode %q", ErrInvalidInput, b.cfg.Mode)
	}
}

// State retrieves the current page URL, title, and interactive accessibility snapshot or diff.
func (b *AgentBrowser) State(ctx context.Context, opts StateOptions) (StateResult, error) {
	if b.isDetached() {
		return StateResult{}, ErrDetached
	}

	urlResp, err := b.run(ctx, nil, "get", "url")
	if err != nil {
		return StateResult{}, err
	}
	titleResp, err := b.run(ctx, nil, "get", "title")
	if err != nil {
		return StateResult{}, err
	}

	snapFlags := buildSnapshotFlags(opts)
	var (
		snapResp cliResponse
		isDiff   bool
	)

	if opts.Diff {
		diffArgs := append([]string{"diff", "snapshot", "-i"}, snapFlags...)
		snapResp, err = b.run(ctx, nil, diffArgs...)
		if err != nil {
			if isNoBaselineError(err) {
				fullArgs := append([]string{"snapshot", "-i"}, snapFlags...)
				snapResp, err = b.run(ctx, nil, fullArgs...)
				if err != nil {
					return StateResult{}, err
				}
				isDiff = false
			} else {
				return StateResult{}, err
			}
		} else {
			isDiff = true
		}
	} else {
		fullArgs := append([]string{"snapshot", "-i"}, snapFlags...)
		snapResp, err = b.run(ctx, nil, fullArgs...)
		if err != nil {
			return StateResult{}, err
		}
		isDiff = false
	}

	pageURL := extractStringField(urlResp, "url", "value", "result", "text")
	title := extractStringField(titleResp, "title", "value", "result", "text")
	var snapshot string
	if isDiff {
		snapshot = extractSnapshotText(snapResp, "diff", "snapshot", "output", "text")
	} else {
		snapshot = extractSnapshotText(snapResp, "snapshot", "diff", "output", "text")
	}

	warning := combineWarnings(
		extractWarning(urlResp),
		extractWarning(titleResp),
		extractWarning(snapResp),
	)

	return StateResult{
		URL:      pageURL,
		Title:    title,
		Snapshot: snapshot,
		IsDiff:   isDiff,
		Warning:  warning,
	}, nil
}

// Open navigates the active browser tab to targetURL.
func (b *AgentBrowser) Open(ctx context.Context, targetURL string) (ActionResult, error) {
	if b.isDetached() {
		return ActionResult{}, ErrDetached
	}
	if strings.TrimSpace(targetURL) == "" {
		return ActionResult{}, fmt.Errorf("%w: target URL cannot be empty", ErrInvalidInput)
	}

	resp, err := b.run(ctx, nil, "open", targetURL)
	if err != nil {
		return ActionResult{}, err
	}
	return parseActionResult(resp), nil
}

// Click clicks an element identified by ref or semantic locator.
func (b *AgentBrowser) Click(ctx context.Context, req ClickRequest) (ActionResult, error) {
	if b.isDetached() {
		return ActionResult{}, ErrDetached
	}

	var args []string
	switch {
	case req.Ref != "":
		args = []string{"click", req.Ref}
	case req.Role != "":
		args = []string{"find", "role", req.Role}
		if req.Name != "" {
			args = append(args, "--name", req.Name)
		}
		if req.Exact {
			args = append(args, "--exact")
		}
		args = append(args, "click")
	case req.Text != "":
		args = []string{"find", "text", req.Text}
		if req.Exact {
			args = append(args, "--exact")
		}
		args = append(args, "click")
	case req.Label != "":
		args = []string{"find", "label", req.Label}
		if req.Exact {
			args = append(args, "--exact")
		}
		args = append(args, "click")
	default:
		return ActionResult{}, fmt.Errorf("%w: click requires ref, role, text, or label", ErrInvalidInput)
	}

	resp, err := b.run(ctx, nil, args...)
	if err != nil {
		return ActionResult{}, err
	}
	return parseActionResult(resp), nil
}

// Fill clears and enters value into the element identified by ref.
func (b *AgentBrowser) Fill(ctx context.Context, ref, value string) (ActionResult, error) {
	if b.isDetached() {
		return ActionResult{}, ErrDetached
	}
	if strings.TrimSpace(ref) == "" {
		return ActionResult{}, fmt.Errorf("%w: fill requires a non-empty ref", ErrInvalidInput)
	}

	resp, err := b.run(ctx, nil, "fill", ref, "--", value)
	if err != nil {
		return ActionResult{}, err
	}
	return parseActionResult(resp), nil
}

// Press sends a keyboard key press to the active page.
func (b *AgentBrowser) Press(ctx context.Context, key string) (ActionResult, error) {
	if b.isDetached() {
		return ActionResult{}, ErrDetached
	}
	if strings.TrimSpace(key) == "" {
		return ActionResult{}, fmt.Errorf("%w: press requires a non-empty key", ErrInvalidInput)
	}

	resp, err := b.run(ctx, nil, "press", key)
	if err != nil {
		return ActionResult{}, err
	}
	return parseActionResult(resp), nil
}

// Select selects an option value in the element identified by ref.
func (b *AgentBrowser) Select(ctx context.Context, ref, value string) (ActionResult, error) {
	if b.isDetached() {
		return ActionResult{}, ErrDetached
	}
	if strings.TrimSpace(ref) == "" {
		return ActionResult{}, fmt.Errorf("%w: select requires a non-empty ref", ErrInvalidInput)
	}
	if strings.TrimSpace(value) == "" {
		return ActionResult{}, fmt.Errorf("%w: select requires a non-empty value", ErrInvalidInput)
	}

	resp, err := b.run(ctx, nil, "select", ref, value)
	if err != nil {
		return ActionResult{}, err
	}
	return parseActionResult(resp), nil
}

// Wait waits for exactly one condition (ref, text, URL, or load state).
func (b *AgentBrowser) Wait(ctx context.Context, req WaitRequest) (ActionResult, error) {
	if b.isDetached() {
		return ActionResult{}, ErrDetached
	}

	count := 0
	if req.Ref != "" {
		count++
	}
	if req.Text != "" {
		count++
	}
	if req.URL != "" {
		count++
	}
	if req.Load != "" {
		count++
	}
	if count != 1 {
		return ActionResult{}, fmt.Errorf("%w: wait requires exactly one of ref, text, url, or load", ErrInvalidInput)
	}

	timeoutMS := req.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = defaultWaitTimeoutMS
	}
	timeoutStr := strconv.Itoa(timeoutMS)

	var args []string
	switch {
	case req.Ref != "":
		if strings.TrimSpace(req.Ref) == "" {
			return ActionResult{}, fmt.Errorf("%w: wait ref cannot be blank", ErrInvalidInput)
		}
		args = []string{"wait", req.Ref, "--timeout", timeoutStr}
	case req.Text != "":
		args = []string{"wait", "--text", req.Text, "--timeout", timeoutStr}
	case req.URL != "":
		if strings.TrimSpace(req.URL) == "" {
			return ActionResult{}, fmt.Errorf("%w: wait url cannot be blank", ErrInvalidInput)
		}
		args = []string{"wait", "--url", req.URL, "--timeout", timeoutStr}
	case req.Load != "":
		switch req.Load {
		case "load", "domcontentloaded", "networkidle":
		default:
			return ActionResult{}, fmt.Errorf("%w: invalid wait load state %q (must be load, domcontentloaded, or networkidle)", ErrInvalidInput, req.Load)
		}
		args = []string{"wait", "--load", req.Load, "--timeout", timeoutStr}
	}

	resp, err := b.run(ctx, nil, args...)
	if err != nil {
		return ActionResult{}, err
	}
	return parseActionResult(resp), nil
}

// Dialog accepts or dismisses an open JavaScript dialog.
func (b *AgentBrowser) Dialog(ctx context.Context, req DialogRequest) (ActionResult, error) {
	if b.isDetached() {
		return ActionResult{}, ErrDetached
	}

	switch req.Action {
	case "accept", "dismiss":
	default:
		return ActionResult{}, fmt.Errorf("%w: dialog action must be accept or dismiss, got %q", ErrInvalidInput, req.Action)
	}

	args := []string{"dialog", req.Action}
	if req.Text != "" {
		args = append(args, req.Text)
	}

	resp, err := b.run(ctx, nil, args...)
	if err != nil {
		return ActionResult{}, err
	}
	return parseActionResult(resp), nil
}

// Screenshot captures a PNG screenshot of the current page and returns its bytes.
func (b *AgentBrowser) Screenshot(ctx context.Context) ([]byte, error) {
	if b.isDetached() {
		return nil, ErrDetached
	}

	tmpFile, err := os.CreateTemp("", "tail-agent-browser-*.png")
	if err != nil {
		return nil, fmt.Errorf("create temp screenshot file: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("close temp screenshot file: %w", err)
	}
	defer os.Remove(tmpPath)

	resp, err := b.run(ctx, nil, "screenshot", tmpPath)
	if err != nil {
		return nil, err
	}

	readPath := tmpPath
	if resp.hasJSON {
		if returnedPath := extractObjectString(resp.envelope.Data, "path", "file"); returnedPath != "" {
			readPath = returnedPath
			if readPath != tmpPath {
				defer os.Remove(readPath)
			}
		}
	}

	data, err := os.ReadFile(readPath)
	if err != nil {
		return nil, fmt.Errorf("read screenshot file %s: %w", readPath, err)
	}
	return data, nil
}

// DebugConsole returns a concise plain-text report of recent browser console entries and page errors.
func (b *AgentBrowser) DebugConsole(ctx context.Context) (string, error) {
	if b.isDetached() {
		return "", ErrDetached
	}

	consoleResp, err := b.run(ctx, nil, "console")
	if err != nil {
		return "", err
	}
	errorsResp, err := b.run(ctx, nil, "errors")
	if err != nil {
		return "", err
	}

	consoleLines := formatConsoleEntries(consoleResp)
	errorLines := formatErrorEntries(errorsResp)

	var out strings.Builder
	out.WriteString("Console:\n")
	if len(consoleLines) == 0 {
		out.WriteString("(none)\n")
	} else {
		for _, line := range consoleLines {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}

	out.WriteString("\nErrors:\n")
	if len(errorLines) == 0 {
		out.WriteString("(none)")
	} else {
		out.WriteString(strings.Join(errorLines, "\n"))
	}

	return out.String(), nil
}

// DebugNetwork returns a concise formatted summary of captured browser network requests.
func (b *AgentBrowser) DebugNetwork(ctx context.Context, opts NetworkOptions) (string, error) {
	if b.isDetached() {
		return "", ErrDetached
	}

	args := []string{"network", "requests"}
	if opts.Filter != "" {
		args = append(args, "--filter", opts.Filter)
	}
	if opts.Status != "" {
		args = append(args, "--status", opts.Status)
	}
	if opts.Method != "" {
		args = append(args, "--method", opts.Method)
	}

	resp, err := b.run(ctx, nil, args...)
	if err != nil {
		return "", err
	}

	lines := formatNetworkEntries(resp)
	if len(lines) == 0 {
		return "(no network requests)", nil
	}
	return strings.Join(lines, "\n"), nil
}

// Detach closes/detaches the agent-browser session idempotently.
func (b *AgentBrowser) Detach(ctx context.Context) error {
	if b.isDetached() {
		return nil
	}

	_, err := b.run(ctx, nil, "close")
	if err != nil {
		if isAlreadyDetachedError(err) {
			b.setDetached(true)
			return nil
		}
		return err
	}

	b.setDetached(true)
	return nil
}

func buildSnapshotFlags(opts StateOptions) []string {
	var flags []string
	if opts.Depth > 0 {
		flags = append(flags, "-d", strconv.Itoa(opts.Depth))
	}
	if sel := strings.TrimSpace(opts.Selector); sel != "" {
		flags = append(flags, "-s", sel)
	}
	return flags
}

func isNoBaselineError(err error) bool {
	var cmdErr *commandError
	if errors.As(err, &cmdErr) {
		code := strings.ToLower(strings.TrimSpace(cmdErr.code))
		if code == "no_baseline" || code == "baseline_mismatch" {
			return true
		}
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "no_baseline") ||
		strings.Contains(lower, "baseline_mismatch") ||
		strings.Contains(lower, "no baseline") ||
		strings.Contains(lower, "baseline mismatch") ||
		strings.Contains(lower, "no previous snapshot")
}

func isAlreadyDetachedError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"not running",
		"no active",
		"no session",
		"session not found",
		"already closed",
		"already detached",
		"not connected",
		"socket not found",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func parseActionResult(resp cliResponse) ActionResult {
	res := ActionResult{
		OK:           true,
		DialogOpened: resp.envelope.DialogOpened,
		Warning:      extractWarning(resp),
	}

	if resp.hasJSON && len(resp.envelope.Data) > 0 {
		res.URL = extractObjectString(resp.envelope.Data, "url")
		res.Title = extractObjectString(resp.envelope.Data, "title")
		var obj map[string]any
		if err := json.Unmarshal(resp.envelope.Data, &obj); err == nil {
			if v, ok := obj["dialogOpened"].(bool); ok && v {
				res.DialogOpened = true
			}
			if v, ok := obj["dialog_opened"].(bool); ok && v {
				res.DialogOpened = true
			}
		}
	}

	return res
}

func extractWarning(resp cliResponse) string {
	if !resp.hasJSON {
		return ""
	}
	if w := strings.TrimSpace(resp.envelope.Warning); w != "" {
		return w
	}
	return extractObjectString(resp.envelope.Data, "warning")
}

func combineWarnings(warnings ...string) string {
	var parts []string
	seen := make(map[string]struct{}, len(warnings))
	for _, w := range warnings {
		trimmed := strings.TrimSpace(w)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		parts = append(parts, trimmed)
	}
	return strings.Join(parts, "; ")
}

func extractStringField(resp cliResponse, keys ...string) string {
	if resp.hasJSON {
		if v := extractStringFromRaw(resp.envelope.Data, keys...); v != "" {
			return v
		}
		return ""
	}
	return strings.TrimSpace(resp.plainText)
}

func extractObjectString(raw json.RawMessage, keys ...string) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}

	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		for _, key := range keys {
			if val, ok := obj[key]; ok {
				if str, ok := val.(string); ok {
					return str
				}
			}
		}
	}
	return ""
}

func extractStringFromRaw(raw json.RawMessage, keys ...string) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}

	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return s
	}

	return extractObjectString(trimmed, keys...)
}

func extractSnapshotText(resp cliResponse, keys ...string) string {
	if !resp.hasJSON {
		return resp.plainText
	}
	if s := extractStringFromRaw(resp.envelope.Data, keys...); s != "" {
		return s
	}

	trimmed := bytes.TrimSpace(resp.envelope.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}

	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		if unchanged, ok := obj["unchanged"].(bool); ok && unchanged {
			return "(unchanged)"
		}
	}
	return string(trimmed)
}

func formatConsoleEntries(resp cliResponse) []string {
	if !resp.hasJSON {
		return splitNonEmptyLines(resp.plainText)
	}
	items := extractList(resp.envelope.Data, "messages", "entries", "logs", "console")
	if items == nil {
		if s := extractStringFromRaw(resp.envelope.Data, "output", "text"); s != "" {
			return splitNonEmptyLines(s)
		}
		return nil
	}

	lines := make([]string, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				lines = append(lines, v)
			}
		case map[string]any:
			level := firstString(v, "type", "level")
			text := firstString(v, "text", "message")
			if text == "" {
				if args, ok := v["args"]; ok {
					text = compactJSON(args)
				} else {
					text = compactJSON(v)
				}
			}
			if level != "" {
				lines = append(lines, fmt.Sprintf("[%s] %s", level, text))
			} else {
				lines = append(lines, text)
			}
		default:
			lines = append(lines, compactJSON(v))
		}
	}
	return lines
}

func formatErrorEntries(resp cliResponse) []string {
	if !resp.hasJSON {
		return splitNonEmptyLines(resp.plainText)
	}
	items := extractList(resp.envelope.Data, "errors", "entries", "messages")
	if items == nil {
		if s := extractStringFromRaw(resp.envelope.Data, "output", "text"); s != "" {
			return splitNonEmptyLines(s)
		}
		return nil
	}

	lines := make([]string, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				lines = append(lines, v)
			}
		case map[string]any:
			msg := firstString(v, "message", "text", "error")
			if msg == "" {
				msg = compactJSON(v)
			}
			if loc := firstString(v, "url", "location"); loc != "" {
				lines = append(lines, fmt.Sprintf("%s (%s)", msg, loc))
			} else {
				lines = append(lines, msg)
			}
		default:
			lines = append(lines, compactJSON(v))
		}
	}
	return lines
}

func formatNetworkEntries(resp cliResponse) []string {
	if !resp.hasJSON {
		return splitNonEmptyLines(resp.plainText)
	}
	items := extractList(resp.envelope.Data, "requests", "entries", "items")
	if items == nil {
		if s := extractStringFromRaw(resp.envelope.Data, "output", "text"); s != "" {
			return splitNonEmptyLines(s)
		}
		return nil
	}

	lines := make([]string, 0, len(items))
	for _, item := range items {
		switch v := item.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				lines = append(lines, v)
			}
		case map[string]any:
			method := firstString(v, "method")
			url := firstString(v, "url")
			status := formatStatus(v["status"])
			resType := firstString(v, "resourceType", "type")
			failure := firstString(v, "failure", "error")

			var parts []string
			if method != "" {
				parts = append(parts, method)
			}
			if status != "" {
				parts = append(parts, status)
			}
			if url != "" {
				parts = append(parts, url)
			}
			if resType != "" {
				parts = append(parts, "("+resType+")")
			}
			if failure != "" {
				parts = append(parts, "["+failure+"]")
			}
			if len(parts) == 0 {
				lines = append(lines, compactJSON(v))
			} else {
				lines = append(lines, strings.Join(parts, " "))
			}
		default:
			lines = append(lines, compactJSON(v))
		}
	}
	return lines
}

func extractList(raw json.RawMessage, keys ...string) []any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	var arr []any
	if err := json.Unmarshal(trimmed, &arr); err == nil {
		return arr
	}

	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		for _, k := range keys {
			if val, ok := obj[k]; ok {
				if list, ok := val.([]any); ok {
					return list
				}
			}
		}
	}
	return nil
}

func firstString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func formatStatus(val any) string {
	switch v := val.(type) {
	case float64:
		if v == 0 {
			return ""
		}
		return strconv.Itoa(int(v))
	case int:
		if v == 0 {
			return ""
		}
		return strconv.Itoa(v)
	case string:
		return strings.TrimSpace(v)
	default:
		return ""
	}
}

func splitNonEmptyLines(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	rawLines := strings.Split(s, "\n")
	var out []string
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func compactJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
