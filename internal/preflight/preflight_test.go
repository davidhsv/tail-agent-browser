package preflight

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
)

type stubExecutor struct {
	paths map[string]string
}

func (s *stubExecutor) LookPath(file string) (string, error) {
	if p, ok := s.paths[file]; ok {
		return p, nil
	}
	return "", errors.New("executable file not found in $PATH")
}

func (s *stubExecutor) Run(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
	return execx.CmdResult{}, errors.New("unexpected Run in preflight")
}

func (s *stubExecutor) Start(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
	return nil, errors.New("unexpected Start in preflight")
}

func allDepsExecutor() *stubExecutor {
	return &stubExecutor{
		paths: map[string]string{
			"agent-browser": "/usr/local/bin/agent-browser",
			"tailcat":       "/usr/local/bin/tailcat",
		},
	}
}

func TestCheckMissingAgentBrowser(t *testing.T) {
	exec := &stubExecutor{paths: map[string]string{"tailcat": "/usr/local/bin/tailcat"}}
	cfg := config.Config{Mode: config.ModeIsolated, Session: "s1"}

	err := Check(context.Background(), exec, cfg, Options{})
	if err == nil {
		t.Fatal("expected error when agent-browser is missing")
	}
	for _, hint := range []string{"agent-browser", "npm install -g agent-browser", "brew install agent-browser"} {
		if !strings.Contains(err.Error(), hint) {
			t.Fatalf("error missing %q: %v", hint, err)
		}
	}
}

func TestCheckMissingTailcatUnlessLocalOnly(t *testing.T) {
	exec := &stubExecutor{paths: map[string]string{"agent-browser": "/usr/local/bin/agent-browser"}}

	err := Check(context.Background(), exec, config.Config{
		Mode:      config.ModeIsolated,
		LocalOnly: false,
		Session:   "s1",
	}, Options{})
	if err == nil {
		t.Fatal("expected error when tailcat is missing and LocalOnly is false")
	}
	for _, hint := range []string{"tailcat", "brew install tailcat", "go install github.com/tailscale/tailcat/cmd/tailcat@latest"} {
		if !strings.Contains(err.Error(), hint) {
			t.Fatalf("error missing %q: %v", hint, err)
		}
	}

	if err := Check(context.Background(), exec, config.Config{
		Mode:      config.ModeIsolated,
		LocalOnly: true,
		Session:   "s1",
	}, Options{}); err != nil {
		t.Fatalf("expected no error with LocalOnly=true, got %v", err)
	}
}

func TestCheckExplicitCDPAddressParsingAndDial(t *testing.T) {
	cases := []struct {
		name     string
		cdp      string
		wantAddr string
		wantErr  bool
	}{
		{name: "bare_port", cdp: "9222", wantAddr: "127.0.0.1:9222"},
		{name: "http_url", cdp: "http://127.0.0.1:9333", wantAddr: "127.0.0.1:9333"},
		{name: "http_default_port", cdp: "http://localhost", wantAddr: "localhost:80"},
		{name: "ws_url", cdp: "ws://127.0.0.1:9222/devtools/browser/abc", wantAddr: "127.0.0.1:9222"},
		{name: "wss_default_port", cdp: "wss://chrome.internal/devtools/browser", wantAddr: "chrome.internal:443"},
		{name: "host_port", cdp: "127.0.0.1:9229", wantAddr: "127.0.0.1:9229"},
		{name: "invalid_port", cdp: "99999", wantErr: true},
		{name: "invalid_scheme", cdp: "ftp://127.0.0.1:9222", wantErr: true},
		{name: "invalid_string", cdp: "not-a-valid-cdp", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dialedNetwork, dialedAddr string
			opts := Options{
				GOOS: "darwin",
				DialFunc: func(ctx context.Context, network, addr string) error {
					dialedNetwork = network
					dialedAddr = addr
					return nil
				},
			}

			err := Check(context.Background(), allDepsExecutor(), config.Config{
				Mode:    config.ModeAttach,
				CDP:     tc.cdp,
				Session: "s1",
			}, opts)

			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for cdp=%q", tc.cdp)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for cdp=%q: %v", tc.cdp, err)
			}
			if dialedNetwork != "tcp" || dialedAddr != tc.wantAddr {
				t.Fatalf("dialed (%q, %q), want (\"tcp\", %q)", dialedNetwork, dialedAddr, tc.wantAddr)
			}
		})
	}
}

func TestCheckExplicitCDPUnreachable(t *testing.T) {
	opts := Options{
		GOOS: "darwin",
		DialFunc: func(ctx context.Context, network, addr string) error {
			return errors.New("connection refused")
		},
	}
	err := Check(context.Background(), allDepsExecutor(), config.Config{
		Mode:    config.ModeAttach,
		CDP:     "9222",
		Session: "s1",
	}, opts)
	if err == nil {
		t.Fatal("expected error when CDP port is unreachable")
	}
	if !strings.Contains(err.Error(), "127.0.0.1:9222") || !strings.Contains(err.Error(), "--isolated") {
		t.Fatalf("expected actionable CDP error, got %v", err)
	}
}

func TestCheckAutoConnectDevToolsActivePortByPlatform(t *testing.T) {
	cases := []struct {
		name      string
		opts      Options
		matchPath string
	}{
		{
			name: "darwin_chrome",
			opts: Options{
				GOOS:    "darwin",
				HomeDir: "/Users/alice",
			},
			matchPath: "/Users/alice/Library/Application Support/Google/Chrome/DevToolsActivePort",
		},
		{
			name: "darwin_brave",
			opts: Options{
				GOOS:    "darwin",
				HomeDir: "/Users/alice",
			},
			matchPath: "/Users/alice/Library/Application Support/BraveSoftware/Brave-Browser/DevToolsActivePort",
		},
		{
			name: "linux_chromium",
			opts: Options{
				GOOS:    "linux",
				HomeDir: "/home/bob",
			},
			matchPath: "/home/bob/.config/chromium/DevToolsActivePort",
		},
		{
			name: "windows_chrome",
			opts: Options{
				GOOS:         "windows",
				LocalAppData: `C:\Users\carol\AppData\Local`,
			},
			matchPath: `C:\Users\carol\AppData\Local\Google\Chrome\User Data\DevToolsActivePort`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dialCalled := false
			opts := tc.opts
			opts.StatFunc = func(path string) (os.FileInfo, error) {
				if path == tc.matchPath {
					return nil, nil
				}
				return nil, os.ErrNotExist
			}
			opts.DialFunc = func(ctx context.Context, network, addr string) error {
				dialCalled = true
				return errors.New("should not dial when DevToolsActivePort exists")
			}

			err := Check(context.Background(), allDepsExecutor(), config.Config{
				Mode:    config.ModeAttach,
				Session: "s1",
			}, opts)
			if err != nil {
				t.Fatalf("Check failed: %v", err)
			}
			if dialCalled {
				t.Fatal("expected Check to succeed via DevToolsActivePort without dialing")
			}
		})
	}
}

func TestCheckAutoConnectTCPFallbackPorts(t *testing.T) {
	var dialed []string
	opts := Options{
		GOOS:    "darwin",
		HomeDir: "/Users/alice",
		StatFunc: func(path string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		},
		DialFunc: func(ctx context.Context, network, addr string) error {
			dialed = append(dialed, addr)
			if addr == "127.0.0.1:9229" {
				return nil
			}
			return errors.New("connection refused")
		},
	}

	err := Check(context.Background(), allDepsExecutor(), config.Config{
		Mode:    config.ModeAttach,
		Session: "s1",
	}, opts)
	if err != nil {
		t.Fatalf("expected fallback to 9229 to succeed, got %v", err)
	}
	if len(dialed) != 2 || dialed[0] != "127.0.0.1:9222" || dialed[1] != "127.0.0.1:9229" {
		t.Fatalf("unexpected dial sequence: %v", dialed)
	}
}

func TestCheckAutoConnectFailureMessage(t *testing.T) {
	opts := Options{
		GOOS:    "linux",
		HomeDir: "/home/alice",
		StatFunc: func(path string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		},
		DialFunc: func(ctx context.Context, network, addr string) error {
			return errors.New("connection refused")
		},
	}

	err := Check(context.Background(), allDepsExecutor(), config.Config{
		Mode:    config.ModeAttach,
		Session: "s1",
	}, opts)
	if err == nil {
		t.Fatal("expected error when no DevToolsActivePort or open port exists")
	}
	for _, hint := range []string{"chrome://inspect/#remote-debugging", "--remote-debugging-port=9222", "--isolated"} {
		if !strings.Contains(err.Error(), hint) {
			t.Fatalf("error missing %q: %v", hint, err)
		}
	}
}
