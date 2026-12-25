package config

import (
	"errors"
	"flag"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func emptyEnv(string) string { return "" }

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func TestParseFlagsDefaults(t *testing.T) {
	t.Setenv(EnvToken, "")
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
	if cfg.PromptOnly {
		t.Errorf("PromptOnly = true, want false")
	}
	if cfg.Persistent {
		t.Errorf("Persistent = true, want false")
	}
	if cfg.TailcatKey != "" {
		t.Errorf("TailcatKey = %q, want empty", cfg.TailcatKey)
	}
	if cfg.Token != "" {
		t.Errorf("Token = %q, want empty", cfg.Token)
	}
	if !regexp.MustCompile(`^tail-agent-browser-[0-9a-f]{8}$`).MatchString(cfg.Session) {
		t.Errorf("Session = %q, want format tail-agent-browser-<8hex>", cfg.Session)
	}
	if warnings := cfg.Warnings(); len(warnings) != 0 {
		t.Errorf("Warnings() = %v, want empty", warnings)
	}
}

func TestParseFlagsAllOptions(t *testing.T) {
	t.Setenv(EnvToken, "")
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
		"--prompt-only",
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
	if !cfg.PromptOnly {
		t.Errorf("PromptOnly = false, want true")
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

func TestParseFlagsPromptOnly(t *testing.T) {
	cfg, err := ParseFlagsWithEnv([]string{"--prompt-only"}, emptyEnv)
	if err != nil {
		t.Fatalf("ParseFlagsWithEnv(--prompt-only) returned unexpected error: %v", err)
	}
	if !cfg.PromptOnly {
		t.Errorf("PromptOnly = false, want true")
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
		{
			name:    "token is not a CLI flag",
			args:    []string{"--token", strings.Repeat("a", MinTokenLength)},
			wantErr: "flag provided but not defined",
		},
		{
			name:    "tailcat-key with local-only",
			args:    []string{"--local-only", "--tailcat-key", "default"},
			wantErr: "--tailcat-key cannot be used with --local-only",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseFlagsWithEnv(tc.args, emptyEnv)
			if err == nil {
				t.Fatalf("ParseFlagsWithEnv(%v) succeeded, want error containing %q", tc.args, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ParseFlagsWithEnv(%v) error = %q, want substring %q", tc.args, err.Error(), tc.wantErr)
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
		{
			name:    "tailcat-key with local-only",
			mutate:  func(c *Config) { c.LocalOnly = true; c.TailcatKey = "default" },
			wantErr: "--tailcat-key cannot be used with --local-only",
		},
		{
			name:    "token too short",
			mutate:  func(c *Config) { c.Token = strings.Repeat("a", MinTokenLength-1) },
			wantErr: "TAIL_AGENT_BROWSER_TOKEN must be at least 32 characters",
		},
		{
			name:    "token with whitespace",
			mutate:  func(c *Config) { c.Token = strings.Repeat("a", 16) + " " + strings.Repeat("b", 16) },
			wantErr: "must not contain whitespace",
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

func TestParseFlagsWithEnvPersistentAndToken(t *testing.T) {
	validToken := strings.Repeat("a1", MinTokenLength/2)

	t.Run("persistent with tailcat-key and env token", func(t *testing.T) {
		cfg, err := ParseFlagsWithEnv(
			[]string{"--persistent", "--tailcat-key", "  my-key  "},
			mapEnv(map[string]string{EnvToken: "  " + validToken + "\n"}),
		)
		if err != nil {
			t.Fatalf("ParseFlagsWithEnv returned unexpected error: %v", err)
		}
		if !cfg.Persistent {
			t.Errorf("Persistent = false, want true")
		}
		if cfg.TailcatKey != "my-key" {
			t.Errorf("TailcatKey = %q, want %q", cfg.TailcatKey, "my-key")
		}
		if cfg.Token != validToken {
			t.Errorf("Token = %q, want %q", cfg.Token, validToken)
		}
		if warnings := cfg.Warnings(); len(warnings) != 0 {
			t.Errorf("Warnings() = %v, want empty", warnings)
		}
	})

	t.Run("ParseFlags reads os env token", func(t *testing.T) {
		t.Setenv(EnvToken, validToken)
		cfg, err := ParseFlags([]string{"--persistent", "--tailcat-key", "/tmp/k.private.json"})
		if err != nil {
			t.Fatalf("ParseFlags returned unexpected error: %v", err)
		}
		if cfg.Token != validToken {
			t.Errorf("Token = %q, want %q", cfg.Token, validToken)
		}
		if cfg.TailcatKey != "/tmp/k.private.json" {
			t.Errorf("TailcatKey = %q, want %q", cfg.TailcatKey, "/tmp/k.private.json")
		}
	})

	t.Run("nil getenv is safe", func(t *testing.T) {
		cfg, err := ParseFlagsWithEnv(nil, nil)
		if err != nil {
			t.Fatalf("ParseFlagsWithEnv(nil, nil) returned unexpected error: %v", err)
		}
		if cfg.Token != "" {
			t.Errorf("Token = %q, want empty", cfg.Token)
		}
	})

	t.Run("short env token fails validation", func(t *testing.T) {
		_, err := ParseFlagsWithEnv(nil, mapEnv(map[string]string{EnvToken: "too-short"}))
		if err == nil {
			t.Fatal("expected error for short token, got nil")
		}
		if !strings.Contains(err.Error(), "TAIL_AGENT_BROWSER_TOKEN must be at least 32 characters") {
			t.Errorf("error = %q, want length error", err.Error())
		}
		if !strings.Contains(err.Error(), "openssl rand -hex 32") {
			t.Errorf("error = %q, want generation tip", err.Error())
		}
	})

	t.Run("exact min length token succeeds", func(t *testing.T) {
		tok := strings.Repeat("x", MinTokenLength)
		cfg, err := ParseFlagsWithEnv(nil, mapEnv(map[string]string{EnvToken: tok}))
		if err != nil {
			t.Fatalf("ParseFlagsWithEnv failed for 32-char token: %v", err)
		}
		if cfg.Token != tok {
			t.Errorf("Token = %q, want %q", cfg.Token, tok)
		}
	})
}

func TestConfigPersistentWarnings(t *testing.T) {
	validToken := strings.Repeat("b", MinTokenLength)

	tests := []struct {
		name        string
		args        []string
		env         map[string]string
		wantSubstrs []string
	}{
		{
			name: "persistent without token or tailcat-key warns on both",
			args: []string{"--persistent"},
			wantSubstrs: []string{
				EnvToken,
				"--tailcat-key",
			},
		},
		{
			name: "persistent local-only without token warns only on token",
			args: []string{"--persistent", "--local-only"},
			wantSubstrs: []string{
				EnvToken,
			},
		},
		{
			name: "persistent local-only with token has no warnings",
			args: []string{"--persistent", "--local-only"},
			env:  map[string]string{EnvToken: validToken},
		},
		{
			name: "persistent with confirm-actions warns about interactive terminal",
			args: []string{"--persistent", "--tailcat-key", "default", "--confirm-actions", "destructive"},
			env:  map[string]string{EnvToken: validToken},
			wantSubstrs: []string{
				"--confirm-actions",
			},
		},
		{
			name: "persistent with confirm-actions all and headed in attach emits all warnings",
			args: []string{"--persistent", "--headed", "--confirm-actions", "all"},
			wantSubstrs: []string{
				"--headed",
				EnvToken,
				"--tailcat-key",
				"--confirm-actions",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseFlagsWithEnv(tc.args, mapEnv(tc.env))
			if err != nil {
				t.Fatalf("ParseFlagsWithEnv(%v) failed: %v", tc.args, err)
			}
			warnings := cfg.Warnings()
			if len(warnings) != len(tc.wantSubstrs) {
				t.Fatalf("Warnings() count = %d (%v), want %d (%v)", len(warnings), warnings, len(tc.wantSubstrs), tc.wantSubstrs)
			}
			for i, substr := range tc.wantSubstrs {
				if !strings.Contains(warnings[i], substr) {
					t.Errorf("Warnings()[%d] = %q, want substring %q", i, warnings[i], substr)
				}
			}
		})
	}
}
