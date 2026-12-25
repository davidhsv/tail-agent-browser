package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/browser"
	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
	"github.com/davidhsv/tail-agent-browser/internal/preflight"
	"github.com/davidhsv/tail-agent-browser/internal/security"
	"github.com/davidhsv/tail-agent-browser/internal/supervise"
	"github.com/davidhsv/tail-agent-browser/internal/tunnel"
)

type stubBrowser struct {
	startErr    error
	started     atomic.Bool
	detached    atomic.Bool
	detachCount atomic.Int32
	onDetach    func()
}

func (b *stubBrowser) Start(ctx context.Context) error {
	if b.startErr != nil {
		return b.startErr
	}
	b.started.Store(true)
	return nil
}

func (b *stubBrowser) State(ctx context.Context, opts browser.StateOptions) (browser.StateResult, error) {
	return browser.StateResult{
		URL:      "https://example.com",
		Title:    "Example",
		Snapshot: "@e1 button \"Go\"",
	}, nil
}

func (b *stubBrowser) Open(ctx context.Context, targetURL string) (browser.ActionResult, error) {
	return browser.ActionResult{OK: true, URL: targetURL, Title: "Opened"}, nil
}

func (b *stubBrowser) Click(ctx context.Context, req browser.ClickRequest) (browser.ActionResult, error) {
	return browser.ActionResult{OK: true}, nil
}

func (b *stubBrowser) Fill(ctx context.Context, ref, value string) (browser.ActionResult, error) {
	return browser.ActionResult{OK: true}, nil
}

func (b *stubBrowser) Press(ctx context.Context, key string) (browser.ActionResult, error) {
	return browser.ActionResult{OK: true}, nil
}

func (b *stubBrowser) Select(ctx context.Context, ref, value string) (browser.ActionResult, error) {
	return browser.ActionResult{OK: true}, nil
}

func (b *stubBrowser) Wait(ctx context.Context, req browser.WaitRequest) (browser.ActionResult, error) {
	return browser.ActionResult{OK: true}, nil
}

func (b *stubBrowser) Dialog(ctx context.Context, req browser.DialogRequest) (browser.ActionResult, error) {
	return browser.ActionResult{OK: true}, nil
}

func (b *stubBrowser) Screenshot(ctx context.Context) ([]byte, error) {
	return []byte{0x89, 'P', 'N', 'G'}, nil
}

func (b *stubBrowser) DebugConsole(ctx context.Context) (string, error) {
	return "Console:\n(none)", nil
}

func (b *stubBrowser) DebugNetwork(ctx context.Context, opts browser.NetworkOptions) (string, error) {
	return "(no network requests)", nil
}

func (b *stubBrowser) Detach(ctx context.Context) error {
	b.detached.Store(true)
	b.detachCount.Add(1)
	if b.onDetach != nil {
		b.onDetach()
	}
	return nil
}

type stubTunnel struct {
	startErr     error
	startAddr    string
	started      atomic.Bool
	closed       atomic.Bool
	localAddr    string
	onClose      func(localAddr string)
	healthStatus atomic.Value
	mu           sync.Mutex
}

func (t *stubTunnel) Start(ctx context.Context, localAddr string) (tunnel.Endpoint, error) {
	if t.startErr != nil {
		return tunnel.Endpoint{}, t.startErr
	}
	t.mu.Lock()
	t.localAddr = localAddr
	addr := t.startAddr
	if addr == "" {
		addr = "tcfake123"
	}
	t.mu.Unlock()
	if t.healthStatus.Load() == nil {
		t.healthStatus.Store(tunnel.HealthOK)
	}
	t.started.Store(true)
	return tunnel.Endpoint{
		Address:            addr,
		BaseURL:            "http://" + addr,
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
	}, nil
}

func (t *stubTunnel) HealthStatus() string {
	if v := t.healthStatus.Load(); v != nil {
		return v.(string)
	}
	return tunnel.HealthStopped
}

func (t *stubTunnel) Close() error {
	t.closed.Store(true)
	t.healthStatus.Store(tunnel.HealthStopped)
	t.mu.Lock()
	addr := t.localAddr
	fn := t.onClose
	t.mu.Unlock()
	if fn != nil {
		fn(addr)
	}
	return nil
}

type stubExecutor struct {
	lookPathFn func(file string) (string, error)
	runFn      func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error)
}

func (e *stubExecutor) LookPath(file string) (string, error) {
	if e.lookPathFn != nil {
		return e.lookPathFn(file)
	}
	return "/usr/local/bin/" + file, nil
}

func (e *stubExecutor) Run(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
	if e.runFn != nil {
		return e.runFn(ctx, name, args, env)
	}
	return execx.CmdResult{}, nil
}

func (e *stubExecutor) Start(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
	return nil, errors.New("not implemented")
}

type notifyingLogger struct {
	supervise.Logger
	bannerCh chan supervise.BannerInfo
	infos    []string
	warns    []string
	mu       sync.Mutex
}

func (l *notifyingLogger) PrintBanner(info supervise.BannerInfo) {
	l.Logger.PrintBanner(info)
	select {
	case l.bannerCh <- info:
	default:
	}
}

func (l *notifyingLogger) LogInfo(msg string) {
	l.mu.Lock()
	l.infos = append(l.infos, msg)
	l.mu.Unlock()
	l.Logger.LogInfo(msg)
}

func (l *notifyingLogger) LogWarn(msg string) {
	l.mu.Lock()
	l.warns = append(l.warns, msg)
	l.mu.Unlock()
	l.Logger.LogWarn(msg)
}

func emptyEnv(string) string { return "" }

func TestRunFullLifecycleAndDetachTeardown(t *testing.T) {
	var stdout bytes.Buffer
	br := &stubBrowser{}
	tun := &stubTunnel{}
	bannerCh := make(chan supervise.BannerInfo, 1)
	const tok = "cli-lifecycle-token-0123456789"

	deps := runtimeDeps{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &bytes.Buffer{},
		getenv: emptyEnv,
		isTTY:  func(io.Reader) bool { return false },
		exec:   &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			return tun
		},
		newAuth: func() (*security.Authenticator, error) {
			return security.NewAuthenticator(tok)
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return &notifyingLogger{
				Logger:   supervise.NewTerminalLoggerWithColor(w, false),
				bannerCh: bannerCh,
			}
		},
		shutdownTimeout:  2 * time.Second,
		detachDrainDelay: 10 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, []string{"--isolated", "--no-color", "--port", "0"}, deps)
	}()

	var banner supervise.BannerInfo
	select {
	case banner = <-bannerCh:
	case err := <-runDone:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startup banner")
	}

	if banner.BaseURL != "http://tcfake123" || banner.Token != tok {
		t.Fatalf("unexpected banner info: %+v", banner)
	}
	if !br.started.Load() || !tun.started.Load() {
		t.Fatalf("expected browser and tunnel started")
	}

	// Verify GET /guide serves the live tunnel BaseURL.
	guideReq, _ := http.NewRequest(http.MethodGet, "http://"+banner.LocalAddr+"/guide", nil)
	guideReq.Header.Set("Authorization", "Bearer "+tok)
	guideResp, err := http.DefaultClient.Do(guideReq)
	if err != nil {
		t.Fatalf("GET /guide: %v", err)
	}
	guideBody, _ := io.ReadAll(guideResp.Body)
	_ = guideResp.Body.Close()
	if guideResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /guide status = %d, want 200", guideResp.StatusCode)
	}
	if !strings.Contains(string(guideBody), "BASE='http://tcfake123'") {
		t.Fatalf("GET /guide missing live BaseURL:\n%s", string(guideBody))
	}

	// Verify GET /state works over the running server.
	stateReq, _ := http.NewRequest(http.MethodGet, "http://"+banner.LocalAddr+"/state", nil)
	stateReq.Header.Set("Authorization", "Bearer "+tok)
	stateResp, err := http.DefaultClient.Do(stateReq)
	if err != nil {
		t.Fatalf("GET /state: %v", err)
	}
	_, _ = io.Copy(io.Discard, stateResp.Body)
	_ = stateResp.Body.Close()
	if stateResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /state status = %d, want 200", stateResp.StatusCode)
	}

	// Trigger POST /detach and verify clean teardown of server, tunnel, and browser.
	detachReq, _ := http.NewRequest(http.MethodPost, "http://"+banner.LocalAddr+"/detach", nil)
	detachReq.Header.Set("Authorization", "Bearer "+tok)
	detachResp, err := http.DefaultClient.Do(detachReq)
	if err != nil {
		t.Fatalf("POST /detach: %v", err)
	}
	detachBody, _ := io.ReadAll(detachResp.Body)
	_ = detachResp.Body.Close()
	if detachResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /detach status = %d, want 200 (%s)", detachResp.StatusCode, string(detachBody))
	}

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run returned error after detach: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for run to exit after POST /detach")
	}

	if !tun.closed.Load() {
		t.Fatal("expected tunnel to be closed on detach")
	}
	if !br.detached.Load() {
		t.Fatal("expected browser to be detached")
	}
	if strings.Contains(stdout.String(), "server shutdown error") {
		t.Fatalf("unexpected server shutdown warning:\n%s", stdout.String())
	}

	// Confirm HTTP server is no longer accepting connections.
	checkResp, err := http.Get("http://" + banner.LocalAddr + "/guide")
	if err == nil {
		_ = checkResp.Body.Close()
		t.Fatal("expected HTTP server to be shut down after detach")
	}
}

func TestRunContextCancelSIGINTTeardown(t *testing.T) {
	var stdout bytes.Buffer
	br := &stubBrowser{}
	tun := &stubTunnel{}
	bannerCh := make(chan supervise.BannerInfo, 1)

	deps := runtimeDeps{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &bytes.Buffer{},
		getenv: emptyEnv,
		isTTY:  func(io.Reader) bool { return false },
		exec:   &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			return tun
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return &notifyingLogger{
				Logger:   supervise.NewTerminalLoggerWithColor(w, false),
				bannerCh: bannerCh,
			}
		},
		shutdownTimeout:  2 * time.Second,
		detachDrainDelay: 10 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())

	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, []string{"--isolated", "--local-only", "--no-color"}, deps)
	}()

	select {
	case <-bannerCh:
	case err := <-runDone:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startup banner")
	}

	// Simulate SIGINT by cancelling context.
	cancel()

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run returned error on SIGINT cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graceful shutdown on cancel")
	}

	if !tun.closed.Load() {
		t.Fatal("expected tunnel closed on SIGINT")
	}
	if !br.detached.Load() {
		t.Fatal("expected browser detached on SIGINT")
	}
	if !strings.Contains(stdout.String(), "Shutdown complete.") {
		t.Fatalf("expected clean shutdown log in output:\n%s", stdout.String())
	}
}

func TestRunPreflightFailure(t *testing.T) {
	br := &stubBrowser{}
	tun := &stubTunnel{}

	deps := runtimeDeps{
		stdin:  strings.NewReader(""),
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
		getenv: emptyEnv,
		exec: &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				if file == "agent-browser" {
					return "", exec.ErrNotFound
				}
				return "/usr/local/bin/" + file, nil
			},
		},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			return tun
		},
	}

	err := run(context.Background(), []string{"--isolated"}, deps)
	if err == nil {
		t.Fatal("expected preflight error when agent-browser is missing")
	}
	if !strings.Contains(err.Error(), "agent-browser") {
		t.Fatalf("expected error mentioning agent-browser, got: %v", err)
	}
	if br.started.Load() || tun.started.Load() {
		t.Fatal("browser and tunnel must not start when preflight fails")
	}
}

func TestRunStartupRollbackOnTunnelAndBrowserErrors(t *testing.T) {
	t.Run("browser start failure shuts down server", func(t *testing.T) {
		br := &stubBrowser{startErr: errors.New("chrome refused")}
		tun := &stubTunnel{}

		deps := runtimeDeps{
			stdin:  strings.NewReader(""),
			stdout: &bytes.Buffer{},
			stderr: &bytes.Buffer{},
			getenv: emptyEnv,
			exec:   &stubExecutor{},
			newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
				return br
			},
			newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
				return tun
			},
		}

		err := run(context.Background(), []string{"--isolated", "--local-only"}, deps)
		if err == nil || !strings.Contains(err.Error(), "chrome refused") {
			t.Fatalf("expected browser start error, got: %v", err)
		}
		if tun.started.Load() {
			t.Fatal("tunnel must not start if browser start failed")
		}
	})

	t.Run("tunnel start failure detaches browser and shuts down server", func(t *testing.T) {
		br := &stubBrowser{}
		tun := &stubTunnel{startErr: errors.New("tailcat crashed")}

		deps := runtimeDeps{
			stdin:  strings.NewReader(""),
			stdout: &bytes.Buffer{},
			stderr: &bytes.Buffer{},
			getenv: emptyEnv,
			exec:   &stubExecutor{},
			newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
				return br
			},
			newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
				return tun
			},
		}

		err := run(context.Background(), []string{"--isolated"}, deps)
		if err == nil || !strings.Contains(err.Error(), "tailcat crashed") {
			t.Fatalf("expected tunnel start error, got: %v", err)
		}
		if !br.detached.Load() {
			t.Fatal("expected browser to be detached when tunnel startup fails")
		}
	})
}

func TestRunHelpFlagAndConfigWarnings(t *testing.T) {
	var stdout bytes.Buffer
	err := run(context.Background(), []string{"--help"}, runtimeDeps{
		stdout: &stdout,
		stderr: &bytes.Buffer{},
		getenv: emptyEnv,
	})
	if err != nil {
		t.Fatalf("--help returned error: %v", err)
	}
	for _, want := range []string{
		"Usage: tail-agent-browser",
		"doctor",
		"install",
		"update",
		"attach-prompt",
		"version",
		"--prompt-only",
		"--persistent",
		"--tailcat-key",
		"TAIL_AGENT_BROWSER_TOKEN",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("expected usage output to contain %q, got:\n%s", want, stdout.String())
		}
	}

	// Verify config warnings are emitted via Logger.LogWarn (--headed in attach mode).
	var warnOut bytes.Buffer
	nl := &notifyingLogger{
		Logger:   supervise.NewTerminalLoggerWithColor(&warnOut, false),
		bannerCh: make(chan supervise.BannerInfo, 1),
	}
	err = run(context.Background(), []string{"--attach", "--headed"}, runtimeDeps{
		stdout: &warnOut,
		stderr: &bytes.Buffer{},
		getenv: emptyEnv,
		preflightCheck: func(ctx context.Context, exec execx.Executor, cfg config.Config, opts preflight.Options) error {
			return fmt.Errorf("stop after warning")
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return nl
		},
	})
	if err == nil || !strings.Contains(err.Error(), "stop after warning") {
		t.Fatalf("expected preflight stop error, got: %v", err)
	}
	nl.mu.Lock()
	warns := append([]string(nil), nl.warns...)
	nl.mu.Unlock()
	if len(warns) == 0 || !strings.Contains(warns[0], "--headed") {
		t.Fatalf("expected --headed warning logged, got: %+v", warns)
	}
}

func TestDefaultTunnelSelection(t *testing.T) {
	deps := defaultRuntimeDeps()

	localTun := deps.newTunnel(&stubExecutor{}, config.Config{LocalOnly: true}, tunnel.TailcatOptions{})
	if _, ok := localTun.(*tunnel.LocalTunnel); !ok {
		t.Fatalf("expected *tunnel.LocalTunnel for --local-only, got %T", localTun)
	}

	remoteTun := deps.newTunnel(&stubExecutor{}, config.Config{LocalOnly: false}, tunnel.TailcatOptions{})
	if _, ok := remoteTun.(*tunnel.TailcatTunnel); !ok {
		t.Fatalf("expected *tunnel.TailcatTunnel by default, got %T", remoteTun)
	}
}

func TestRunDetachShutdownOrderAndDrain(t *testing.T) {
	var (
		mu             sync.Mutex
		events         []string
		serverClosedAt bool
		tunClosedTime  time.Time
		detachDoneTime time.Time
	)
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	br := &stubBrowser{
		onDetach: func() {
			record("browser_detach")
		},
	}
	tun := &stubTunnel{
		onClose: func(localAddr string) {
			tunClosedTime = time.Now()
			// Verify the local HTTP server listener is already closed before Tunnel.Close runs.
			conn, err := net.DialTimeout("tcp", localAddr, 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				serverClosedAt = false
			} else {
				serverClosedAt = true
			}
			record("tunnel_close")
		},
	}

	bannerCh := make(chan supervise.BannerInfo, 1)
	const tok = "detach-order-token-0123456789"
	const drainDelay = 40 * time.Millisecond

	deps := runtimeDeps{
		stdin:  strings.NewReader(""),
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
		getenv: emptyEnv,
		isTTY:  func(io.Reader) bool { return false },
		exec:   &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			return tun
		},
		newAuth: func() (*security.Authenticator, error) {
			return security.NewAuthenticator(tok)
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return &notifyingLogger{
				Logger:   supervise.NewTerminalLoggerWithColor(w, false),
				bannerCh: bannerCh,
			}
		},
		shutdownTimeout:  2 * time.Second,
		detachDrainDelay: drainDelay,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, []string{"--isolated", "--no-color", "--port", "0"}, deps)
	}()

	var banner supervise.BannerInfo
	select {
	case banner = <-bannerCh:
	case err := <-runDone:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for banner")
	}

	detachReq, _ := http.NewRequest(http.MethodPost, "http://"+banner.LocalAddr+"/detach", nil)
	detachReq.Header.Set("Authorization", "Bearer "+tok)
	detachResp, err := http.DefaultClient.Do(detachReq)
	if err != nil {
		t.Fatalf("POST /detach: %v", err)
	}
	_, _ = io.Copy(io.Discard, detachResp.Body)
	_ = detachResp.Body.Close()
	detachDoneTime = time.Now()
	if detachResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /detach status = %d, want 200", detachResp.StatusCode)
	}

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for run to exit after POST /detach")
	}

	if !serverClosedAt {
		t.Fatal("expected HTTP server to be shut down BEFORE Tunnel.Close ran")
	}

	// Verify brief drain window elapsed before Tunnel.Close ran on remote (non-local-only) detach.
	if elapsed := tunClosedTime.Sub(detachDoneTime); elapsed < drainDelay/2 {
		t.Fatalf("expected drain delay (~%s) before Tunnel.Close, got %s", drainDelay, elapsed)
	}

	// Expected order:
	// 1. browser_detach (inside POST /detach handler)
	// 2. tunnel_close (after srv.Shutdown + drain window)
	// 3. browser_detach (idempotent cleanup after tun.Close)
	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	want := []string{"browser_detach", "tunnel_close", "browser_detach"}
	if len(got) != len(want) {
		t.Fatalf("shutdown event order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("shutdown event order = %v, want %v", got, want)
		}
	}
}

func TestRunPersistentLifecycle(t *testing.T) {
	const stableToken = "persistent-stable-token-0123456789abcdef"
	const tailcatKey = "my-persistent-browser"

	var (
		stdout       bytes.Buffer
		capturedOpts tunnel.TailcatOptions
	)
	br := &stubBrowser{}
	tun := &stubTunnel{startAddr: "tcpersist123"}
	bannerCh := make(chan supervise.BannerInfo, 1)

	deps := runtimeDeps{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &bytes.Buffer{},
		getenv: func(k string) string {
			if k == config.EnvToken {
				return stableToken
			}
			return ""
		},
		isTTY: func(io.Reader) bool { return false },
		exec:  &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			capturedOpts = opts
			return tun
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return &notifyingLogger{
				Logger:   supervise.NewTerminalLoggerWithColor(w, false),
				bannerCh: bannerCh,
			}
		},
		shutdownTimeout:  2 * time.Second,
		detachDrainDelay: 10 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, []string{"--isolated", "--persistent", "--tailcat-key", tailcatKey, "--no-color", "--port", "0"}, deps)
	}()

	var banner supervise.BannerInfo
	select {
	case banner = <-bannerCh:
	case err := <-runDone:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startup banner")
	}

	if !banner.Persistent || !banner.StableToken || banner.TailcatKey != tailcatKey || banner.Token != stableToken {
		t.Fatalf("unexpected persistent banner info: %+v", banner)
	}
	if !capturedOpts.AutoReconnect || capturedOpts.Key != tailcatKey || capturedOpts.OnReconnect == nil || capturedOpts.OnEvent == nil {
		t.Fatalf("unexpected TailcatOptions: %+v", capturedOpts)
	}

	doAuthed := func(method, path, token string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+banner.LocalAddr+path, nil)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, path, err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(body)
	}

	// Wrong token -> 401.
	resp, _ := doAuthed(http.MethodGet, "/health", "wrong-token")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /health wrong token: got %d, want 401", resp.StatusCode)
	}

	// GET /health with stable token -> 200.
	resp, body := doAuthed(http.MethodGet, "/health", stableToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health: got %d, want 200 (%s)", resp.StatusCode, body)
	}
	wantHealth := `{"ok":true,"mode":"isolated","persistent":true,"detached":false,"tunnel":"ok"}`
	if body != wantHealth {
		t.Fatalf("GET /health body = %s, want %s", body, wantHealth)
	}

	// Tunnel reconnecting -> GET /health returns 503.
	tun.healthStatus.Store(tunnel.HealthReconnecting)
	resp, body = doAuthed(http.MethodGet, "/health", stableToken)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /health reconnecting: got %d, want 503 (%s)", resp.StatusCode, body)
	}
	tun.healthStatus.Store(tunnel.HealthOK)

	// GET /guide reflects persistent mode.
	resp, guideBody := doAuthed(http.MethodGet, "/guide", stableToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /guide: got %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(guideBody, "Session: persistent") {
		t.Fatalf("GET /guide missing persistent session line:\n%s", guideBody)
	}

	// POST /detach in persistent mode keeps session open and does not shut down.
	resp, detachBody := doAuthed(http.MethodPost, "/detach", stableToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /detach: got %d, want 200 (%s)", resp.StatusCode, detachBody)
	}
	var detachResp struct {
		OK         bool   `json:"ok"`
		Detached   bool   `json:"detached"`
		Persistent bool   `json:"persistent"`
		Message    string `json:"message"`
	}
	if err := json.Unmarshal([]byte(detachBody), &detachResp); err != nil {
		t.Fatalf("unmarshal detach body: %v", err)
	}
	if !detachResp.OK || detachResp.Detached || !detachResp.Persistent {
		t.Fatalf("unexpected persistent detach response: %+v", detachResp)
	}

	select {
	case err := <-runDone:
		t.Fatalf("run must not exit after POST /detach in persistent mode (err=%v)", err)
	case <-time.After(100 * time.Millisecond):
	}

	if br.detached.Load() || tun.closed.Load() {
		t.Fatalf("browser and tunnel must remain active after persistent POST /detach")
	}

	// Subsequent GET /state still succeeds.
	resp, _ = doAuthed(http.MethodGet, "/state", stableToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /state after persistent POST /detach: got %d, want 200", resp.StatusCode)
	}

	// SIGINT (context cancel) performs clean full teardown.
	cancel()

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run returned error on SIGINT cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for graceful shutdown on cancel")
	}

	if !tun.closed.Load() {
		t.Fatal("expected tunnel closed on SIGINT")
	}
	if !br.detached.Load() {
		t.Fatal("expected browser detached on SIGINT")
	}
	if checkResp, err := http.Get("http://" + banner.LocalAddr + "/health"); err == nil {
		_ = checkResp.Body.Close()
		t.Fatal("expected HTTP server to be shut down after SIGINT")
	}
}

func TestRunTunnelReconnectUpdatesGuide(t *testing.T) {
	const stableToken = "reconnect-stable-token-0123456789abcdef"

	var (
		stdout       bytes.Buffer
		capturedOpts tunnel.TailcatOptions
	)
	br := &stubBrowser{}
	tun := &stubTunnel{startAddr: "tcinitial1"}
	bannerCh := make(chan supervise.BannerInfo, 1)
	nl := &notifyingLogger{
		Logger:   supervise.NewTerminalLoggerWithColor(&stdout, false),
		bannerCh: bannerCh,
	}

	deps := runtimeDeps{
		stdin:  strings.NewReader(""),
		stdout: &stdout,
		stderr: &bytes.Buffer{},
		getenv: func(k string) string {
			if k == config.EnvToken {
				return stableToken
			}
			return ""
		},
		isTTY: func(io.Reader) bool { return false },
		exec:  &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			capturedOpts = opts
			return tun
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return nl
		},
		shutdownTimeout:  2 * time.Second,
		detachDrainDelay: 10 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, []string{"--isolated", "--persistent", "--no-color", "--port", "0"}, deps)
	}()

	var banner supervise.BannerInfo
	select {
	case banner = <-bannerCh:
	case err := <-runDone:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startup banner")
	}

	fetchGuide := func() string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "http://"+banner.LocalAddr+"/guide", nil)
		req.Header.Set("Authorization", "Bearer "+stableToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /guide: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /guide status = %d, want 200", resp.StatusCode)
		}
		return string(body)
	}

	if initialGuide := fetchGuide(); !strings.Contains(initialGuide, "BASE='http://tcinitial1'") {
		t.Fatalf("expected initial BASE URL in guide, got:\n%s", initialGuide)
	}

	// Simulate tunnel event + reconnect callback.
	capturedOpts.OnEvent("tailcat exited unexpectedly; reconnecting in 2s")
	capturedOpts.OnReconnect(tunnel.Endpoint{
		Address:            "tcreconnected2",
		BaseURL:            "http://tcreconnected2",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
	})

	if updatedGuide := fetchGuide(); !strings.Contains(updatedGuide, "BASE='http://tcreconnected2'") {
		t.Fatalf("expected updated BASE URL in guide after OnReconnect, got:\n%s", updatedGuide)
	}

	nl.mu.Lock()
	infos := append([]string(nil), nl.infos...)
	warns := append([]string(nil), nl.warns...)
	nl.mu.Unlock()

	foundReconnectInfo := false
	for _, msg := range infos {
		if msg == "tailcat tunnel reconnected: http://tcreconnected2" {
			foundReconnectInfo = true
			break
		}
	}
	if !foundReconnectInfo {
		t.Fatalf("expected reconnect info log, got infos=%v", infos)
	}

	foundEventWarn := false
	for _, msg := range warns {
		if strings.Contains(msg, "reconnecting in 2s") {
			foundEventWarn = true
			break
		}
	}
	if !foundEventWarn {
		t.Fatalf("expected tunnel event warning log, got warns=%v", warns)
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run returned error on cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}
}

type fakeFileInfo struct{}

func (fakeFileInfo) Name() string       { return "DevToolsActivePort" }
func (fakeFileInfo) Size() int64        { return 16 }
func (fakeFileInfo) Mode() fs.FileMode  { return 0o644 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }

func chromeReadyPreflightOpts() preflight.Options {
	return preflight.Options{
		GOOS:    "darwin",
		HomeDir: "/Users/testuser",
		StatFunc: func(path string) (os.FileInfo, error) {
			if strings.HasSuffix(path, "Google/Chrome/DevToolsActivePort") {
				return fakeFileInfo{}, nil
			}
			return nil, os.ErrNotExist
		},
		DialFunc: func(context.Context, string, string) error {
			return errors.New("unexpected dial")
		},
	}
}

func TestRunSubcommandDoctor(t *testing.T) {
	t.Run("all installed and Chrome ready", func(t *testing.T) {
		var stdout bytes.Buffer
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				switch file {
				case "agent-browser", "tailcat", "go", "brew", "npm":
					return "/opt/homebrew/bin/" + file, nil
				default:
					return "", exec.ErrNotFound
				}
			},
			runFn: func(_ context.Context, name string, _ []string, _ []string) (execx.CmdResult, error) {
				return execx.CmdResult{Stdout: []byte(name + " 1.0.0\n")}, nil
			},
		}

		err := run(context.Background(), []string{"doctor"}, runtimeDeps{
			stdout:        &stdout,
			stderr:        &bytes.Buffer{},
			exec:          execStub,
			preflightOpts: chromeReadyPreflightOpts(),
		})
		if err != nil {
			t.Fatalf("doctor returned unexpected error: %v\noutput:\n%s", err, stdout.String())
		}
		out := stdout.String()
		for _, want := range []string{"[ok]", "agent-browser", "tailcat", "chrome-attach", "all required dependencies and Chrome attach are ready"} {
			if !strings.Contains(out, want) {
				t.Errorf("doctor output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("missing required deps returns error", func(t *testing.T) {
		var stdout bytes.Buffer
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				return "", exec.ErrNotFound
			},
		}

		err := run(context.Background(), []string{"doctor"}, runtimeDeps{
			stdout:        &stdout,
			stderr:        &bytes.Buffer{},
			exec:          execStub,
			preflightOpts: chromeReadyPreflightOpts(),
		})
		if err == nil {
			t.Fatal("expected error when required dependencies are missing")
		}
		if err.Error() != "missing required dependencies; run 'tail-agent-browser install'" {
			t.Fatalf("error = %q, want %q", err.Error(), "missing required dependencies; run 'tail-agent-browser install'")
		}
		if !strings.Contains(stdout.String(), "[missing]") {
			t.Errorf("expected doctor report printed to stdout:\n%s", stdout.String())
		}
	})

	t.Run("local-only does not require tailcat", func(t *testing.T) {
		var stdout bytes.Buffer
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				if file == "agent-browser" {
					return "/opt/homebrew/bin/agent-browser", nil
				}
				return "", exec.ErrNotFound
			},
			runFn: func(_ context.Context, name string, _ []string, _ []string) (execx.CmdResult, error) {
				return execx.CmdResult{Stdout: []byte("agent-browser 0.45.1\n")}, nil
			},
		}

		err := run(context.Background(), []string{"doctor", "--local-only"}, runtimeDeps{
			stdout:        &stdout,
			stderr:        &bytes.Buffer{},
			exec:          execStub,
			preflightOpts: chromeReadyPreflightOpts(),
		})
		if err != nil {
			t.Fatalf("doctor --local-only returned unexpected error: %v\noutput:\n%s", err, stdout.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "Mode: local-only") || !strings.Contains(out, "[optional]") {
			t.Errorf("expected local-only mode with optional tailcat:\n%s", out)
		}
	})

	t.Run("cdp flag is forwarded", func(t *testing.T) {
		var stdout bytes.Buffer
		dialed := ""
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				if file == "agent-browser" {
					return "/opt/homebrew/bin/agent-browser", nil
				}
				return "", exec.ErrNotFound
			},
		}
		pfOpts := preflight.Options{
			GOOS: "linux",
			DialFunc: func(_ context.Context, _, addr string) error {
				dialed = addr
				return nil
			},
		}

		err := run(context.Background(), []string{"doctor", "--local-only", "--cdp", "9333"}, runtimeDeps{
			stdout:        &stdout,
			stderr:        &bytes.Buffer{},
			exec:          execStub,
			preflightOpts: pfOpts,
		})
		if err != nil {
			t.Fatalf("doctor --cdp returned unexpected error: %v", err)
		}
		if dialed != "127.0.0.1:9333" {
			t.Errorf("dialed = %q, want 127.0.0.1:9333", dialed)
		}
		if !strings.Contains(stdout.String(), "reachable at 9333") {
			t.Errorf("expected reachable at 9333 in output:\n%s", stdout.String())
		}
	})
}

func TestRunSubcommandInstallDryRun(t *testing.T) {
	t.Run("install --dry-run plans missing deps without executing", func(t *testing.T) {
		var stdout bytes.Buffer
		runCalled := false
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				switch file {
				case "brew", "npm", "go":
					return "/opt/homebrew/bin/" + file, nil
				default:
					return "", exec.ErrNotFound
				}
			},
			runFn: func(context.Context, string, []string, []string) (execx.CmdResult, error) {
				runCalled = true
				return execx.CmdResult{}, nil
			},
		}

		err := run(context.Background(), []string{"install", "--dry-run"}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
			exec:   execStub,
		})
		if err != nil {
			t.Fatalf("install --dry-run returned error: %v", err)
		}
		if runCalled {
			t.Fatal("install --dry-run must not execute commands")
		}
		out := stdout.String()
		for _, want := range []string{"[dry-run] agent-browser:", "[dry-run] tailcat:"} {
			if !strings.Contains(out, want) {
				t.Errorf("install --dry-run output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("install --local-only --dry-run skips tailcat", func(t *testing.T) {
		var stdout bytes.Buffer
		runCalled := false
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				switch file {
				case "brew", "npm":
					return "/opt/homebrew/bin/" + file, nil
				default:
					return "", exec.ErrNotFound
				}
			},
			runFn: func(context.Context, string, []string, []string) (execx.CmdResult, error) {
				runCalled = true
				return execx.CmdResult{}, nil
			},
		}

		err := run(context.Background(), []string{"install", "--local-only", "--dry-run"}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
			exec:   execStub,
		})
		if err != nil {
			t.Fatalf("install --local-only --dry-run returned error: %v", err)
		}
		if runCalled {
			t.Fatal("install --local-only --dry-run must not execute commands")
		}
		out := stdout.String()
		if !strings.Contains(out, "[dry-run] agent-browser:") {
			t.Errorf("expected agent-browser dry-run step:\n%s", out)
		}
		if !strings.Contains(out, "[skip] tailcat: skipped in --local-only mode") {
			t.Errorf("expected tailcat skipped in --local-only mode:\n%s", out)
		}
	})

	t.Run("install --with-chromium --dry-run includes chromium step", func(t *testing.T) {
		var stdout bytes.Buffer
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				return "/opt/homebrew/bin/" + file, nil
			},
		}

		err := run(context.Background(), []string{"install", "--with-chromium", "--dry-run"}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
			exec:   execStub,
		})
		if err != nil {
			t.Fatalf("install --with-chromium --dry-run returned error: %v", err)
		}
		if !strings.Contains(stdout.String(), "[dry-run] chromium: agent-browser install") {
			t.Errorf("expected chromium dry-run step:\n%s", stdout.String())
		}
	})
}

func TestRunSubcommandUpdateDryRun(t *testing.T) {
	t.Run("update --dry-run plans updates without executing", func(t *testing.T) {
		var stdout bytes.Buffer
		runCalled := false
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				return "/opt/homebrew/bin/" + file, nil
			},
			runFn: func(context.Context, string, []string, []string) (execx.CmdResult, error) {
				runCalled = true
				return execx.CmdResult{}, nil
			},
		}

		err := run(context.Background(), []string{"update", "--dry-run"}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
			exec:   execStub,
		})
		if err != nil {
			t.Fatalf("update --dry-run returned error: %v", err)
		}
		if runCalled {
			t.Fatal("update --dry-run must not execute commands")
		}
		out := stdout.String()
		for _, want := range []string{
			"[dry-run] agent-browser: brew upgrade agent-browser",
			"[dry-run] tailcat: brew upgrade tailcat",
			"[dry-run] tail-agent-browser: go install github.com/davidhsv/tail-agent-browser/cmd/tail-agent-browser@latest",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("update --dry-run output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("update --local-only --no-self --dry-run skips tailcat and self", func(t *testing.T) {
		var stdout bytes.Buffer
		runCalled := false
		execStub := &stubExecutor{
			lookPathFn: func(file string) (string, error) {
				return "/opt/homebrew/bin/" + file, nil
			},
			runFn: func(context.Context, string, []string, []string) (execx.CmdResult, error) {
				runCalled = true
				return execx.CmdResult{}, nil
			},
		}

		err := run(context.Background(), []string{"update", "--local-only", "--no-self", "--dry-run"}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
			exec:   execStub,
		})
		if err != nil {
			t.Fatalf("update --local-only --no-self --dry-run returned error: %v", err)
		}
		if runCalled {
			t.Fatal("update --local-only --no-self --dry-run must not execute commands")
		}
		out := stdout.String()
		for _, want := range []string{
			"[dry-run] agent-browser: brew upgrade agent-browser",
			"[skip] tailcat: skipped in --local-only mode",
			"[skip] tail-agent-browser: skipped (--no-self)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("update output missing %q:\n%s", want, out)
			}
		}
	})
}

func TestRunSubcommandAttachPrompt(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		var stdout bytes.Buffer
		err := run(context.Background(), []string{"attach-prompt"}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
		})
		if err != nil {
			t.Fatalf("attach-prompt returned error: %v", err)
		}
		out := stdout.String()
		for _, want := range []string{
			"`tail-agent-browser doctor`",
			"`tail-agent-browser install`",
			"chrome://inspect/#remote-debugging",
			"`tail-agent-browser`",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("default attach-prompt missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("local-only", func(t *testing.T) {
		var stdout bytes.Buffer
		err := run(context.Background(), []string{"attach-prompt", "--local-only"}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
		})
		if err != nil {
			t.Fatalf("attach-prompt --local-only returned error: %v", err)
		}
		out := stdout.String()
		for _, want := range []string{
			"`tail-agent-browser doctor --local-only`",
			"`tail-agent-browser install --local-only`",
			"`tail-agent-browser --local-only`",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("local-only attach-prompt missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "tailcat genkey") {
			t.Errorf("local-only attach-prompt should not mention tailcat genkey:\n%s", out)
		}
	})

	t.Run("persistent with tailcat-key and allow-domains", func(t *testing.T) {
		var stdout bytes.Buffer
		err := run(context.Background(), []string{
			"attach-prompt",
			"--persistent",
			"--tailcat-key", "whatsapp",
			"--allow-domains", "web.whatsapp.com",
		}, runtimeDeps{
			stdout: &stdout,
			stderr: &bytes.Buffer{},
		})
		if err != nil {
			t.Fatalf("attach-prompt persistent returned error: %v", err)
		}
		out := stdout.String()
		for _, want := range []string{
			"`tailcat genkey --key=whatsapp --fixed-region`",
			"TAIL_AGENT_BROWSER_TOKEN",
			`tail-agent-browser --persistent --tailcat-key whatsapp --allow-domains "web.whatsapp.com"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("persistent attach-prompt missing %q:\n%s", want, out)
			}
		}
	})
}

func TestRunVersionAndUnknownSubcommand(t *testing.T) {
	origVersion := version
	version = "v1.2.3-test"
	t.Cleanup(func() { version = origVersion })

	for _, args := range [][]string{{"version"}, {"--version"}, {"-version"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout bytes.Buffer
			err := run(context.Background(), args, runtimeDeps{
				stdout: &stdout,
				stderr: &bytes.Buffer{},
			})
			if err != nil {
				t.Fatalf("run(%v) returned error: %v", args, err)
			}
			if got, want := stdout.String(), "tail-agent-browser v1.2.3-test\n"; got != want {
				t.Errorf("stdout = %q, want %q", got, want)
			}
		})
	}

	t.Run("unknown subcommand", func(t *testing.T) {
		err := run(context.Background(), []string{"frobnicate"}, runtimeDeps{
			stdout: &bytes.Buffer{},
			stderr: &bytes.Buffer{},
		})
		if err == nil {
			t.Fatal("expected error for unknown subcommand")
		}
		want := `unknown command "frobnicate" (run 'tail-agent-browser --help' for usage)`
		if err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})
}

func TestRunSubcommandHelp(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{args: []string{"doctor", "--help"}, want: "Usage: tail-agent-browser doctor [flags]"},
		{args: []string{"doctor", "-h"}, want: "Usage: tail-agent-browser doctor [flags]"},
		{args: []string{"install", "--help"}, want: "Usage: tail-agent-browser install [flags]"},
		{args: []string{"install", "-h"}, want: "Usage: tail-agent-browser install [flags]"},
		{args: []string{"update", "--help"}, want: "Usage: tail-agent-browser update [flags]"},
		{args: []string{"update", "-h"}, want: "Usage: tail-agent-browser update [flags]"},
		{args: []string{"attach-prompt", "--help"}, want: "Usage: tail-agent-browser attach-prompt [flags]"},
		{args: []string{"attach-prompt", "-h"}, want: "Usage: tail-agent-browser attach-prompt [flags]"},
		{args: []string{"version", "--help"}, want: "Usage: tail-agent-browser version"},
		{args: []string{"version", "-h"}, want: "Usage: tail-agent-browser version"},
		{args: []string{"help"}, want: "Usage: tail-agent-browser [flags]"},
		{args: []string{"help", "--help"}, want: "Usage: tail-agent-browser [flags]"},
		{args: []string{"help", "doctor"}, want: "Usage: tail-agent-browser doctor [flags]"},
	}

	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var stdout bytes.Buffer
			err := run(context.Background(), tc.args, runtimeDeps{
				stdout: &stdout,
				stderr: &bytes.Buffer{},
			})
			if err != nil {
				t.Fatalf("run(%v) returned unexpected error: %v", tc.args, err)
			}
			if !strings.Contains(stdout.String(), tc.want) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.want)
			}
		})
	}
}

type syncPromptWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	written chan struct{}
	once    sync.Once
}

func (w *syncPromptWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	w.once.Do(func() { close(w.written) })
	return n, err
}

func (w *syncPromptWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestRunPromptOnlyMode(t *testing.T) {
	const tok = "prompt-only-test-token-0123456789abcdef"

	out := &syncPromptWriter{written: make(chan struct{})}
	br := &stubBrowser{}
	tun := &stubTunnel{startAddr: "tcprompt123"}
	bannerCalled := atomic.Bool{}

	deps := runtimeDeps{
		stdin:  strings.NewReader(""),
		stdout: out,
		stderr: &bytes.Buffer{},
		getenv: emptyEnv,
		isTTY:  func(io.Reader) bool { return false },
		exec:   &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			return tun
		},
		newAuth: func() (*security.Authenticator, error) {
			return security.NewAuthenticator(tok)
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return &promptOnlyCheckLogger{
				Logger:       supervise.NewTerminalLoggerWithColor(w, false),
				bannerCalled: &bannerCalled,
			}
		},
		shutdownTimeout:  2 * time.Second,
		detachDrainDelay: 10 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, []string{"--isolated", "--prompt-only", "--allow-domains", "example.com", "--port", "0"}, deps)
	}()

	select {
	case <-out.written:
	case err := <-runDone:
		t.Fatalf("run exited prematurely: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for --prompt-only output")
	}

	startupOutput := out.String()
	wantPrompt := supervise.FormatAgentPrompt(supervise.BannerInfo{
		Mode:               string(config.ModeIsolated),
		BaseURL:            "http://tcprompt123",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
		Token:              tok,
		AllowDomains:       []string{"example.com"},
		ConfirmMode:        string(config.ConfirmOff),
	}) + "\n"

	if startupOutput != wantPrompt {
		t.Fatalf("--prompt-only startup output mismatch:\ngot:\n%q\nwant:\n%q", startupOutput, wantPrompt)
	}
	if bannerCalled.Load() {
		t.Fatal("PrintBanner must not be called when --prompt-only is set")
	}
	for _, forbidden := range []string{"====", "Copy & paste this prompt", "Press Ctrl+C"} {
		if strings.Contains(startupOutput, forbidden) {
			t.Errorf("--prompt-only output must not contain banner chrome %q:\n%s", forbidden, startupOutput)
		}
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run returned error on cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}
}

type promptOnlyCheckLogger struct {
	supervise.Logger
	bannerCalled *atomic.Bool
}

func (l *promptOnlyCheckLogger) PrintBanner(info supervise.BannerInfo) {
	l.bannerCalled.Store(true)
	l.Logger.PrintBanner(info)
}
