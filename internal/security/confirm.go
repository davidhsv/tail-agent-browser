package security

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/davidhsv/tail-agent-browser/internal/config"
)

// ErrNonInteractiveConfirm is returned when interactive confirmation is required
// but stdin is not attached to a terminal.
var ErrNonInteractiveConfirm = errors.New("confirmation required but stdin is not an interactive terminal")

var (
	destructiveRegex  = regexp.MustCompile(`(?i)\b(?:delete|remove|destroy|submit|pay|purchase|checkout|transfer|send|confirm|logout|sign[\s-]?out|revoke|reset|drop)\b`)
	dialogAcceptRegex = regexp.MustCompile(`(?i)\baccept\b`)
)

// ActionContext describes a browser action being evaluated for interactive confirmation.
type ActionContext struct {
	Endpoint   string
	Summary    string
	CurrentURL string
	TargetURL  string
	Key        string
	Ref        string
	Label      string
	IsNewHost  bool
}

// Confirmer decides whether a browser action is permitted to execute.
type Confirmer interface {
	Confirm(ctx context.Context, act ActionContext) (bool, error)
}

type readLineResult struct {
	line string
	err  error
}

// PromptConfirmer prompts a local human operator on an interactive terminal before
// allowing actions that match the configured confirmation policy.
type PromptConfirmer struct {
	mode     config.ConfirmMode
	patterns []*regexp.Regexp
	reader   *bufio.Reader
	out      io.Writer
	isTTY    bool

	mu          sync.Mutex
	pendingRead chan readLineResult
}

// NewPromptConfirmer creates a PromptConfirmer for the given confirmation mode,
// optional extra regex patterns, terminal I/O streams, and TTY indicator.
func NewPromptConfirmer(mode config.ConfirmMode, patterns []string, in io.Reader, out io.Writer, isTTY bool) (*PromptConfirmer, error) {
	switch mode {
	case config.ConfirmOff, config.ConfirmDestructive, config.ConfirmAll:
	default:
		return nil, fmt.Errorf("invalid confirm mode %q", mode)
	}

	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, raw := range patterns {
		if strings.TrimSpace(raw) == "" {
			return nil, errors.New("confirm pattern cannot be empty")
		}
		re, err := regexp.Compile(raw)
		if err != nil {
			return nil, fmt.Errorf("compile confirm pattern %q: %w", raw, err)
		}
		compiled = append(compiled, re)
	}

	var reader *bufio.Reader
	if in != nil {
		reader = bufio.NewReader(in)
	}

	return &PromptConfirmer{
		mode:     mode,
		patterns: compiled,
		reader:   reader,
		out:      out,
		isTTY:    isTTY,
	}, nil
}

// NeedsConfirmation reports whether act requires interactive human approval
// under the configured mode and patterns.
func (c *PromptConfirmer) NeedsConfirmation(act ActionContext) bool {
	if c == nil {
		return false
	}

	switch c.mode {
	case config.ConfirmOff:
		return false
	case config.ConfirmAll:
		return isMutatingEndpoint(act.Endpoint)
	case config.ConfirmDestructive:
		if act.Endpoint == "/open" && act.IsNewHost {
			return true
		}
		if act.Endpoint == "/press" && isEnterKey(act.Key) {
			return true
		}
		if act.Endpoint == "/dialog" && (dialogAcceptRegex.MatchString(act.Summary) || dialogAcceptRegex.MatchString(act.Label)) {
			return true
		}
		for _, candidate := range []string{act.Summary, act.Label, act.TargetURL} {
			if candidate == "" {
				continue
			}
			if destructiveRegex.MatchString(candidate) {
				return true
			}
			for _, re := range c.patterns {
				if re.MatchString(candidate) {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

// Confirm prompts the local user when NeedsConfirmation(act) is true.
// Only "y" or "yes" (case-insensitive, trimmed) approves the action.
func (c *PromptConfirmer) Confirm(ctx context.Context, act ActionContext) (bool, error) {
	if !c.NeedsConfirmation(act) {
		return true, nil
	}
	if !c.isTTY {
		return false, ErrNonInteractiveConfirm
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return false, err
	}

	// Discard any completed line left over from a previously cancelled prompt so
	// stale input cannot accidentally approve a subsequent action.
	if c.pendingRead != nil {
		select {
		case <-c.pendingRead:
			c.pendingRead = nil
		default:
		}
	}

	if c.out != nil {
		if _, err := fmt.Fprintf(c.out, "\n[confirm] %s — allow? [y/N]: ", act.Summary); err != nil {
			return false, fmt.Errorf("write confirmation prompt: %w", err)
		}
	}

	if c.reader == nil {
		return false, nil
	}

	if c.pendingRead == nil {
		ch := make(chan readLineResult, 1)
		c.pendingRead = ch
		go func(r *bufio.Reader) {
			line, err := r.ReadString('\n')
			ch <- readLineResult{line: line, err: err}
		}(c.reader)
	}

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case res := <-c.pendingRead:
		c.pendingRead = nil
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			return false, fmt.Errorf("read confirmation response: %w", res.err)
		}
		answer := strings.ToLower(strings.TrimSpace(res.line))
		return answer == "y" || answer == "yes", nil
	}
}

func isMutatingEndpoint(endpoint string) bool {
	switch endpoint {
	case "/open", "/click", "/fill", "/press", "/select", "/dialog":
		return true
	default:
		return false
	}
}

func isEnterKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return false
	}
	for _, part := range strings.Split(trimmed, "+") {
		p := strings.TrimSpace(part)
		if strings.EqualFold(p, "enter") || strings.EqualFold(p, "return") {
			return true
		}
	}
	return false
}
