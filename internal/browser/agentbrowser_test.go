package browser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
)

type recordedCall struct {
	name        string
	args        []string
	env         []string
	hasDeadline bool
	remaining   time.Duration
}

type fakeExecutor struct {
	mu      sync.Mutex
	calls   []recordedCall
	handler func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error)
}

func (f *fakeExecutor) LookPath(file string) (string, error) {
	return "/usr/local/bin/" + file, nil
}

func (f *fakeExecutor) Run(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
	call := recordedCall{
		name: name,
		args: append([]string(nil), args...),
		env:  append([]string(nil), env...),
	}
	if dl, ok := ctx.Deadline(); ok {
		call.hasDeadline = true
		call.remaining = time.Until(dl)
	}

	f.mu.Lock()
	f.calls = append(f.calls, call)
	handler := f.handler
	f.mu.Unlock()

	if handler != nil {
		return handler(ctx, name, args, env)
	}
	return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{}}`)}, nil
}

func (f *fakeExecutor) Start(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
	return nil, errors.New("unexpected Start call")
}

func (f *fakeExecutor) recorded() []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func defaultAttachConfig() config.Config {
	return config.Config{
		Mode:    config.ModeAttach,
		PinTab:  true,
		Session: "test-sess",
	}
}

func TestStartAttachAutoConnectAndPinTab(t *testing.T) {
	exec := &fakeExecutor{}
	cfg := config.Config{
		Mode:         config.ModeAttach,
		PinTab:       true,
		Session:      "sess-attach",
		AllowDomains: []string{"example.com", "*.example.com"}, // MUST NOT be passed in attach mode
	}

	b := NewAgentBrowser(exec, cfg)
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	calls := exec.recorded()
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	got := calls[0]
	wantArgs := []string{
		"--session", "sess-attach",
		"--json",
		"--content-boundaries",
		"--auto-connect",
		"--pin-tab",
		"get", "url",
	}
	if got.name != "agent-browser" {
		t.Fatalf("expected binary agent-browser, got %q", got.name)
	}
	if !reflect.DeepEqual(got.args, wantArgs) {
		t.Fatalf("args mismatch:\n got: %v\nwant: %v", got.args, wantArgs)
	}
	if !got.hasDeadline || got.remaining < 25*time.Second {
		t.Fatalf("expected attach timeout >= 25s, got hasDeadline=%v remaining=%v", got.hasDeadline, got.remaining)
	}
	for _, arg := range got.args {
		if arg == "--allowed-domains" {
			t.Fatalf("attach mode must never pass --allowed-domains: %v", got.args)
		}
	}
}

func TestStartAttachExplicitCDPAndRespectsShorterDeadline(t *testing.T) {
	exec := &fakeExecutor{}
	cfg := config.Config{
		Mode:    config.ModeAttach,
		CDP:     "9222",
		PinTab:  false,
		Session: "sess-cdp",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	b := NewAgentBrowser(exec, cfg)
	if err := b.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	calls := exec.recorded()
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	wantArgs := []string{
		"--session", "sess-cdp",
		"--json",
		"--content-boundaries",
		"--cdp", "9222",
		"get", "url",
	}
	if !reflect.DeepEqual(calls[0].args, wantArgs) {
		t.Fatalf("args mismatch:\n got: %v\nwant: %v", calls[0].args, wantArgs)
	}
	if !calls[0].hasDeadline || calls[0].remaining > 4*time.Second {
		t.Fatalf("expected shorter caller deadline preserved, got %v", calls[0].remaining)
	}
}

func TestStartIsolatedHeadedAndAllowedDomains(t *testing.T) {
	exec := &fakeExecutor{}
	cfg := config.Config{
		Mode:         config.ModeIsolated,
		Headed:       true,
		AllowDomains: []string{"example.com", "*.example.org"},
		Session:      "sess-iso",
	}

	b := NewAgentBrowser(exec, cfg)
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	calls := exec.recorded()
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	wantArgs := []string{
		"--session", "sess-iso",
		"--json",
		"--content-boundaries",
		"--headed",
		"--allowed-domains", "example.com,*.example.org",
		"open", "about:blank",
	}
	if !reflect.DeepEqual(calls[0].args, wantArgs) {
		t.Fatalf("args mismatch:\n got: %v\nwant: %v", calls[0].args, wantArgs)
	}
}

func TestStartInvalidMode(t *testing.T) {
	b := NewAgentBrowser(&fakeExecutor{}, config.Config{Mode: "bogus", Session: "s"})
	err := b.Start(context.Background())
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput, got %v", err)
	}
}

func TestStateFullSnapshotAndPlainTextFallback(t *testing.T) {
	step := 0
	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			step++
			switch step {
			case 1:
				return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{"url":"https://example.com"}}`)}, nil
			case 2:
				// Plain-text fallback for title
				return execx.CmdResult{Stdout: []byte("Example Domain\n")}, nil
			case 3:
				return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{"snapshot":"- button \"OK\" [ref=e1]"},"warning":"dialog pending"}`)}, nil
			default:
				return execx.CmdResult{}, errors.New("unexpected call")
			}
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	got, err := b.State(context.Background(), StateOptions{
		Diff:     false,
		Depth:    3,
		Selector: "#main",
	})
	if err != nil {
		t.Fatalf("State failed: %v", err)
	}

	if got.URL != "https://example.com" || got.Title != "Example Domain" {
		t.Fatalf("unexpected metadata: %+v", got)
	}
	if got.Snapshot != `- button "OK" [ref=e1]` || got.IsDiff {
		t.Fatalf("unexpected snapshot: %+v", got)
	}
	if got.Warning != "dialog pending" {
		t.Fatalf("expected warning, got %q", got.Warning)
	}

	calls := exec.recorded()
	wantSnapArgs := []string{
		"--session", "test-sess", "--json", "--content-boundaries",
		"snapshot", "-i", "-d", "3", "-s", "#main",
	}
	if !reflect.DeepEqual(calls[2].args, wantSnapArgs) {
		t.Fatalf("snapshot args mismatch:\n got: %v\nwant: %v", calls[2].args, wantSnapArgs)
	}
}

func TestStateDiffSuccess(t *testing.T) {
	step := 0
	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			step++
			switch step {
			case 1:
				return execx.CmdResult{Stdout: []byte(`{"success":true,"data":"https://example.com/a"}`)}, nil
			case 2:
				return execx.CmdResult{Stdout: []byte(`{"success":true,"data":"Page A"}`)}, nil
			case 3:
				return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{"diff":"+ button \"Save\" [ref=e2]"}}`)}, nil
			default:
				return execx.CmdResult{}, errors.New("unexpected call")
			}
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	got, err := b.State(context.Background(), StateOptions{Diff: true, Depth: 2, Selector: "form"})
	if err != nil {
		t.Fatalf("State diff failed: %v", err)
	}
	if !got.IsDiff {
		t.Fatalf("expected IsDiff=true, got false")
	}
	if got.Snapshot != `+ button "Save" [ref=e2]` {
		t.Fatalf("unexpected diff snapshot: %q", got.Snapshot)
	}

	calls := exec.recorded()
	wantDiffArgs := []string{
		"--session", "test-sess", "--json", "--content-boundaries",
		"diff", "snapshot", "-i", "-d", "2", "-s", "form",
	}
	if !reflect.DeepEqual(calls[2].args, wantDiffArgs) {
		t.Fatalf("diff args mismatch:\n got: %v\nwant: %v", calls[2].args, wantDiffArgs)
	}
}

func TestStateDiffFallbackOnNoBaseline(t *testing.T) {
	cases := []struct {
		name     string
		stdout   string
		stderr   string
		exitErr  error
	}{
		{
			name:    "json_code_no_baseline",
			stdout:  `{"success":false,"error":"no previous snapshot","code":"no_baseline"}`,
			exitErr: errors.New("exit status 1"),
		},
		{
			name:    "json_code_baseline_mismatch",
			stdout:  `{"success":false,"error":"snapshot options changed","code":"baseline_mismatch"}`,
			exitErr: errors.New("exit status 1"),
		},
		{
			name:    "plain_text_no_baseline",
			stderr:  "Error: no baseline snapshot recorded for tab",
			exitErr: errors.New("exit status 1"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			step := 0
			exec := &fakeExecutor{
				handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
					step++
					switch step {
					case 1:
						return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{"url":"https://example.com"}}`)}, nil
					case 2:
						return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{"title":"Example"}}`)}, nil
					case 3:
						return execx.CmdResult{Stdout: []byte(tc.stdout), Stderr: []byte(tc.stderr), ExitCode: 1}, tc.exitErr
					case 4:
						return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{"snapshot":"full tree"}}`)}, nil
					default:
						return execx.CmdResult{}, errors.New("unexpected call")
					}
				},
			}

			b := NewAgentBrowser(exec, defaultAttachConfig())
			got, err := b.State(context.Background(), StateOptions{Diff: true, Depth: 4, Selector: "#app"})
			if err != nil {
				t.Fatalf("State fallback failed: %v", err)
			}
			if got.IsDiff {
				t.Fatalf("expected IsDiff=false after fallback")
			}
			if got.Snapshot != "full tree" {
				t.Fatalf("expected full tree snapshot, got %q", got.Snapshot)
			}

			calls := exec.recorded()
			if len(calls) != 4 {
				t.Fatalf("expected 4 calls (url, title, diff, fallback snapshot), got %d", len(calls))
			}
			wantFallback := []string{
				"--session", "test-sess", "--json", "--content-boundaries",
				"snapshot", "-i", "-d", "4", "-s", "#app",
			}
			if !reflect.DeepEqual(calls[3].args, wantFallback) {
				t.Fatalf("fallback args mismatch:\n got: %v\nwant: %v", calls[3].args, wantFallback)
			}
		})
	}
}

func TestTabGoneError(t *testing.T) {
	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			return execx.CmdResult{
				Stdout:   []byte(`{"success":false,"error":"pinned tab closed","code":"tab_gone","data":{"targetId":"t1"}}`),
				ExitCode: 1,
			}, errors.New("exit status 1")
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	_, err := b.State(context.Background(), StateOptions{})
	if !errors.Is(err, ErrTabGone) {
		t.Fatalf("expected ErrTabGone, got %v", err)
	}
}

func TestOpen(t *testing.T) {
	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			return execx.CmdResult{
				Stdout: []byte(`{"success":true,"data":{"url":"https://example.com/home","title":"Home"},"warning":"redirected"}`),
			}, nil
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	if _, err := b.Open(context.Background(), "   "); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for blank URL, got %v", err)
	}

	res, err := b.Open(context.Background(), "https://example.com")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if !res.OK || res.URL != "https://example.com/home" || res.Title != "Home" || res.Warning != "redirected" {
		t.Fatalf("unexpected Open result: %+v", res)
	}

	wantArgs := []string{
		"--session", "test-sess", "--json", "--content-boundaries",
		"open", "https://example.com",
	}
	if !reflect.DeepEqual(exec.recorded()[0].args, wantArgs) {
		t.Fatalf("args mismatch: %v", exec.recorded()[0].args)
	}
}

func TestClickVariantsAndDialogOpened(t *testing.T) {
	cases := []struct {
		name     string
		req      ClickRequest
		wantSub  []string
		wantErr  error
	}{
		{
			name:    "by_ref",
			req:     ClickRequest{Ref: "@e3"},
			wantSub: []string{"click", "@e3"},
		},
		{
			name:    "by_role_with_name_and_exact",
			req:     ClickRequest{Role: "button", Name: "Submit", Exact: true},
			wantSub: []string{"find", "role", "button", "--name", "Submit", "--exact", "click"},
		},
		{
			name:    "by_role_without_name",
			req:     ClickRequest{Role: "link"},
			wantSub: []string{"find", "role", "link", "click"},
		},
		{
			name:    "by_text_exact",
			req:     ClickRequest{Text: "Sign in", Exact: true},
			wantSub: []string{"find", "text", "Sign in", "--exact", "click"},
		},
		{
			name:    "by_label",
			req:     ClickRequest{Label: "Accept Terms"},
			wantSub: []string{"find", "label", "Accept Terms", "click"},
		},
		{
			name:    "empty_request",
			req:     ClickRequest{},
			wantErr: ErrInvalidInput,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakeExecutor{
				handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
					return execx.CmdResult{
						Stdout: []byte(`{"success":true,"data":{"dialogOpened":true},"warning":"confirm dialog open"}`),
					}, nil
				},
			}
			b := NewAgentBrowser(exec, defaultAttachConfig())
			res, err := b.Click(context.Background(), tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Click failed: %v", err)
			}
			if !res.OK || !res.DialogOpened || res.Warning != "confirm dialog open" {
				t.Fatalf("unexpected Click result: %+v", res)
			}

			wantArgs := append([]string{"--session", "test-sess", "--json", "--content-boundaries"}, tc.wantSub...)
			if !reflect.DeepEqual(exec.recorded()[0].args, wantArgs) {
				t.Fatalf("args mismatch:\n got: %v\nwant: %v", exec.recorded()[0].args, wantArgs)
			}
		})
	}
}

func TestFillPressSelect(t *testing.T) {
	exec := &fakeExecutor{}
	b := NewAgentBrowser(exec, defaultAttachConfig())

	if _, err := b.Fill(context.Background(), "", "abc"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty fill ref, got %v", err)
	}
	if _, err := b.Fill(context.Background(), "@e1", "--flag-like"); err != nil {
		t.Fatalf("Fill failed: %v", err)
	}

	if _, err := b.Press(context.Background(), "  "); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty press key, got %v", err)
	}
	if _, err := b.Press(context.Background(), "Enter"); err != nil {
		t.Fatalf("Press failed: %v", err)
	}

	if _, err := b.Select(context.Background(), "", "us"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty select ref, got %v", err)
	}
	if _, err := b.Select(context.Background(), "@e2", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty select value, got %v", err)
	}
	if _, err := b.Select(context.Background(), "@e2", "us"); err != nil {
		t.Fatalf("Select failed: %v", err)
	}

	calls := exec.recorded()
	if len(calls) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(calls))
	}

	prefix := []string{"--session", "test-sess", "--json", "--content-boundaries"}
	want0 := append(append([]string(nil), prefix...), "fill", "@e1", "--", "--flag-like")
	want1 := append(append([]string(nil), prefix...), "press", "Enter")
	want2 := append(append([]string(nil), prefix...), "select", "@e2", "us")

	if !reflect.DeepEqual(calls[0].args, want0) {
		t.Fatalf("fill args mismatch: %v", calls[0].args)
	}
	if !reflect.DeepEqual(calls[1].args, want1) {
		t.Fatalf("press args mismatch: %v", calls[1].args)
	}
	if !reflect.DeepEqual(calls[2].args, want2) {
		t.Fatalf("select args mismatch: %v", calls[2].args)
	}
}

func TestWaitValidationAndMapping(t *testing.T) {
	cases := []struct {
		name    string
		req     WaitRequest
		wantSub []string
		wantErr error
	}{
		{
			name:    "none_set",
			req:     WaitRequest{},
			wantErr: ErrInvalidInput,
		},
		{
			name:    "multiple_set",
			req:     WaitRequest{Ref: "@e1", Text: "Done"},
			wantErr: ErrInvalidInput,
		},
		{
			name:    "invalid_load",
			req:     WaitRequest{Load: "complete"},
			wantErr: ErrInvalidInput,
		},
		{
			name:    "ref_default_timeout",
			req:     WaitRequest{Ref: "@e4"},
			wantSub: []string{"wait", "@e4", "--timeout", "10000"},
		},
		{
			name:    "text_custom_timeout",
			req:     WaitRequest{Text: "Loaded", TimeoutMS: 5000},
			wantSub: []string{"wait", "--text", "Loaded", "--timeout", "5000"},
		},
		{
			name:    "url",
			req:     WaitRequest{URL: "**/dashboard", TimeoutMS: 15000},
			wantSub: []string{"wait", "--url", "**/dashboard", "--timeout", "15000"},
		},
		{
			name:    "load_networkidle",
			req:     WaitRequest{Load: "networkidle"},
			wantSub: []string{"wait", "--load", "networkidle", "--timeout", "10000"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakeExecutor{}
			b := NewAgentBrowser(exec, defaultAttachConfig())
			_, err := b.Wait(context.Background(), tc.req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected %v, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Wait failed: %v", err)
			}
			wantArgs := append([]string{"--session", "test-sess", "--json", "--content-boundaries"}, tc.wantSub...)
			if !reflect.DeepEqual(exec.recorded()[0].args, wantArgs) {
				t.Fatalf("args mismatch:\n got: %v\nwant: %v", exec.recorded()[0].args, wantArgs)
			}
		})
	}
}

func TestDialog(t *testing.T) {
	exec := &fakeExecutor{}
	b := NewAgentBrowser(exec, defaultAttachConfig())

	if _, err := b.Dialog(context.Background(), DialogRequest{Action: "cancel"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput, got %v", err)
	}
	if _, err := b.Dialog(context.Background(), DialogRequest{Action: "accept", Text: "yes"}); err != nil {
		t.Fatalf("Dialog accept failed: %v", err)
	}
	if _, err := b.Dialog(context.Background(), DialogRequest{Action: "dismiss"}); err != nil {
		t.Fatalf("Dialog dismiss failed: %v", err)
	}

	calls := exec.recorded()
	prefix := []string{"--session", "test-sess", "--json", "--content-boundaries"}
	want0 := append(append([]string(nil), prefix...), "dialog", "accept", "yes")
	want1 := append(append([]string(nil), prefix...), "dialog", "dismiss")
	if !reflect.DeepEqual(calls[0].args, want0) {
		t.Fatalf("dialog accept args mismatch: %v", calls[0].args)
	}
	if !reflect.DeepEqual(calls[1].args, want1) {
		t.Fatalf("dialog dismiss args mismatch: %v", calls[1].args)
	}
}

func TestScreenshotWritesAndCleansUpTempFile(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-data")
	var passedPath string

	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			if len(args) < 6 || args[4] != "screenshot" {
				return execx.CmdResult{}, fmt.Errorf("unexpected args: %v", args)
			}
			passedPath = args[5]
			if !strings.HasSuffix(passedPath, ".png") {
				return execx.CmdResult{}, fmt.Errorf("expected .png path, got %q", passedPath)
			}
			if err := os.WriteFile(passedPath, pngBytes, 0o600); err != nil {
				return execx.CmdResult{}, err
			}
			return execx.CmdResult{Stdout: []byte(`{"success":true,"data":{}}`)}, nil
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	got, err := b.Screenshot(context.Background())
	if err != nil {
		t.Fatalf("Screenshot failed: %v", err)
	}
	if !bytes.Equal(got, pngBytes) {
		t.Fatalf("PNG bytes mismatch: got %q, want %q", got, pngBytes)
	}
	if _, err := os.Stat(passedPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp file %s to be removed, stat err=%v", passedPath, err)
	}
}

func TestScreenshotReadsReturnedDataPath(t *testing.T) {
	pngBytes := []byte("\x89PNG\r\n\x1a\nreturned-path-data")
	altPath := filepath.Join(t.TempDir(), "alt.png")
	if err := os.WriteFile(altPath, pngBytes, 0o600); err != nil {
		t.Fatalf("write alt screenshot: %v", err)
	}

	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			return execx.CmdResult{
				Stdout: []byte(fmt.Sprintf(`{"success":true,"data":{"path":%q}}`, altPath)),
			}, nil
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	got, err := b.Screenshot(context.Background())
	if err != nil {
		t.Fatalf("Screenshot failed: %v", err)
	}
	if !bytes.Equal(got, pngBytes) {
		t.Fatalf("PNG bytes mismatch: got %q, want %q", got, pngBytes)
	}
	if _, err := os.Stat(altPath); !os.IsNotExist(err) {
		t.Fatalf("expected returned screenshot file %s to be removed, stat err=%v", altPath, err)
	}
}

func TestDebugConsoleAndDebugNetwork(t *testing.T) {
	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			switch args[4] {
			case "console":
				return execx.CmdResult{
					Stdout: []byte(`{"success":true,"data":{"messages":[{"type":"log","text":"app started"},{"type":"warning","text":"deprecated api"}]}}`),
				}, nil
			case "errors":
				return execx.CmdResult{
					Stdout: []byte(`{"success":true,"data":{"errors":[{"message":"Uncaught ReferenceError: foo is not defined","url":"https://example.com/app.js"}]}}`),
				}, nil
			case "network":
				return execx.CmdResult{
					Stdout: []byte(`{"success":true,"data":{"requests":[{"method":"POST","status":500,"url":"https://example.com/api/save","resourceType":"fetch"}]}}`),
				}, nil
			default:
				return execx.CmdResult{}, fmt.Errorf("unexpected subcommand: %v", args)
			}
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	consoleReport, err := b.DebugConsole(context.Background())
	if err != nil {
		t.Fatalf("DebugConsole failed: %v", err)
	}
	for _, want := range []string{"Console:", "[log] app started", "[warning] deprecated api", "Errors:", "Uncaught ReferenceError: foo is not defined"} {
		if !strings.Contains(consoleReport, want) {
			t.Fatalf("console report missing %q:\n%s", want, consoleReport)
		}
	}

	netReport, err := b.DebugNetwork(context.Background(), NetworkOptions{
		Filter: "/api/",
		Status: "5xx",
		Method: "POST",
	})
	if err != nil {
		t.Fatalf("DebugNetwork failed: %v", err)
	}
	if !strings.Contains(netReport, "POST 500 https://example.com/api/save (fetch)") {
		t.Fatalf("unexpected network report:\n%s", netReport)
	}

	calls := exec.recorded()
	wantNetArgs := []string{
		"--session", "test-sess", "--json", "--content-boundaries",
		"network", "requests", "--filter", "/api/", "--status", "5xx", "--method", "POST",
	}
	if !reflect.DeepEqual(calls[2].args, wantNetArgs) {
		t.Fatalf("network args mismatch:\n got: %v\nwant: %v", calls[2].args, wantNetArgs)
	}
}

func TestDetachIdempotentAndBlocksSubsequentCalls(t *testing.T) {
	exec := &fakeExecutor{}
	b := NewAgentBrowser(exec, defaultAttachConfig())

	if err := b.Detach(context.Background()); err != nil {
		t.Fatalf("first Detach failed: %v", err)
	}
	if err := b.Detach(context.Background()); err != nil {
		t.Fatalf("second Detach should be idempotent, got: %v", err)
	}

	calls := exec.recorded()
	if len(calls) != 1 {
		t.Fatalf("expected only 1 close invocation, got %d", len(calls))
	}
	wantClose := []string{"--session", "test-sess", "--json", "--content-boundaries", "close"}
	if !reflect.DeepEqual(calls[0].args, wantClose) {
		t.Fatalf("close args mismatch: %v", calls[0].args)
	}

	if _, err := b.Open(context.Background(), "https://example.com"); !errors.Is(err, ErrDetached) {
		t.Fatalf("expected ErrDetached after Detach, got %v", err)
	}
	if _, err := b.State(context.Background(), StateOptions{}); !errors.Is(err, ErrDetached) {
		t.Fatalf("expected ErrDetached from State after Detach, got %v", err)
	}
}

func TestDetachTreatsAlreadyClosedDaemonAsSuccess(t *testing.T) {
	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			return execx.CmdResult{
				Stdout:   []byte(`{"success":false,"error":"session not found or daemon not running"}`),
				ExitCode: 1,
			}, errors.New("exit status 1")
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	if err := b.Detach(context.Background()); err != nil {
		t.Fatalf("expected idempotent nil error, got %v", err)
	}
}

func TestCommandFailedErrorWrapping(t *testing.T) {
	exec := &fakeExecutor{
		handler: func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
			return execx.CmdResult{
				Stdout:   []byte(`{"success":false,"error":"element not visible","code":"element_hidden"}`),
				ExitCode: 1,
			}, errors.New("exit status 1")
		},
	}

	b := NewAgentBrowser(exec, defaultAttachConfig())
	_, err := b.Click(context.Background(), ClickRequest{Ref: "@e1"})
	if !errors.Is(err, ErrCommandFailed) {
		t.Fatalf("expected ErrCommandFailed, got %v", err)
	}
	if !strings.Contains(err.Error(), "element_hidden") || !strings.Contains(err.Error(), "element not visible") {
		t.Fatalf("expected error details in message, got %q", err.Error())
	}
}
