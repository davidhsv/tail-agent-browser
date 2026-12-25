package supervise

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

var _ Logger = (*TerminalLogger)(nil)

// TerminalLogger renders human-readable supervision banners and live action logs.
type TerminalLogger struct {
	mu       sync.Mutex
	w        io.Writer
	useColor bool
	now      func() time.Time
}

// NewTerminalLogger creates a TerminalLogger writing to w.
// Color is disabled when noColor is true or when the NO_COLOR environment variable is non-empty.
func NewTerminalLogger(w io.Writer, noColor bool) *TerminalLogger {
	useColor := !noColor && os.Getenv("NO_COLOR") == ""
	return NewTerminalLoggerWithColor(w, useColor)
}

// NewTerminalLoggerWithColor creates a TerminalLogger with explicit color control,
// useful for deterministic testing independent of the NO_COLOR environment variable.
func NewTerminalLoggerWithColor(w io.Writer, useColor bool) *TerminalLogger {
	if w == nil {
		w = io.Discard
	}
	return &TerminalLogger{
		w:        w,
		useColor: useColor,
		now:      time.Now,
	}
}

// PrintBanner renders the startup summary and remote-agent paste command.
func (l *TerminalLogger) PrintBanner(info BannerInfo) {
	mode := strings.TrimSpace(info.Mode)
	if mode == "" {
		mode = "unknown"
	}

	allowDomains := "any (http/https only)"
	if len(info.AllowDomains) > 0 {
		allowDomains = strings.Join(info.AllowDomains, ", ")
	}

	confirmMode := strings.TrimSpace(info.ConfirmMode)
	if confirmMode == "" {
		confirmMode = "none"
	}

	curlPrefix := strings.TrimSpace(info.CurlPrefix)
	if curlPrefix == "" {
		curlPrefix = "curl -s"
	}

	guideURL := strings.TrimRight(strings.TrimSpace(info.BaseURL), "/") + "/guide"
	primaryCmd := fmt.Sprintf(`%s -H "Authorization: Bearer %s" %s`, curlPrefix, info.Token, guideURL)

	var b strings.Builder
	divider := strings.Repeat("=", 60)

	b.WriteString(l.style(ansiDim, divider))
	b.WriteByte('\n')
	b.WriteString(l.style(ansiBold+ansiCyan, "tail-agent-browser"))
	b.WriteByte('\n')
	b.WriteString(l.style(ansiDim, divider))
	b.WriteByte('\n')

	sessionMode := "ephemeral"
	if info.Persistent {
		sessionMode = "persistent (stays open across agent runs; POST /detach is a no-op)"
	}

	fmt.Fprintf(&b, "  %s %s\n", l.style(ansiDim, "Mode:         "), mode)
	fmt.Fprintf(&b, "  %s %s\n", l.style(ansiDim, "Session:      "), sessionMode)
	fmt.Fprintf(&b, "  %s %s\n", l.style(ansiDim, "Local:        "), info.LocalAddr)
	if tailcatKey := strings.TrimSpace(info.TailcatKey); tailcatKey != "" {
		fmt.Fprintf(&b, "  %s %s\n", l.style(ansiDim, "Tunnel:       "), fmt.Sprintf("tailcat (persistent key: %s)", tailcatKey))
	}
	if info.StableToken {
		fmt.Fprintf(&b, "  %s %s\n", l.style(ansiDim, "Auth:         "), "Bearer token from TAIL_AGENT_BROWSER_TOKEN")
	}
	fmt.Fprintf(&b, "  %s %s\n", l.style(ansiDim, "Allow domains:"), allowDomains)
	fmt.Fprintf(&b, "  %s %s\n", l.style(ansiDim, "Confirm mode: "), confirmMode)
	b.WriteByte('\n')

	b.WriteString(l.style(ansiBold, "Paste this command into your remote AI agent:"))
	b.WriteByte('\n')
	b.WriteString("  ")
	b.WriteString(l.style(ansiBold+ansiGreen, primaryCmd))
	b.WriteByte('\n')

	if fallback := strings.TrimSpace(info.FallbackCurlPrefix); fallback != "" {
		fallbackCmd := fmt.Sprintf(`%s -H "Authorization: Bearer %s" %s`, fallback, info.Token, guideURL)
		b.WriteByte('\n')
		b.WriteString(l.style(ansiDim, "If tailcat is not installed on the remote agent:"))
		b.WriteByte('\n')
		b.WriteString("  ")
		b.WriteString(fallbackCmd)
		b.WriteByte('\n')
	}

	b.WriteByte('\n')
	b.WriteString(l.style(ansiYellow, "Press Ctrl+C at any time to detach and shut down."))
	b.WriteByte('\n')
	b.WriteString(l.style(ansiDim, divider))
	b.WriteByte('\n')

	l.writeString(b.String())
}

// LogAction writes a single-line real-time supervision log entry for an HTTP action.
func (l *TerminalLogger) LogAction(ev Event) {
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = l.now()
	}

	method := strings.ToUpper(sanitizeSingleLine(ev.Method))
	path := sanitizeSingleLine(ev.Path)
	detail := sanitizeSingleLine(ev.Detail)
	errText := sanitizeSingleLine(ev.Err)

	latencyMS := ev.Latency.Round(time.Millisecond).Milliseconds()
	statusStr := fmt.Sprintf("%d", ev.Status)

	var b strings.Builder
	b.WriteString(l.style(ansiDim, ts.Format("15:04:05")))
	b.WriteString("  ")
	b.WriteString(l.style(ansiBold, fmt.Sprintf("%-4s", method)))
	b.WriteByte(' ')
	b.WriteString(path)

	if detail != "" {
		b.WriteString("  ")
		b.WriteString(detail)
	}

	b.WriteString("  ")
	b.WriteString(l.styleStatus(ev.Status, statusStr))
	b.WriteString("  ")
	b.WriteString(l.style(ansiDim, fmt.Sprintf("%dms", latencyMS)))

	if errText != "" {
		b.WriteString("  ")
		b.WriteString(l.style(ansiRed, "err="+errText))
	}

	b.WriteByte('\n')
	l.writeString(b.String())
}

// LogInfo writes a timestamped informational message.
func (l *TerminalLogger) LogInfo(msg string) {
	ts := l.now().Format("15:04:05")
	line := fmt.Sprintf("%s  %s  %s\n",
		l.style(ansiDim, ts),
		l.style(ansiCyan, "INFO"),
		sanitizeSingleLine(msg),
	)
	l.writeString(line)
}

// LogWarn writes a timestamped warning message.
func (l *TerminalLogger) LogWarn(msg string) {
	ts := l.now().Format("15:04:05")
	line := fmt.Sprintf("%s  %s  %s\n",
		l.style(ansiDim, ts),
		l.style(ansiYellow, "WARN"),
		sanitizeSingleLine(msg),
	)
	l.writeString(line)
}

func (l *TerminalLogger) writeString(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = io.WriteString(l.w, s)
}

func (l *TerminalLogger) style(code, text string) string {
	if !l.useColor || text == "" {
		return text
	}
	return code + text + ansiReset
}

func (l *TerminalLogger) styleStatus(status int, text string) string {
	switch {
	case status >= 200 && status < 300:
		return l.style(ansiGreen, text)
	case status >= 300 && status < 400:
		return l.style(ansiCyan, text)
	case status >= 400 && status < 500:
		return l.style(ansiYellow, text)
	case status >= 500:
		return l.style(ansiRed, text)
	default:
		return text
	}
}

func sanitizeSingleLine(s string) string {
	if s == "" {
		return ""
	}
	replacer := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")
	return strings.TrimSpace(replacer.Replace(s))
}
