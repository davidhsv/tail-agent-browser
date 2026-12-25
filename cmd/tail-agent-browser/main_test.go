package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
	startErr  error
	started   atomic.Bool
	closed    atomic.Bool
	localAddr string
	onClose   func(localAddr string)
	mu        sync.Mutex
}

func (t *stubTunnel) Start(ctx context.Context, localAddr string) (tunnel.Endpoint, error) {
	if t.startErr != nil {
		return tunnel.Endpoint{}, t.startErr
	}
	t.mu.Lock()
	t.localAddr = localAddr
	t.mu.Unlock()
	t.started.Store(true)
	return tunnel.Endpoint{
		Address:            "tcfake123",
		BaseURL:            "http://tcfake123",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
	}, nil
}

func (t *stubTunnel) Close() error {
	t.closed.Store(true)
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
}

func (e *stubExecutor) LookPath(file string) (string, error) {
	if e.lookPathFn != nil {
		return e.lookPathFn(file)
	}
	return "/usr/local/bin/" + file, nil
}

func (e *stubExecutor) Run(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
	return execx.CmdResult{}, nil
}

func (e *stubExecutor) Start(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
	return nil, errors.New("not implemented")
}

type notifyingLogger struct {
	supervise.Logger
	bannerCh chan supervise.BannerInfo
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

func (l *notifyingLogger) LogWarn(msg string) {
	l.mu.Lock()
	l.warns = append(l.warns, msg)
	l.mu.Unlock()
	l.Logger.LogWarn(msg)
}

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
		isTTY:  func(io.Reader) bool { return false },
		exec:   &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config) tunnel.Tunnel {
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
		isTTY:  func(io.Reader) bool { return false },
		exec:   &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config) tunnel.Tunnel {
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
		newTunnel: func(exec execx.Executor, cfg config.Config) tunnel.Tunnel {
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
			exec:   &stubExecutor{},
			newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
				return br
			},
			newTunnel: func(exec execx.Executor, cfg config.Config) tunnel.Tunnel {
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
			exec:   &stubExecutor{},
			newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
				return br
			},
			newTunnel: func(exec execx.Executor, cfg config.Config) tunnel.Tunnel {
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
	})
	if err != nil {
		t.Fatalf("--help returned error: %v", err)
	}
	if !strings.Contains(stdout.String(), "Usage: tail-agent-browser") {
		t.Fatalf("expected usage output, got:\n%s", stdout.String())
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

	localTun := deps.newTunnel(&stubExecutor{}, config.Config{LocalOnly: true})
	if _, ok := localTun.(*tunnel.LocalTunnel); !ok {
		t.Fatalf("expected *tunnel.LocalTunnel for --local-only, got %T", localTun)
	}

	remoteTun := deps.newTunnel(&stubExecutor{}, config.Config{LocalOnly: false})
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
		isTTY:  func(io.Reader) bool { return false },
		exec:   &stubExecutor{},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return br
		},
		newTunnel: func(exec execx.Executor, cfg config.Config) tunnel.Tunnel {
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
