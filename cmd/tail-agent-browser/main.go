package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/browser"
	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/deps"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
	"github.com/davidhsv/tail-agent-browser/internal/guide"
	"github.com/davidhsv/tail-agent-browser/internal/preflight"
	"github.com/davidhsv/tail-agent-browser/internal/security"
	"github.com/davidhsv/tail-agent-browser/internal/server"
	"github.com/davidhsv/tail-agent-browser/internal/supervise"
	"github.com/davidhsv/tail-agent-browser/internal/tunnel"
)

var version = "dev"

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

func run(ctx context.Context, args []string, rt runtimeDeps) error {
	rt = normalizeDeps(rt)

	// 0. Dispatch root version flag and subcommands before bridge flag parsing.
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version") {
		_, _ = fmt.Fprintf(rt.stdout, "tail-agent-browser %s\n", version)
		return nil
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return runSubcommand(ctx, args[0], args[1:], rt)
	}

	// 1. Parse and validate CLI flags and environment variables.
	cfg, err := config.ParseFlagsWithEnv(args, rt.getenv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(rt.stdout)
			return nil
		}
		return err
	}

	logger := rt.newLogger(rt.stdout, cfg.NoColor)

	// 2. Display any non-fatal configuration warnings.
	for _, w := range cfg.Warnings() {
		logger.LogWarn(w)
	}

	// 3. Run preflight checks.
	if err := rt.preflightCheck(ctx, rt.exec, cfg, rt.preflightOpts); err != nil {
		return fmt.Errorf("preflight check failed: %w", err)
	}

	// 4. Initialize security, browser, tunnel, and HTTP server components.
	var auth *security.Authenticator
	if cfg.Token != "" {
		auth, err = security.NewAuthenticator(cfg.Token)
	} else {
		auth, err = rt.newAuth()
	}
	if err != nil {
		return fmt.Errorf("initialize authenticator: %w", err)
	}

	allowlist, err := security.NewAllowlist(cfg.AllowDomains)
	if err != nil {
		return fmt.Errorf("initialize allowlist: %w", err)
	}

	tty := rt.isTTY(rt.stdin)
	if cfg.ConfirmActions != config.ConfirmOff && !tty {
		logger.LogWarn("--confirm-actions is enabled without an interactive TTY; actions requiring confirmation will return HTTP 403")
	}

	confirmer, err := security.NewPromptConfirmer(cfg.ConfirmActions, cfg.ConfirmPatterns, rt.stdin, rt.stdout, tty)
	if err != nil {
		return fmt.Errorf("initialize confirmer: %w", err)
	}

	br := rt.newBrowser(rt.exec, cfg)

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

	tun := rt.newTunnel(rt.exec, cfg, tailcatOpts)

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
		cleanupCtx, cancel := context.WithTimeout(context.Background(), rt.shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(cleanupCtx)
		return fmt.Errorf("start browser session: %w", err)
	}

	// 7. Start the exposure tunnel.
	ep, err := tun.Start(ctx, localAddr)
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), rt.shutdownTimeout)
		defer cancel()
		_ = br.Detach(cleanupCtx)
		_ = srv.Shutdown(cleanupCtx)
		return fmt.Errorf("start tunnel: %w", err)
	}

	// 8. Populate live guide parameters and print the supervision banner or prompt.
	guideUpdateMu.Lock()
	if !reconnected {
		srv.SetGuideParams(makeGuideParams(ep))
	}
	guideUpdateMu.Unlock()

	bannerInfo := supervise.BannerInfo{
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
	}
	if cfg.PromptOnly {
		_, _ = io.WriteString(rt.stdout, supervise.FormatAgentPrompt(bannerInfo)+"\n")
	} else {
		logger.PrintBanner(bannerInfo)
	}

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
	shutdownCtx, cancel := context.WithTimeout(context.Background(), rt.shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.LogWarn(fmt.Sprintf("server shutdown error: %v", err))
	}
	if clientDetached && !cfg.LocalOnly && rt.detachDrainDelay > 0 {
		timer := time.NewTimer(rt.detachDrainDelay)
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

func runSubcommand(ctx context.Context, cmd string, args []string, rt runtimeDeps) error {
	switch cmd {
	case "doctor":
		return runDoctor(ctx, args, rt)
	case "install":
		return runInstall(ctx, args, rt)
	case "update":
		return runUpdate(ctx, args, rt)
	case "attach-prompt":
		return runAttachPrompt(args, rt)
	case "version":
		return runVersion(args, rt)
	case "help":
		return runHelp(args, rt)
	default:
		return fmt.Errorf("unknown command %q (run 'tail-agent-browser --help' for usage)", cmd)
	}
}

func runDoctor(ctx context.Context, args []string, rt runtimeDeps) error {
	fs := flag.NewFlagSet("tail-agent-browser doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		localOnly bool
		cdp       string
	)
	fs.BoolVar(&localOnly, "local-only", false, "Check local-only mode (tailcat is optional)")
	fs.StringVar(&cdp, "cdp", "", "Explicit Chrome DevTools Protocol port or URL to probe")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printDoctorUsage(rt.stdout)
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	mgr := deps.NewManager(rt.exec, rt.stdout)
	report := mgr.Doctor(ctx, deps.Options{
		LocalOnly:     localOnly,
		CDP:           strings.TrimSpace(cdp),
		PreflightOpts: rt.preflightOpts,
	})
	_, _ = io.WriteString(rt.stdout, mgr.FormatDoctor(report))
	if !report.OK() {
		return errors.New("missing required dependencies; run 'tail-agent-browser install'")
	}
	return nil
}

func runInstall(ctx context.Context, args []string, rt runtimeDeps) error {
	fs := flag.NewFlagSet("tail-agent-browser install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		localOnly    bool
		withChromium bool
		dryRun       bool
	)
	fs.BoolVar(&localOnly, "local-only", false, "Skip installing tailcat")
	fs.BoolVar(&withChromium, "with-chromium", false, "Also install managed Chromium via 'agent-browser install'")
	fs.BoolVar(&dryRun, "dry-run", false, "Print planned install commands without executing them")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printInstallUsage(rt.stdout)
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	_, err := deps.NewManager(rt.exec, rt.stdout).Install(ctx, deps.Options{
		LocalOnly:    localOnly,
		WithChromium: withChromium,
		DryRun:       dryRun,
	})
	return err
}

func runUpdate(ctx context.Context, args []string, rt runtimeDeps) error {
	fs := flag.NewFlagSet("tail-agent-browser update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		localOnly bool
		noSelf    bool
		dryRun    bool
	)
	fs.BoolVar(&localOnly, "local-only", false, "Skip updating tailcat")
	fs.BoolVar(&noSelf, "no-self", false, "Skip updating tail-agent-browser itself")
	fs.BoolVar(&dryRun, "dry-run", false, "Print planned update commands without executing them")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUpdateUsage(rt.stdout)
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	_, err := deps.NewManager(rt.exec, rt.stdout).Update(ctx, deps.Options{
		LocalOnly: localOnly,
		NoSelf:    noSelf,
		DryRun:    dryRun,
	})
	return err
}

func runAttachPrompt(args []string, rt runtimeDeps) error {
	fs := flag.NewFlagSet("tail-agent-browser attach-prompt", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		localOnly    bool
		persistent   bool
		tailcatKey   string
		allowDomains string
	)
	fs.BoolVar(&localOnly, "local-only", false, "Generate prompt for --local-only mode (no tailcat)")
	fs.BoolVar(&persistent, "persistent", false, "Include persistent session and credential setup steps")
	fs.StringVar(&tailcatKey, "tailcat-key", "", "Persistent tailcat key name or file path")
	fs.StringVar(&allowDomains, "allow-domains", "", "Comma-separated list of allowed domains to include")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printAttachPromptUsage(rt.stdout)
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	var domains []string
	if strings.TrimSpace(allowDomains) != "" {
		for _, part := range strings.Split(allowDomains, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				domains = append(domains, trimmed)
			}
		}
	}

	prompt := deps.RenderAttachPrompt(deps.AttachPromptOptions{
		LocalOnly:    localOnly,
		Persistent:   persistent,
		TailcatKey:   strings.TrimSpace(tailcatKey),
		AllowDomains: domains,
	})
	_, _ = io.WriteString(rt.stdout, prompt)
	return nil
}

func runVersion(args []string, rt runtimeDeps) error {
	fs := flag.NewFlagSet("tail-agent-browser version", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printVersionUsage(rt.stdout)
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	_, _ = fmt.Fprintf(rt.stdout, "tail-agent-browser %s\n", version)
	return nil
}

func runHelp(args []string, rt runtimeDeps) error {
	fs := flag.NewFlagSet("tail-agent-browser help", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(rt.stdout)
			return nil
		}
		return err
	}
	if fs.NArg() == 0 {
		printUsage(rt.stdout)
		return nil
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	switch fs.Arg(0) {
	case "doctor":
		printDoctorUsage(rt.stdout)
	case "install":
		printInstallUsage(rt.stdout)
	case "update":
		printUpdateUsage(rt.stdout)
	case "attach-prompt":
		printAttachPromptUsage(rt.stdout)
	case "version":
		printVersionUsage(rt.stdout)
	case "help":
		printUsage(rt.stdout)
	default:
		return fmt.Errorf("unknown command %q (run 'tail-agent-browser --help' for usage)", fs.Arg(0))
	}
	return nil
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
       tail-agent-browser <command> [flags]

Expose a local browser session to a remote AI agent over an authenticated,
supervised HTTP API (via a tailcat tunnel or localhost).

Commands:
  doctor           Check local dependencies and Chrome attach readiness
  install          Install missing dependencies (agent-browser, tailcat, optional Chromium)
  update           Update installed dependencies and tail-agent-browser itself
  attach-prompt    Print a step-by-step setup prompt to paste into Claude or another AI assistant
  version          Print the tail-agent-browser version
  help             Show this help message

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
  --prompt-only              Print only the ready-to-paste AI agent control prompt on startup instead of the full banner
  --session string           Explicit agent-browser session ID (auto-generated if empty)
  --persistent               Keep session and bridge open across multiple agent runs (ignore POST /detach shutdown, auto-reconnect tunnel)
  --tailcat-key string       Persistent tailcat key name or file path (empty uses ephemeral --key=new)
  --version                  Print the tail-agent-browser version
  -h, --help                 Show this help message

Environment:
  TAIL_AGENT_BROWSER_TOKEN   Stable Bearer token (>= 32 chars, no whitespace; auto-generated if unset)

Run 'tail-agent-browser <command> --help' for command-specific flags.
`)
}

func printDoctorUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, `Usage: tail-agent-browser doctor [flags]

Check local CLI dependencies (agent-browser, tailcat, optional tools) and
Chrome remote debugging attach readiness.

Flags:
  --local-only    Check local-only mode (tailcat is optional)
  --cdp string    Explicit Chrome DevTools Protocol port or URL to probe
  -h, --help      Show this help message
`)
}

func printInstallUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, `Usage: tail-agent-browser install [flags]

Install missing local dependencies (agent-browser, tailcat, and optionally
managed Chromium for --isolated mode).

Flags:
  --local-only      Skip installing tailcat
  --with-chromium   Also install managed Chromium via 'agent-browser install'
  --dry-run         Print planned install commands without executing them
  -h, --help        Show this help message
`)
}

func printUpdateUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, `Usage: tail-agent-browser update [flags]

Update installed dependencies (agent-browser, tailcat) and tail-agent-browser
itself.

Flags:
  --local-only   Skip updating tailcat
  --no-self      Skip updating tail-agent-browser itself
  --dry-run      Print planned update commands without executing them
  -h, --help     Show this help message
`)
}

func printAttachPromptUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, `Usage: tail-agent-browser attach-prompt [flags]

Print a ready-to-paste English setup prompt that guides Claude (or any AI
assistant) through attaching Chrome and starting tail-agent-browser.

Flags:
  --local-only             Generate prompt for --local-only mode (no tailcat)
  --persistent             Include persistent session and credential setup steps
  --tailcat-key string     Persistent tailcat key name or file path
  --allow-domains string   Comma-separated list of allowed domains to include
  -h, --help               Show this help message
`)
}

func printVersionUsage(w io.Writer) {
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, `Usage: tail-agent-browser version

Print the tail-agent-browser version.

Flags:
  -h, --help   Show this help message
`)
}
