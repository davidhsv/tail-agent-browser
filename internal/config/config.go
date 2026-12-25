package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const (
	// EnvToken is the environment variable used to supply a stable Bearer token.
	EnvToken = "TAIL_AGENT_BROWSER_TOKEN"
	// MinTokenLength is the minimum accepted length for a configured Bearer token.
	MinTokenLength = 32
)

// Mode controls how tail-agent-browser connects to a browser instance.
type Mode string

const (
	ModeAttach   Mode = "attach"
	ModeIsolated Mode = "isolated"
)

// ConfirmMode controls which actions require interactive user confirmation.
type ConfirmMode string

const (
	ConfirmOff         ConfirmMode = "off"
	ConfirmDestructive ConfirmMode = "destructive"
	ConfirmAll         ConfirmMode = "all"
)

// Config holds the parsed and validated CLI configuration.
type Config struct {
	Mode            Mode
	CDP             string
	Headed          bool
	PinTab          bool
	LocalOnly       bool
	Port            int
	AllowDomains    []string
	ConfirmActions  ConfirmMode
	ConfirmPatterns []string
	NoColor         bool
	PromptOnly      bool
	Session         string
	Persistent      bool
	TailcatKey      string
	Token           string
}

// ParseFlags parses CLI arguments and environment variables into a validated Config.
func ParseFlags(args []string) (Config, error) {
	return ParseFlagsWithEnv(args, os.Getenv)
}

// ParseFlagsWithEnv parses CLI arguments and reads environment variables via getenv into a validated Config.
func ParseFlagsWithEnv(args []string, getenv func(string) string) (Config, error) {
	fs := flag.NewFlagSet("tail-agent-browser", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		attachFlag     bool
		isolatedFlag   bool
		cdp            string
		headed         bool
		noPinTab       bool
		localOnly      bool
		port           int
		allowDomains   string
		confirmActions string
		confirmPattern string
		noColor        bool
		promptOnly     bool
		session        string
		persistent     bool
		tailcatKey     string
	)

	fs.BoolVar(&attachFlag, "attach", true, "Attach to an existing Chrome browser (default)")
	fs.BoolVar(&isolatedFlag, "isolated", false, "Launch an isolated headless browser instance")
	fs.StringVar(&cdp, "cdp", "", "Explicit Chrome DevTools Protocol port or URL (attach mode only)")
	fs.BoolVar(&headed, "headed", false, "Show browser window in isolated mode")
	fs.BoolVar(&noPinTab, "no-pin-tab", false, "Do not pin browser actions to a dedicated tab")
	fs.BoolVar(&localOnly, "local-only", false, "Bind only to localhost without starting a Tailscale tunnel")
	fs.IntVar(&port, "port", 0, "Local HTTP listen port (0 selects an ephemeral port)")
	fs.StringVar(&allowDomains, "allow-domains", "", "Comma-separated list of allowed domains or wildcard patterns")
	fs.StringVar(&confirmActions, "confirm-actions", string(ConfirmOff), "Interactive confirmation mode: off, destructive, or all")
	fs.StringVar(&confirmPattern, "confirm-pattern", "", "Comma-separated regex patterns requiring confirmation")
	fs.BoolVar(&noColor, "no-color", false, "Disable ANSI color output")
	fs.BoolVar(&promptOnly, "prompt-only", false, "Print only the ready-to-paste AI agent control prompt on startup instead of the full banner")
	fs.StringVar(&session, "session", "", "Explicit agent-browser session ID (auto-generated if empty)")
	fs.BoolVar(&persistent, "persistent", false, "Keep session and bridge open across multiple agent runs (ignore POST /detach shutdown, auto-reconnect tunnel)")
	fs.StringVar(&tailcatKey, "tailcat-key", "", "Persistent tailcat key name or file path (empty uses ephemeral --key=new)")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	if visited["attach"] && visited["isolated"] {
		return Config{}, errors.New("--attach and --isolated are mutually exclusive")
	}

	mode := ModeAttach
	if isolatedFlag || (visited["attach"] && !attachFlag) {
		mode = ModeIsolated
	}

	var parsedDomains []string
	if visited["allow-domains"] {
		domains, err := parseDomainList(allowDomains)
		if err != nil {
			return Config{}, err
		}
		parsedDomains = domains
	}

	var parsedPatterns []string
	if visited["confirm-pattern"] {
		patterns, err := parsePatternList(confirmPattern)
		if err != nil {
			return Config{}, err
		}
		parsedPatterns = patterns
	}

	sessionID := strings.TrimSpace(session)
	if sessionID == "" {
		generated, err := GenerateSessionID()
		if err != nil {
			return Config{}, fmt.Errorf("generate session id: %w", err)
		}
		sessionID = generated
	}

	var token string
	if getenv != nil {
		token = strings.TrimSpace(getenv(EnvToken))
	}

	cfg := Config{
		Mode:            mode,
		CDP:             strings.TrimSpace(cdp),
		Headed:          headed,
		PinTab:          !noPinTab,
		LocalOnly:       localOnly,
		Port:            port,
		AllowDomains:    parsedDomains,
		ConfirmActions:  ConfirmMode(strings.ToLower(strings.TrimSpace(confirmActions))),
		ConfirmPatterns: parsedPatterns,
		NoColor:         noColor,
		PromptOnly:      promptOnly,
		Session:         sessionID,
		Persistent:      persistent,
		TailcatKey:      strings.TrimSpace(tailcatKey),
		Token:           token,
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// Validate checks that all Config fields and combinations are valid.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeAttach, ModeIsolated:
	default:
		return fmt.Errorf("invalid mode %q: must be %q or %q", c.Mode, ModeAttach, ModeIsolated)
	}

	if c.CDP != "" && c.Mode == ModeIsolated {
		return errors.New("--cdp cannot be used with --isolated")
	}

	if c.TailcatKey != "" && c.LocalOnly {
		return errors.New("--tailcat-key cannot be used with --local-only")
	}

	if c.Token != "" {
		if strings.ContainsAny(c.Token, " \t\r\n") {
			return fmt.Errorf("%s must not contain whitespace", EnvToken)
		}
		if len(c.Token) < MinTokenLength {
			return fmt.Errorf("%s must be at least %d characters (tip: generate with 'openssl rand -hex 32')", EnvToken, MinTokenLength)
		}
	}

	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("invalid --port %d: must be between 0 and 65535", c.Port)
	}

	switch c.ConfirmActions {
	case ConfirmOff, ConfirmDestructive, ConfirmAll:
	default:
		return fmt.Errorf("invalid --confirm-actions %q: must be %q, %q, or %q", c.ConfirmActions, ConfirmOff, ConfirmDestructive, ConfirmAll)
	}

	for _, domain := range c.AllowDomains {
		if err := validateDomainPattern(domain); err != nil {
			return err
		}
	}

	for _, pattern := range c.ConfirmPatterns {
		if strings.TrimSpace(pattern) == "" {
			return errors.New("invalid --confirm-pattern: pattern cannot be empty")
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("invalid --confirm-pattern %q: %w", pattern, err)
		}
	}

	if strings.TrimSpace(c.Session) == "" {
		return errors.New("session ID cannot be empty")
	}

	return nil
}

// Warnings returns non-fatal configuration warnings that callers may display to the user.
func (c Config) Warnings() []string {
	var warnings []string
	if c.Headed && c.Mode == ModeAttach {
		warnings = append(warnings, "--headed has no effect in attach mode (use --isolated to launch a headed browser)")
	}
	if c.Persistent && c.Token == "" {
		warnings = append(warnings, fmt.Sprintf("--persistent is using an ephemeral random token that will change on restart (set %s for a stable token)", EnvToken))
	}
	if c.Persistent && !c.LocalOnly && c.TailcatKey == "" {
		warnings = append(warnings, "--persistent is using an ephemeral tailcat address that will change on restart (pass --tailcat-key for a stable address)")
	}
	if c.Persistent && c.ConfirmActions != ConfirmOff {
		warnings = append(warnings, "--persistent with --confirm-actions requires an interactive terminal and will deny actions if running unattended")
	}
	return warnings
}

// GenerateSessionID creates a unique session identifier of the form tail-agent-browser-<8hex>.
func GenerateSessionID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "tail-agent-browser-" + hex.EncodeToString(b[:]), nil
}

func parseDomainList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("--allow-domains requires at least one non-empty domain pattern")
	}
	parts := strings.Split(raw, ",")
	domains := make([]string, 0, len(parts))
	for _, part := range parts {
		normalized := strings.ToLower(strings.TrimSpace(part))
		if err := validateDomainPattern(normalized); err != nil {
			return nil, err
		}
		domains = append(domains, normalized)
	}
	return domains, nil
}

func validateDomainPattern(domain string) error {
	if domain == "" {
		return errors.New("invalid --allow-domains: empty domain pattern")
	}
	if strings.ContainsAny(domain, " \t\r\n") {
		return fmt.Errorf("invalid --allow-domains pattern %q: must not contain whitespace", domain)
	}
	if strings.Contains(domain, "://") || strings.Contains(domain, "/") {
		return fmt.Errorf("invalid --allow-domains pattern %q: specify hostnames only without scheme or path", domain)
	}
	if domain != strings.ToLower(domain) {
		return fmt.Errorf("invalid --allow-domains pattern %q: must be lowercase", domain)
	}
	return nil
}

func parsePatternList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("--confirm-pattern requires at least one non-empty regex pattern")
	}
	parts := strings.Split(raw, ",")
	patterns := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			return nil, errors.New("invalid --confirm-pattern: empty regex pattern")
		}
		patterns = append(patterns, trimmed)
	}
	return patterns, nil
}
