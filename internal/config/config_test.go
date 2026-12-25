package config

import (
	"errors"
	"flag"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestParseFlagsDefaults(t *testing.T) {
	cfg, err := ParseFlags(nil)
	if err != nil {
		t.Fatalf("ParseFlags(nil) returned unexpected error: %v", err)
	}

	if cfg.Mode != ModeAttach {
		t.Errorf("Mode = %q, want %q", cfg.Mode, ModeAttach)
	}
	if cfg.CDP != "" {
		t.Errorf("CDP = %q, want empty", cfg.CDP)
	}
	if cfg.Headed {
		t.Errorf("Headed = true, want false")
	}
	if !cfg.PinTab {
		t.Errorf("PinTab = false, want true")
	}
	if cfg.LocalOnly {
		t.Errorf("LocalOnly = true, want false")
	}
	if cfg.Port != 0 {
		t.Errorf("Port = %d, want 0", cfg.Port)
	}
	if len(cfg.AllowDomains) != 0 {
		t.Errorf("AllowDomains = %v, want empty", cfg.AllowDomains)
	}
	if cfg.ConfirmActions != ConfirmOff {
		t.Errorf("ConfirmActions = %q, want %q", cfg.ConfirmActions, ConfirmOff)
	}
	if len(cfg.ConfirmPatterns) != 0 {
		t.Errorf("ConfirmPatterns = %v, want empty", cfg.ConfirmPatterns)
	}
	if cfg.NoColor {
		t.Errorf("NoColor = true, want false")
	}
	if !regexp.MustCompile(`^tail-agent-browser-[0-9a-f]{8}$`).MatchString(cfg.Session) {
		t.Errorf("Session = %q, want format tail-agent-browser-<8hex>", cfg.Session)
	}
	if warnings := cfg.Warnings(); len(warnings) != 0 {
		t.Errorf("Warnings() = %v, want empty", warnings)
	}
}

func TestParseFlagsAllOptions(t *testing.T) {
	args := []string{
		"--isolated",
		"--headed",
		"--no-pin-tab",
		"--local-only",
		"--port", "8420",
		"--allow-domains", " GitHub.COM , *.Example.org,api.test.io ",
		"--confirm-actions", "DESTRUCTIVE",
		"--confirm-pattern", `delete|remove, ^submit\b`,
		"--no-color",
		"--session", "custom-session-1",
	}

	cfg, err := ParseFlags(args)
	if err != nil {
		t.Fatalf("ParseFlags returned unexpected error: %v", err)
	}

	if cfg.Mode != ModeIsolated {
		t.Errorf("Mode = %q, want %q", cfg.Mode, ModeIsolated)
	}
	if !cfg.Headed {
		t.Errorf("Headed = false, want true")
	}
	if cfg.PinTab {
		t.Errorf("PinTab = true, want false")
	}
	if !cfg.LocalOnly {
		t.Errorf("LocalOnly = false, want true")
	}
	if cfg.Port != 8420 {
		t.Errorf("Port = %d, want 8420", cfg.Port)
	}
	wantDomains := []string{"github.com", "*.example.org", "api.test.io"}
	if !reflect.DeepEqual(cfg.AllowDomains, wantDomains) {
		t.Errorf("AllowDomains = %v, want %v", cfg.AllowDomains, wantDomains)
	}
	if cfg.ConfirmActions != ConfirmDestructive {
		t.Errorf("ConfirmActions = %q, want %q", cfg.ConfirmActions, ConfirmDestructive)
	}
	wantPatterns := []string{"delete|remove", `^submit\b`}
	if !reflect.DeepEqual(cfg.ConfirmPatterns, wantPatterns) {
		t.Errorf("ConfirmPatterns = %v, want %v", cfg.ConfirmPatterns, wantPatterns)
	}
	if !cfg.NoColor {
		t.Errorf("NoColor = false, want true")
	}
	if cfg.Session != "custom-session-1" {
		t.Errorf("Session = %q, want %q", cfg.Session, "custom-session-1")
	}
	if warnings := cfg.Warnings(); len(warnings) != 0 {
		t.Errorf("Warnings() = %v, want empty for --isolated --headed", warnings)
	}
}

func TestParseFlagsAttachAndCDP(t *testing.T) {
	cfg, err := ParseFlags([]string{"--attach", "--cdp", "http://127.0.0.1:9222"})
	if err != nil {
		t.Fatalf("ParseFlags returned unexpected error: %v", err)
	}
	if cfg.Mode != ModeAttach {
		t.Errorf("Mode = %q, want %q", cfg.Mode, ModeAttach)
	}
	if cfg.CDP != "http://127.0.0.1:9222" {
		t.Errorf("CDP = %q, want %q", cfg.CDP, "http://127.0.0.1:9222")
	}
}

func TestParseFlagsHeadedInAttachModeWarns(t *testing.T) {
	cfg, err := ParseFlags([]string{"--headed"})
	if err != nil {
		t.Fatalf("ParseFlags returned unexpected error: %v", err)
	}
	if cfg.Mode != ModeAttach {
		t.Errorf("Mode = %q, want %q", cfg.Mode, ModeAttach)
	}
	warnings := cfg.Warnings()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "--headed") {
		t.Errorf("Warnings() = %v, want single warning mentioning --headed", warnings)
	}
}

func TestParseFlagsConfirmAll(t *testing.T) {
	cfg, err := ParseFlags([]string{"--confirm-actions", "all"})
	if err != nil {
		t.Fatalf("ParseFlags returned unexpected error: %v", err)
	}
	if cfg.ConfirmActions != ConfirmAll {
		t.Errorf("ConfirmActions = %q, want %q", cfg.ConfirmActions, ConfirmAll)
	}
}

func TestParseFlagsUniqueSessions(t *testing.T) {
	cfg1, err := ParseFlags(nil)
	if err != nil {
		t.Fatalf("first ParseFlags failed: %v", err)
	}
	cfg2, err := ParseFlags(nil)
	if err != nil {
		t.Fatalf("second ParseFlags failed: %v", err)
	}
	if cfg1.Session == cfg2.Session {
		t.Errorf("expected unique session IDs, got identical %q", cfg1.Session)
	}
}

func TestParseFlagsErrors(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "attach and isolated mutually exclusive",
			args:    []string{"--attach", "--isolated"},
			wantErr: "mutually exclusive",
		},
		{
			name:    "cdp with isolated",
			args:    []string{"--isolated", "--cdp", "9222"},
			wantErr: "--cdp cannot be used with --isolated",
		},
		{
			name:    "negative port",
			args:    []string{"--port", "-1"},
			wantErr: "invalid --port",
		},
		{
			name:    "port above max",
			args:    []string{"--port", "65536"},
			wantErr: "invalid --port",
		},
		{
			name:    "invalid confirm-actions",
			args:    []string{"--confirm-actions", "sometimes"},
			wantErr: "invalid --confirm-actions",
		},
		{
			name:    "invalid confirm-pattern regex",
			args:    []string{"--confirm-pattern", "[unclosed"},
			wantErr: "invalid --confirm-pattern",
		},
		{
			name:    "empty confirm-pattern",
			args:    []string{"--confirm-pattern", ""},
			wantErr: "--confirm-pattern requires",
		},
		{
			name:    "empty segment in confirm-pattern",
			args:    []string{"--confirm-pattern", "delete, ,purchase"},
			wantErr: "empty regex pattern",
		},
		{
			name:    "empty allow-domains",
			args:    []string{"--allow-domains", "  "},
			wantErr: "--allow-domains requires",
		},
		{
			name:    "empty segment in allow-domains",
			args:    []string{"--allow-domains", "example.com,,github.com"},
			wantErr: "empty domain pattern",
		},
		{
			name:    "scheme in allow-domains",
			args:    []string{"--allow-domains", "https://example.com"},
			wantErr: "without scheme or path",
		},
		{
			name:    "path in allow-domains",
			args:    []string{"--allow-domains", "example.com/admin"},
			wantErr: "without scheme or path",
		},
		{
			name:    "whitespace inside domain pattern",
			args:    []string{"--allow-domains", "example .com"},
			wantErr: "must not contain whitespace",
		},
		{
			name:    "unexpected positional argument",
			args:    []string{"extra"},
			wantErr: "unexpected arguments",
		},
		{
			name:    "unknown flag",
			args:    []string{"--does-not-exist"},
			wantErr: "flag provided but not defined",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseFlags(tc.args)
			if err == nil {
				t.Fatalf("ParseFlags(%v) succeeded, want error containing %q", tc.args, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ParseFlags(%v) error = %q, want substring %q", tc.args, err.Error(), tc.wantErr)
			}
		})
	}
}

func TestParseFlagsHelp(t *testing.T) {
	_, err := ParseFlags([]string{"--help"})
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("ParseFlags(--help) error = %v, want flag.ErrHelp", err)
	}
}

func TestConfigValidateDirect(t *testing.T) {
	valid := Config{
		Mode:           ModeAttach,
		Port:           65535,
		ConfirmActions: ConfirmOff,
		AllowDomains:   []string{"example.com", "*.github.com"},
		Session:        "tail-agent-browser-1234abcd",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid.Validate() returned unexpected error: %v", err)
	}

	invalidCases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:    "invalid mode",
			mutate:  func(c *Config) { c.Mode = "bogus" },
			wantErr: "invalid mode",
		},
		{
			name:    "non-lowercase domain",
			mutate:  func(c *Config) { c.AllowDomains = []string{"Example.com"} },
			wantErr: "must be lowercase",
		},
		{
			name:    "empty confirm pattern",
			mutate:  func(c *Config) { c.ConfirmPatterns = []string{""} },
			wantErr: "pattern cannot be empty",
		},
		{
			name:    "empty session",
			mutate:  func(c *Config) { c.Session = "" },
			wantErr: "session ID cannot be empty",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate() succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Validate() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
