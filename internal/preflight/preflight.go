package preflight

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
)

const defaultDialTimeout = 2 * time.Second

// Options customizes environment lookups and probing for preflight checks.
// Nil or empty fields default to real OS functions.
type Options struct {
	HomeDir      string
	LocalAppData string
	GOOS         string
	StatFunc     func(string) (os.FileInfo, error)
	DialFunc     func(ctx context.Context, network, addr string) error
}

// Check verifies local dependencies and (in attach mode) Chrome remote debugging reachability.
func Check(ctx context.Context, exec execx.Executor, cfg config.Config, opts Options) error {
	if exec == nil {
		exec = execx.NewOSExecutor()
	}
	opts = normalizeOptions(opts)

	if _, err := exec.LookPath("agent-browser"); err != nil {
		return fmt.Errorf(
			"agent-browser not found in PATH (%w). Install it with `npm install -g agent-browser` or `brew install agent-browser`",
			err,
		)
	}

	if !cfg.LocalOnly {
		if _, err := exec.LookPath("tailcat"); err != nil {
			return fmt.Errorf(
				"tailcat not found in PATH (%w). Install it with `brew install tailcat` or `go install github.com/tailscale/tailcat/cmd/tailcat@latest` (or run with --local-only)",
				err,
			)
		}
	}

	if cfg.Mode == config.ModeAttach {
		return checkAttachChrome(ctx, cfg, opts)
	}

	return nil
}

func normalizeOptions(opts Options) Options {
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.HomeDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			opts.HomeDir = home
		}
	}
	if opts.LocalAppData == "" {
		opts.LocalAppData = os.Getenv("LOCALAPPDATA")
	}
	if opts.StatFunc == nil {
		opts.StatFunc = os.Stat
	}
	if opts.DialFunc == nil {
		opts.DialFunc = defaultTCPDial
	}
	return opts
}

func defaultTCPDial(ctx context.Context, network, addr string) error {
	dialer := &net.Dialer{Timeout: defaultDialTimeout}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

func checkAttachChrome(ctx context.Context, cfg config.Config, opts Options) error {
	if strings.TrimSpace(cfg.CDP) != "" {
		addr, err := parseCDPAddress(cfg.CDP)
		if err != nil {
			return fmt.Errorf("invalid --cdp target %q: %w", cfg.CDP, err)
		}
		if err := dialWithTimeout(ctx, opts.DialFunc, addr); err != nil {
			return fmt.Errorf(
				"cannot reach Chrome DevTools endpoint %q (%s): %w. Ensure Chrome is running with remote debugging enabled on that address, or run with --isolated",
				cfg.CDP,
				addr,
				err,
			)
		}
		return nil
	}

	// Auto-connect preflight: check DevToolsActivePort in standard user-data dirs first,
	// or TCP reachability on 127.0.0.1:9222 / 127.0.0.1:9229.
	// Never open a WebSocket handshake here to avoid duplicate Chrome 144+ permission prompts.
	for _, candidate := range devToolsActivePortPaths(opts) {
		info, err := opts.StatFunc(candidate)
		if err == nil && (info == nil || !info.IsDir()) {
			return nil
		}
	}

	for _, addr := range []string{"127.0.0.1:9222", "127.0.0.1:9229"} {
		if err := dialWithTimeout(ctx, opts.DialFunc, addr); err == nil {
			return nil
		}
	}

	return fmt.Errorf(
		"no attachable Chrome remote debugging session detected. Enable remote debugging in Chrome at chrome://inspect/#remote-debugging, launch Chrome with --remote-debugging-port=9222, or start in isolated mode with --isolated",
	)
}

func dialWithTimeout(ctx context.Context, dialFn func(context.Context, string, string) error, addr string) error {
	dialCtx := ctx
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		dialCtx, cancel = context.WithTimeout(ctx, defaultDialTimeout)
		defer cancel()
	}
	return dialFn(dialCtx, "tcp", addr)
}

func parseCDPAddress(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("empty CDP target")
	}

	// Bare port number (e.g. "9222").
	if isDigits(trimmed) {
		if err := validatePort(trimmed); err != nil {
			return "", err
		}
		return net.JoinHostPort("127.0.0.1", trimmed), nil
	}

	// URL form: http://..., https://..., ws://..., wss://...
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return "", err
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "ws", "wss":
		default:
			return "", fmt.Errorf("unsupported scheme %q (expected http, https, ws, or wss)", u.Scheme)
		}
		host := u.Hostname()
		if host == "" {
			return "", fmt.Errorf("missing host in URL")
		}
		port := u.Port()
		if port == "" {
			switch strings.ToLower(u.Scheme) {
			case "https", "wss":
				port = "443"
			default:
				port = "80"
			}
		} else if err := validatePort(port); err != nil {
			return "", err
		}
		return net.JoinHostPort(host, port), nil
	}

	// Bare host:port (e.g. "127.0.0.1:9222" or "[::1]:9222").
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", fmt.Errorf("expected port, host:port, or http(s)/ws(s) URL: %w", err)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if err := validatePort(port); err != nil {
		return "", err
	}
	return net.JoinHostPort(host, port), nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validatePort(port string) error {
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}

func devToolsActivePortPaths(opts Options) []string {
	switch opts.GOOS {
	case "darwin":
		if opts.HomeDir == "" {
			return nil
		}
		base := joinPlatformPath("darwin", opts.HomeDir, "Library", "Application Support")
		return []string{
			joinPlatformPath("darwin", base, "Google", "Chrome", "DevToolsActivePort"),
			joinPlatformPath("darwin", base, "Google", "Chrome Canary", "DevToolsActivePort"),
			joinPlatformPath("darwin", base, "Chromium", "DevToolsActivePort"),
			joinPlatformPath("darwin", base, "BraveSoftware", "Brave-Browser", "DevToolsActivePort"),
		}
	case "linux":
		if opts.HomeDir == "" {
			return nil
		}
		base := joinPlatformPath("linux", opts.HomeDir, ".config")
		return []string{
			joinPlatformPath("linux", base, "google-chrome", "DevToolsActivePort"),
			joinPlatformPath("linux", base, "google-chrome-unstable", "DevToolsActivePort"),
			joinPlatformPath("linux", base, "chromium", "DevToolsActivePort"),
			joinPlatformPath("linux", base, "BraveSoftware", "Brave-Browser", "DevToolsActivePort"),
		}
	case "windows":
		if opts.LocalAppData == "" {
			return nil
		}
		base := opts.LocalAppData
		return []string{
			joinPlatformPath("windows", base, "Google", "Chrome", "User Data", "DevToolsActivePort"),
			joinPlatformPath("windows", base, "Google", "Chrome SxS", "User Data", "DevToolsActivePort"),
			joinPlatformPath("windows", base, "Chromium", "User Data", "DevToolsActivePort"),
			joinPlatformPath("windows", base, "BraveSoftware", "Brave-Browser", "User Data", "DevToolsActivePort"),
		}
	default:
		return nil
	}
}

func joinPlatformPath(goos string, elem ...string) string {
	if goos == "windows" {
		parts := make([]string, 0, len(elem))
		for i, e := range elem {
			if e == "" {
				continue
			}
			if i == 0 {
				parts = append(parts, strings.TrimRight(e, `\/`))
			} else {
				parts = append(parts, strings.Trim(e, `\/`))
			}
		}
		return strings.Join(parts, `\`)
	}
	return filepath.Join(elem...)
}
