package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/browser"
	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
	"github.com/davidhsv/tail-agent-browser/internal/guide"
	"github.com/davidhsv/tail-agent-browser/internal/preflight"
	"github.com/davidhsv/tail-agent-browser/internal/security"
	"github.com/davidhsv/tail-agent-browser/internal/server"
	"github.com/davidhsv/tail-agent-browser/internal/supervise"
	"github.com/davidhsv/tail-agent-browser/internal/tunnel"
)

const (
	defaultShutdownTimeout = 5 * time.Second
	defaultDetachDrain     = 250 * time.Millisecond
)

type runtimeDeps struct {
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	getenv           func(string) string
	isTTY            func(io.Reader) bool
	exec             execx.Executor
	preflightOpts    preflight.Options
	preflightCheck   func(ctx context.Context, exec execx.Executor, cfg config.Config, opts preflight.Options) error
	newBrowser       func(exec execx.Executor, cfg config.Config) browser.Browser
	newTunnel        func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel
	newAuth          func() (*security.Authenticator, error)
	newLogger        func(w io.Writer, noColor bool) supervise.Logger
	shutdownTimeout  time.Duration
	detachDrainDelay time.Duration
}

func defaultRuntimeDeps() runtimeDeps {
	return runtimeDeps{
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		getenv: os.Getenv,
		isTTY:  isTerminal,
		exec:   execx.NewOSExecutor(),
		preflightCheck: func(ctx context.Context, exec execx.Executor, cfg config.Config, opts preflight.Options) error {
			return preflight.Check(ctx, exec, cfg, opts)
		},
		newBrowser: func(exec execx.Executor, cfg config.Config) browser.Browser {
			return browser.NewAgentBrowser(exec, cfg)
		},
		newTunnel: func(exec execx.Executor, cfg config.Config, opts tunnel.TailcatOptions) tunnel.Tunnel {
			if cfg.LocalOnly {
				return tunnel.NewLocalTunnel()
			}
			return tunnel.NewTailcatTunnel(exec, opts)
		},
		newAuth: func() (*security.Authenticator, error) {
			return security.NewRandomAuthenticator()
		},
		newLogger: func(w io.Writer, noColor bool) supervise.Logger {
			return supervise.NewTerminalLogger(w, noColor)
		},
		shutdownTimeout:  defaultShutdownTimeout,
		detachDrainDelay: defaultDetachDrain,
	}
}

func normalizeDeps(d runtimeDeps) runtimeDeps {
	def := defaultRuntimeDeps()
	if d.stdin == nil {
		d.stdin = def.stdin
	}
	if d.stdout == nil {
		d.stdout = def.stdout
	}
	if d.stderr == nil {
		d.stderr = def.stderr
	}
	if d.getenv == nil {
		d.getenv = def.getenv
	}
	if d.isTTY == nil {
		d.isTTY = def.isTTY
	}
	if d.exec == nil {
		d.exec = def.exec
	}
	if d.preflightCheck == nil {
		d.preflightCheck = def.preflightCheck
	}
	if d.newBrowser == nil {
		d.newBrowser = def.newBrowser
	}
	if d.newTunnel == nil {
		d.newTunnel = def.newTunnel
	}
	if d.newAuth == nil {
		d.newAuth = def.newAuth
	}
	if d.newLogger == nil {
		d.newLogger = def.newLogger
	}
	if d.shutdownTimeout <= 0 {
		d.shutdownTimeout = def.shutdownTimeout
	}
	if d.detachDrainDelay == 0 {
		d.detachDrainDelay = def.detachDrainDelay
	}
	return d
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], defaultRuntimeDeps()); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, deps runtimeDeps) error {
	deps = normalizeDeps(deps)

	// 1. Parse and validate CLI flags and environment variables.
	cfg, err := config.ParseFlagsWithEnv(args, deps.getenv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(deps.stdout)
			return nil
		}
		return err
	}

	logger := deps.newLogger(deps.stdout, cfg.NoColor)

	// 2. Display any non-fatal configuration warnings.
	for _, w := range cfg.Warnings() {
		logger.LogWarn(w)
	}

	// 3. Run preflight checks.
	if err := deps.preflightCheck(ctx, deps.exec, cfg, deps.preflightOpts); err != nil {
		return fmt.Errorf("preflight check failed: %w", err)
	}

	// 4. Initialize security, browser, tunnel, and HTTP server components.
	var auth *security.Authenticator
	if cfg.Token != "" {
		auth, err = security.NewAuthenticator(cfg.Token)
	} else {
		auth, err = deps.newAuth()
	}
	if err != nil {
		return fmt.Errorf("initialize authenticator: %w", err)
	}

	allowlist, err := security.NewAllowlist(cfg.AllowDomains)
	if err != nil {
		return fmt.Errorf("initialize allowlist: %w", err)
	}

	tty := deps.isTTY(deps.stdin)
	if cfg.ConfirmActions != config.ConfirmOff && !tty {
		logger.LogWarn("--confirm-actions is enabled without an interactive TTY; actions requiring confirmation will return HTTP 403")
	}

	confirmer, err := security.NewPromptConfirmer(cfg.ConfirmActions, cfg.ConfirmPatterns, deps.stdin, deps.stdout, tty)
	if err != nil {
		return fmt.Errorf("initialize confirmer: %w", err)
	}

	br := deps.newBrowser(deps.exec, cfg)

	makeGuideParams := func(ep tunnel.Endpoint) guide.Params {
		return guide.Params{
			Mode:               string(cfg.Mode),
			BaseURL:            ep.BaseURL,
			CurlPrefix:         ep.CurlPrefix,
			FallbackCurlPrefix: ep.FallbackCurlPrefix,
			Token:              auth.Token(),
			AllowDomains:       cfg.AllowDomains,
			ConfirmMode:        string(cfg.ConfirmActions),
			Persistent:         cfg.Persistent,
		}
	}

	var (
		srv           *server.Server
		guideUpdateMu sync.Mutex
		reconnected   bool
	)

	tailcatOpts := tunnel.TailcatOptions{
		Key:           cfg.TailcatKey,
		AutoReconnect: cfg.Persistent,
		OnEvent: func(msg string) {
			logger.LogWarn(msg)
		},
		OnReconnect: func(ep tunnel.Endpoint) {
			guideUpdateMu.Lock()
			reconnected = true
			srv.SetGuideParams(makeGuideParams(ep))
			guideUpdateMu.Unlock()
			logger.LogInfo("tailcat tunnel reconnected: " + ep.BaseURL)
		},
	}

	tun := deps.newTunnel(deps.exec, cfg, tailcatOpts)

	var tunnelHealth func() string
	if hr, ok := tun.(tunnel.HealthReporter); ok {
		tunnelHealth = hr.HealthStatus
	} else {
		tunnelHealth = func() string { return tunnel.HealthOK }
	}

	detachCh := make(chan struct{})
	var detachOnce sync.Once

	srv = server.New(server.Options{
		Browser:      br,
		Auth:         auth,
		Allowlist:    allowlist,
		Confirmer:    confirmer,
		Logger:       logger,
		GuideParams:  makeGuideParams(tunnel.Endpoint{}),
		Persistent:   cfg.Persistent,
		Mode:         string(cfg.Mode),
		TunnelHealth: tunnelHealth,
		OnDetach: func() {
			detachOnce.Do(func() {
				close(detachCh)
			})
		},
	})

	// 5. Start the local HTTP server.
	listenAddr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	localAddr, err := srv.Start(listenAddr)
	if err != nil {
		return fmt.Errorf("start HTTP server: %w", err)
	}

	// 6. Start or attach the browser session.
	if err := br.Start(ctx); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), deps.shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(cleanupCtx)
		return fmt.Errorf("start browser session: %w", err)
	}

	// 7. Start the exposure tunnel.
	ep, err := tun.Start(ctx, localAddr)
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), deps.shutdownTimeout)
		defer cancel()
		_ = br.Detach(cleanupCtx)
		_ = srv.Shutdown(cleanupCtx)
		return fmt.Errorf("start tunnel: %w", err)
	}

	// 8. Populate live guide parameters and print the supervision banner.
	guideUpdateMu.Lock()
	if !reconnected {
		srv.SetGuideParams(makeGuideParams(ep))
	}
	guideUpdateMu.Unlock()

	logger.PrintBanner(supervise.BannerInfo{
		Mode:               string(cfg.Mode),
		LocalAddr:          localAddr,
		BaseURL:            ep.BaseURL,
		CurlPrefix:         ep.CurlPrefix,
		FallbackCurlPrefix: ep.FallbackCurlPrefix,
		Token:              auth.Token(),
		AllowDomains:       cfg.AllowDomains,
		ConfirmMode:        string(cfg.ConfirmActions),
		Persistent:         cfg.Persistent,
		StableToken:        cfg.Token != "",
		TailcatKey:         cfg.TailcatKey,
	})

	// 9. Block until interrupted, detached by client, or server failure.
	var (
		runErr         error
		clientDetached bool
	)
	select {
	case <-ctx.Done():
		logger.LogInfo("Interrupt received; shutting down...")
	case <-detachCh:
		clientDetached = true
		logger.LogInfo("Session detached by client; shutting down...")
	case srvErr := <-srv.Err():
		runErr = fmt.Errorf("HTTP server error: %w", srvErr)
		logger.LogWarn(runErr.Error())
	}

	// 10. Graceful shutdown using a fresh timeout context:
	// stop the local HTTP server first so any in-flight POST /detach response finishes,
	// briefly drain the remote tunnel on client-initiated detach, then close the tunnel
	// and detach the browser (idempotent).
	shutdownCtx, cancel := context.WithTimeout(context.Background(), deps.shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.LogWarn(fmt.Sprintf("server shutdown error: %v", err))
	}
	if clientDetached && !cfg.LocalOnly && deps.detachDrainDelay > 0 {
		timer := time.NewTimer(deps.detachDrainDelay)
		select {
		case <-timer.C:
		case <-shutdownCtx.Done():
			timer.Stop()
		}
	}
	if err := tun.Close(); err != nil {
		logger.LogWarn(fmt.Sprintf("tunnel close error: %v", err))
	}
	if err := br.Detach(shutdownCtx); err != nil {
		logger.LogWarn(fmt.Sprintf("browser detach error: %v", err))
	}

	logger.LogInfo("Shutdown complete.")
	return runErr
}

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func printUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, `Usage: tail-agent-browser [flags]

Expose a local browser session to a remote AI agent over an authenticated,
supervised HTTP API (via a tailcat tunnel or localhost).

Flags:
  --attach                   Attach to an existing Chrome browser (default true)
  --isolated                 Launch an isolated headless browser instance
  --cdp string               Explicit Chrome DevTools Protocol port or URL (attach mode only)
  --headed                   Show browser window in isolated mode
  --no-pin-tab               Do not pin browser actions to a dedicated tab
  --local-only               Bind only to localhost without starting a Tailscale tunnel
  --port int                 Local HTTP listen port (0 selects an ephemeral port)
  --allow-domains string     Comma-separated list of allowed domains or wildcard patterns
  --confirm-actions string   Interactive confirmation mode: off, destructive, or all (default "off")
  --confirm-pattern string   Comma-separated regex patterns requiring confirmation
  --no-color                 Disable ANSI color output
  --session string           Explicit agent-browser session ID (auto-generated if empty)
  --persistent               Keep session and bridge open across multiple agent runs (ignore POST /detach shutdown, auto-reconnect tunnel)
  --tailcat-key string       Persistent tailcat key name or file path (empty uses ephemeral --key=new)
  -h, --help                 Show this help message

Environment:
  TAIL_AGENT_BROWSER_TOKEN   Stable Bearer token (>= 32 chars, no whitespace; auto-generated if unset)
`)
}
