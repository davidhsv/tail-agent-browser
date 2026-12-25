package deps

import (
	"fmt"
	"strings"
)

// AttachPromptOptions configures the guided setup prompt rendered for Claude or another AI assistant.
type AttachPromptOptions struct {
	LocalOnly    bool
	Persistent   bool
	TailcatKey   string
	AllowDomains []string
}

// RenderAttachPrompt returns a crisp, self-contained English prompt ready to paste into Claude
// (or any local coding assistant) so it guides the user step-by-step through checking dependencies,
// enabling Chrome remote debugging, and starting tail-agent-browser.
func RenderAttachPrompt(opts AttachPromptOptions) string {
	var cleanDomains []string
	for _, d := range opts.AllowDomains {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			cleanDomains = append(cleanDomains, trimmed)
		}
	}

	tailcatKey := strings.TrimSpace(opts.TailcatKey)
	if opts.Persistent && !opts.LocalOnly && tailcatKey == "" {
		tailcatKey = "my-browser"
	}

	doctorCmd := "tail-agent-browser doctor"
	installCmd := "tail-agent-browser install"
	if opts.LocalOnly {
		doctorCmd += " --local-only"
		installCmd += " --local-only"
	}

	launchParts := []string{"tail-agent-browser"}
	if opts.LocalOnly {
		launchParts = append(launchParts, "--local-only")
	}
	if opts.Persistent {
		launchParts = append(launchParts, "--persistent")
	}
	if !opts.LocalOnly && tailcatKey != "" {
		launchParts = append(launchParts, "--tailcat-key", tailcatKey)
	}
	if len(cleanDomains) > 0 {
		launchParts = append(launchParts, "--allow-domains", fmt.Sprintf("%q", strings.Join(cleanDomains, ",")))
	}
	launchCmd := strings.Join(launchParts, " ")

	var b strings.Builder
	b.WriteString("Help me set up and attach my local Chrome browser to tail-agent-browser step by step.\n")
	b.WriteString("Guide me through one step at a time, inspect the command output before proceeding, and avoid closing my existing Chrome tabs or profile.\n\n")

	step := 1

	fmt.Fprintf(&b, "%d. Check dependencies and Chrome attach status:\n", step)
	fmt.Fprintf(&b, "   Ask me to run:\n   `%s`\n", doctorCmd)
	b.WriteString("   Review which required binaries are installed and whether `chrome-attach` reports `[ok]`.\n\n")
	step++

	fmt.Fprintf(&b, "%d. Install any missing dependencies:\n", step)
	fmt.Fprintf(&b, "   If required dependencies are missing, have me run:\n   `%s`\n", installCmd)
	b.WriteString("   (Add `--dry-run` first if I want to preview the commands, or `--with-chromium` only if I plan to use `--isolated` mode.)\n\n")
	step++

	fmt.Fprintf(&b, "%d. Enable Chrome remote debugging without losing my open tabs:\n", step)
	b.WriteString("   If `chrome-attach` is not `[ok]`, guide me through one of these options:\n")
	b.WriteString("   - Recommended (Chrome 136+, keeps current profile and open tabs): open `chrome://inspect/#remote-debugging` in Chrome and enable remote debugging.\n")
	b.WriteString("   - Alternative (older Chrome or explicit CDP port): launch Chrome with `--remote-debugging-port=9222` (if Chrome is already running, pass a separate `--user-data-dir` so my existing tabs stay open).\n")
	b.WriteString("   - Fallback (no attach needed): run `tail-agent-browser install --with-chromium` and switch to `--isolated` for a fresh managed Chromium browser.\n")
	fmt.Fprintf(&b, "   Then re-run `%s` to confirm `chrome-attach` is `[ok]`.\n\n", doctorCmd)
	step++

	if opts.Persistent {
		fmt.Fprintf(&b, "%d. Configure persistent session credentials:\n", step)
		if !opts.LocalOnly {
			fmt.Fprintf(&b, "   - Create a persistent tailcat key once (with a pinned DERP region for a stable address):\n     `tailcat genkey --key=%s --fixed-region`\n", tailcatKey)
		}
		b.WriteString("   - Export a stable Bearer token (>= 32 chars, environment variable only):\n")
		b.WriteString("     `export TAIL_AGENT_BROWSER_TOKEN=\"$(openssl rand -hex 32)\"`\n")
		b.WriteString("   (Remind me to keep this token secret and reuse it across restarts.)\n\n")
		step++
	} else if !opts.LocalOnly && tailcatKey != "" {
		fmt.Fprintf(&b, "%d. Ensure the persistent tailcat key exists:\n", step)
		fmt.Fprintf(&b, "   If key `%s` has not been created yet, have me run:\n   `tailcat genkey --key=%s --fixed-region`\n\n", tailcatKey, tailcatKey)
		step++
	}

	fmt.Fprintf(&b, "%d. Launch tail-agent-browser and verify it is working:\n", step)
	fmt.Fprintf(&b, "   Have me run:\n   `%s`\n", launchCmd)
	b.WriteString("   Once started:\n")
	b.WriteString("   - Verify `GET /health` and `GET /state` respond cleanly using the printed Bearer token and endpoint.\n")
	if opts.LocalOnly {
		b.WriteString("   - Use the printed copy-paste prompt directly in this local session (no tailcat tunnel needed in `--local-only` mode).\n")
	} else {
		b.WriteString("   - Have me share the printed ready-to-paste remote control prompt with the AI agent that will control the browser.\n")
	}
	b.WriteString("   - Remind me that pressing Ctrl+C detaches cleanly and shuts down the bridge without closing my Chrome browser.\n")

	return b.String()
}
