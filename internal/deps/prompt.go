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
// (or any local coding assistant) so it confirms setup preferences via interactive checkboxes,
// checks and installs dependencies, enables Chrome remote debugging, starts tail-agent-browser,
// and hands off the generated Control Prompt for the connecting AI.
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
	installChromiumCmd := installCmd + " --with-chromium"

	launchParts := []string{"tail-agent-browser"}
	isolatedParts := []string{"tail-agent-browser"}
	if opts.LocalOnly {
		launchParts = append(launchParts, "--local-only")
		isolatedParts = append(isolatedParts, "--local-only")
	}
	isolatedParts = append(isolatedParts, "--isolated")
	if opts.Persistent {
		launchParts = append(launchParts, "--persistent")
		isolatedParts = append(isolatedParts, "--persistent")
	}
	if !opts.LocalOnly && tailcatKey != "" {
		launchParts = append(launchParts, "--tailcat-key", tailcatKey)
		isolatedParts = append(isolatedParts, "--tailcat-key", tailcatKey)
	}
	if len(cleanDomains) > 0 {
		quotedDomains := fmt.Sprintf("%q", strings.Join(cleanDomains, ","))
		launchParts = append(launchParts, "--allow-domains", quotedDomains)
		isolatedParts = append(isolatedParts, "--allow-domains", quotedDomains)
	}
	launchCmd := strings.Join(launchParts, " ")
	isolatedLaunchCmd := strings.Join(isolatedParts, " ")

	var b strings.Builder
	b.WriteString("Help me set up and start tail-agent-browser on this host machine step by step.\n")
	b.WriteString("Guide me through one step at a time, inspect each command's output before proceeding, and avoid closing my existing Chrome tabs or profile.\n\n")

	step := 1

	fmt.Fprintf(&b, "%d. Confirm my setup preferences first:\n", step)
	b.WriteString("   Before running any commands, ask me to confirm or change these preferences using your interactive question/checkbox UI if available (otherwise present a simple checkbox list):\n")
	b.WriteString("   - Connection mode (pick one):\n")
	fmt.Fprintf(&b, "     - %s Remote via tailcat (for Cloud Claude or any remote AI agent — no login or account required)\n", checkbox(!opts.LocalOnly))
	fmt.Fprintf(&b, "     - %s Local only (`--local-only` — same machine, no tailcat needed)\n", checkbox(opts.LocalOnly))
	b.WriteString("   - Browser mode (pick one):\n")
	b.WriteString("     - [x] Attach to open Chrome (`--attach` — reuse logged-in tabs in a dedicated pinned tab)\n")
	b.WriteString("     - [ ] Isolated browser (`--isolated` — fresh temporary managed Chromium browser)\n")
	b.WriteString("   - Session lifetime (pick one):\n")
	fmt.Fprintf(&b, "     - %s One-off ephemeral session (closes when the task finishes)\n", checkbox(!opts.Persistent))
	fmt.Fprintf(&b, "     - %s Persistent 24/7 session (`--persistent` — stays open across recurring/scheduled runs)\n", checkbox(opts.Persistent))
	b.WriteString("   - Safety guardrails (select any):\n")
	if len(cleanDomains) > 0 {
		fmt.Fprintf(&b, "     - [x] Domain allowlist (`--allow-domains %q`)\n", strings.Join(cleanDomains, ","))
	} else {
		b.WriteString("     - [ ] Domain allowlist (`--allow-domains`, e.g. `\"web.whatsapp.com\"`)\n")
	}
	b.WriteString("     - [ ] Terminal confirmation before destructive actions (`--confirm-actions destructive`)\n")
	b.WriteString("   Adjust the flags in the steps below if I change any selection.\n\n")
	step++

	fmt.Fprintf(&b, "%d. Check dependencies and Chrome attach status:\n", step)
	fmt.Fprintf(&b, "   Ask me to run:\n   `%s`\n", doctorCmd)
	b.WriteString("   Review which required binaries are installed and whether `chrome-attach` reports `[ok]`.\n\n")
	step++

	fmt.Fprintf(&b, "%d. Install any missing dependencies:\n", step)
	fmt.Fprintf(&b, "   If required dependencies are missing, have me run:\n   `%s`\n", installCmd)
	b.WriteString("   (Add `--dry-run` first if I want to preview the commands, or `--with-chromium` only if I choose `--isolated` mode.)\n\n")
	step++

	fmt.Fprintf(&b, "%d. Enable Chrome remote debugging without losing my open tabs (Attach mode):\n", step)
	b.WriteString("   If I chose Attach mode and `chrome-attach` is not `[ok]`, guide me through one of these options:\n")
	b.WriteString("   - Recommended (Chrome 136+, keeps current profile and open tabs): open `chrome://inspect/#remote-debugging` in Chrome and enable remote debugging.\n")
	b.WriteString("   - Alternative (older Chrome or explicit CDP port): launch Chrome with `--remote-debugging-port=9222` (if Chrome is already running, pass a separate `--user-data-dir` so my existing tabs stay open).\n")
	fmt.Fprintf(&b, "   - Fallback (no attach needed): run `%s` and launch with `%s` for a fresh managed Chromium browser.\n", installChromiumCmd, isolatedLaunchCmd)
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

	fmt.Fprintf(&b, "%d. Launch tail-agent-browser and hand off the Control Prompt:\n", step)
	fmt.Fprintf(&b, "   Have me run:\n   `%s`\n", launchCmd)
	b.WriteString("   Once started:\n")
	b.WriteString("   - Verify `GET /health` and `GET /state` respond cleanly using the printed Bearer token and endpoint.\n")
	if opts.LocalOnly {
		b.WriteString("   - Copy the exact Control Prompt printed by `tail-agent-browser`, show it clearly to me, and tell me explicitly to paste THAT prompt into the connecting AI (local agent on this machine — no tailcat tunnel needed in `--local-only` mode — or Cloud Claude / remote agent if switched to remote mode) that will control the browser.\n")
	} else {
		b.WriteString("   - Copy the exact Control Prompt printed by `tail-agent-browser`, show it clearly to me, and tell me explicitly to paste THAT prompt into the connecting AI (e.g. Cloud Claude or remote agent) that will control the browser.\n")
	}
	b.WriteString("   - Remind me that pressing Ctrl+C detaches cleanly and shuts down the bridge without closing my Chrome browser.\n")

	return b.String()
}

func checkbox(checked bool) string {
	if checked {
		return "[x]"
	}
	return "[ ]"
}
