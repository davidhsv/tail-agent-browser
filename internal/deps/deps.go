package deps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/davidhsv/tail-agent-browser/internal/config"
	"github.com/davidhsv/tail-agent-browser/internal/execx"
	"github.com/davidhsv/tail-agent-browser/internal/preflight"
)

// Verified official install & update commands (checked against upstream repos and homebrew-core):
//
// 1. vercel-labs/agent-browser:
//    - Homebrew (homebrew-core Formula/a/agent-browser.rb):
//      install: brew install agent-browser
//      update:  brew upgrade agent-browser
//    - npm (global):
//      install: npm install -g agent-browser
//      update:  npm install -g agent-browser@latest
//    - Managed Chromium (Chrome for Testing, needed for --isolated):
//      agent-browser install
//    - Version check:
//      agent-browser --version
//
// 2. tailscale/tailcat:
//    - Homebrew (homebrew-core Formula/t/tailcat.rb):
//      install: brew install tailcat
//      update:  brew upgrade tailcat
//    - Go toolchain:
//      install/update: go install github.com/tailscale/tailcat/cmd/tailcat@latest
//    - Version check:
//      tailcat version
//
// 3. tail-agent-browser (self):
//    - Go toolchain:
//      install/update: go install github.com/davidhsv/tail-agent-browser/cmd/tail-agent-browser@latest

const (
	// SelfModule is the Go module target used to install or update tail-agent-browser itself.
	SelfModule = "github.com/davidhsv/tail-agent-browser/cmd/tail-agent-browser@latest"

	tailcatModule = "github.com/tailscale/tailcat/cmd/tailcat@latest"
)

// DependencyStatus describes the local availability and version of a single CLI dependency.
type DependencyStatus struct {
	Name        string
	Installed   bool
	Path        string
	Version     string
	Required    bool
	InstallHint string
}

// DoctorReport summarizes local CLI dependencies and Chrome attach readiness.
type DoctorReport struct {
	Dependencies       []DependencyStatus
	ChromeAttachReady  bool
	ChromeAttachDetail string
	LocalOnly          bool
}

// OK reports whether all required dependencies are installed.
// Chrome attach readiness is reported separately because --isolated mode does not require it.
func (r DoctorReport) OK() bool {
	for _, dep := range r.Dependencies {
		if dep.Required && !dep.Installed {
			return false
		}
	}
	return true
}

// ActionStep represents a single planned or executed install/update action.
type ActionStep struct {
	Name    string
	Command string
	Args    []string
	Skipped bool
	Reason  string
}

// Options configures doctor, install, and update operations.
type Options struct {
	LocalOnly     bool
	WithChromium  bool
	NoSelf        bool
	DryRun        bool
	CDP           string
	GOOS          string
	PreflightOpts preflight.Options
}

// Manager inspects, installs, and updates tail-agent-browser dependencies.
type Manager struct {
	exec execx.Executor
	out  io.Writer
}

// NewManager constructs a Manager using exec (defaults to OSExecutor) and out (defaults to io.Discard).
func NewManager(exec execx.Executor, out io.Writer) *Manager {
	if exec == nil {
		exec = execx.NewOSExecutor()
	}
	if out == nil {
		out = io.Discard
	}
	return &Manager{
		exec: exec,
		out:  out,
	}
}

// Doctor inspects all required and optional dependencies plus Chrome attach readiness in a single pass.
func (m *Manager) Doctor(ctx context.Context, opts Options) DoctorReport {
	if ctx == nil {
		ctx = context.Background()
	}

	report := DoctorReport{
		LocalOnly: opts.LocalOnly,
		Dependencies: []DependencyStatus{
			m.probeDependency(ctx, "agent-browser", []string{"--version"}, true, "brew install agent-browser (or npm install -g agent-browser)"),
			m.probeDependency(ctx, "tailcat", []string{"version"}, !opts.LocalOnly, "brew install tailcat (or go install "+tailcatModule+")"),
			m.probeDependency(ctx, "go", []string{"version"}, false, "https://go.dev/dl/ (optional; used to update tail-agent-browser and install tailcat)"),
			m.probeDependency(ctx, "brew", []string{"--version"}, false, "https://brew.sh/ (optional package manager)"),
			m.probeDependency(ctx, "npm", []string{"--version"}, false, "https://nodejs.org/ (optional package manager for agent-browser)"),
		},
	}

	pfOpts := opts.PreflightOpts
	if pfOpts.GOOS == "" && opts.GOOS != "" {
		pfOpts.GOOS = opts.GOOS
	}

	chromeCfg := config.Config{
		Mode:      config.ModeAttach,
		CDP:       strings.TrimSpace(opts.CDP),
		LocalOnly: true, // check Chrome independently of tailcat/agent-browser binary presence
	}

	if err := preflight.Check(ctx, stubLookupExecutor{}, chromeCfg, pfOpts); err != nil {
		report.ChromeAttachReady = false
		report.ChromeAttachDetail = err.Error()
	} else {
		report.ChromeAttachReady = true
		if chromeCfg.CDP != "" {
			report.ChromeAttachDetail = fmt.Sprintf("reachable at %s", chromeCfg.CDP)
		} else {
			report.ChromeAttachDetail = "attachable Chrome remote debugging session detected"
		}
	}

	return report
}

// FormatDoctor renders a DoctorReport as an aligned plain-text status table with actionable next steps.
func (m *Manager) FormatDoctor(r DoctorReport) string {
	var b strings.Builder
	b.WriteString("tail-agent-browser doctor\n")
	if r.LocalOnly {
		b.WriteString("Mode: local-only (tailcat optional)\n")
	} else {
		b.WriteString("Mode: remote tunnel (agent-browser + tailcat required)\n")
	}
	b.WriteString("\n")

	for _, dep := range r.Dependencies {
		tag := "[optional]"
		detail := "not installed"
		if dep.Installed {
			tag = "[ok]"
			switch {
			case dep.Version != "" && dep.Path != "":
				detail = fmt.Sprintf("%s (%s)", dep.Version, dep.Path)
			case dep.Version != "":
				detail = dep.Version
			case dep.Path != "":
				detail = dep.Path
			default:
				detail = "installed"
			}
		} else if dep.Required {
			tag = "[missing]"
			if dep.InstallHint != "" {
				detail = "not found — " + dep.InstallHint
			}
		} else if dep.InstallHint != "" {
			detail = "not installed — " + dep.InstallHint
		}
		fmt.Fprintf(&b, "%-10s %-15s %s\n", tag, dep.Name, detail)
	}

	chromeTag := "[missing]"
	chromeDetail := r.ChromeAttachDetail
	if r.ChromeAttachReady {
		chromeTag = "[ok]"
		if chromeDetail == "" {
			chromeDetail = "ready for --attach"
		}
	} else {
		if chromeDetail == "" {
			chromeDetail = "no attachable Chrome remote debugging session detected"
		}
		chromeDetail += " (needed for --attach; not required for --isolated)"
	}
	fmt.Fprintf(&b, "%-10s %-15s %s\n", chromeTag, "chrome-attach", chromeDetail)

	b.WriteString("\n")
	switch {
	case !r.OK():
		b.WriteString("Status: missing required dependencies.\n")
	case !r.ChromeAttachReady:
		b.WriteString("Status: required CLI dependencies are installed, but Chrome remote debugging is not active.\n")
	default:
		b.WriteString("Status: all required dependencies and Chrome attach are ready.\n")
	}

	b.WriteString("\nNext steps:\n")
	if !r.OK() {
		if r.LocalOnly {
			b.WriteString("  - Install missing dependencies: tail-agent-browser install --local-only\n")
		} else {
			b.WriteString("  - Install missing dependencies: tail-agent-browser install\n")
		}
	}
	if !r.ChromeAttachReady {
		b.WriteString("  - Enable Chrome remote debugging: open chrome://inspect/#remote-debugging in Chrome 136+,\n")
		b.WriteString("    or launch Chrome with --remote-debugging-port=9222\n")
		b.WriteString("  - Or use isolated mode: tail-agent-browser install --with-chromium && tail-agent-browser --isolated\n")
	}
	if r.OK() && r.ChromeAttachReady {
		if r.LocalOnly {
			b.WriteString("  - Start local bridge: tail-agent-browser --local-only\n")
		} else {
			b.WriteString("  - Start bridge: tail-agent-browser\n")
		}
	}
	b.WriteString("  - Guided setup prompt for Claude: tail-agent-browser attach-prompt\n")

	return b.String()
}

// PlanInstall determines the install steps required for missing dependencies without executing them.
func (m *Manager) PlanInstall(opts Options) ([]ActionStep, error) {
	goos := effectiveGOOS(opts.GOOS)
	hasBrew := m.hasCommand("brew")
	hasNpm := m.hasCommand("npm")
	hasGo := m.hasCommand("go")

	var (
		steps []ActionStep
		errs  []string
	)

	// 1. agent-browser
	if abPath, err := m.exec.LookPath("agent-browser"); err == nil {
		steps = append(steps, ActionStep{
			Name:    "agent-browser",
			Skipped: true,
			Reason:  fmt.Sprintf("already installed at %s", abPath),
		})
	} else {
		step, err := chooseAgentBrowserInstall(goos, hasBrew, hasNpm)
		if err != nil {
			errs = append(errs, err.Error())
		} else {
			steps = append(steps, step)
		}
	}

	// 2. Managed Chromium for --isolated (optional)
	if opts.WithChromium {
		steps = append(steps, ActionStep{
			Name:    "chromium",
			Command: "agent-browser",
			Args:    []string{"install"},
		})
	}

	// 3. tailcat (unless --local-only)
	if opts.LocalOnly {
		steps = append(steps, ActionStep{
			Name:    "tailcat",
			Skipped: true,
			Reason:  "skipped in --local-only mode",
		})
	} else if tcPath, err := m.exec.LookPath("tailcat"); err == nil {
		steps = append(steps, ActionStep{
			Name:    "tailcat",
			Skipped: true,
			Reason:  fmt.Sprintf("already installed at %s", tcPath),
		})
	} else {
		step, err := chooseTailcatInstall(goos, hasBrew, hasGo)
		if err != nil {
			errs = append(errs, err.Error())
		} else {
			steps = append(steps, step)
		}
	}

	if len(errs) > 0 {
		return steps, errors.New(strings.Join(errs, "; "))
	}
	return steps, nil
}

// Install plans and executes (or prints if opts.DryRun) dependency installation steps.
func (m *Manager) Install(ctx context.Context, opts Options) ([]ActionStep, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	steps, err := m.PlanInstall(opts)
	if err != nil {
		return steps, err
	}
	if err := m.executeSteps(ctx, steps, opts.DryRun); err != nil {
		return steps, err
	}
	return steps, nil
}

// PlanUpdate determines the update steps for installed dependencies and tail-agent-browser itself.
func (m *Manager) PlanUpdate(opts Options) ([]ActionStep, error) {
	hasBrew := m.hasCommand("brew")
	hasNpm := m.hasCommand("npm")
	hasGo := m.hasCommand("go")

	var (
		steps []ActionStep
		errs  []string
	)

	// 1. agent-browser
	abPath, abErr := m.exec.LookPath("agent-browser")
	if abErr != nil {
		steps = append(steps, ActionStep{
			Name:    "agent-browser",
			Skipped: true,
			Reason:  "not installed (run 'tail-agent-browser install' first)",
		})
	} else {
		step, err := chooseAgentBrowserUpdate(abPath, hasBrew, hasNpm)
		if err != nil {
			errs = append(errs, err.Error())
		} else {
			steps = append(steps, step)
		}
	}

	// Optional Chromium update when requested and agent-browser is installed.
	if opts.WithChromium {
		if abErr != nil {
			steps = append(steps, ActionStep{
				Name:    "chromium",
				Skipped: true,
				Reason:  "agent-browser not installed",
			})
		} else {
			steps = append(steps, ActionStep{
				Name:    "chromium",
				Command: "agent-browser",
				Args:    []string{"install"},
			})
		}
	}

	// 2. tailcat
	if opts.LocalOnly {
		steps = append(steps, ActionStep{
			Name:    "tailcat",
			Skipped: true,
			Reason:  "skipped in --local-only mode",
		})
	} else if tcPath, err := m.exec.LookPath("tailcat"); err != nil {
		steps = append(steps, ActionStep{
			Name:    "tailcat",
			Skipped: true,
			Reason:  "not installed (run 'tail-agent-browser install' first)",
		})
	} else {
		step, err := chooseTailcatUpdate(tcPath, hasBrew, hasGo)
		if err != nil {
			errs = append(errs, err.Error())
		} else {
			steps = append(steps, step)
		}
	}

	// 3. tail-agent-browser (self)
	switch {
	case opts.NoSelf:
		steps = append(steps, ActionStep{
			Name:    "tail-agent-browser",
			Skipped: true,
			Reason:  "skipped (--no-self)",
		})
	case !hasGo:
		steps = append(steps, ActionStep{
			Name:    "tail-agent-browser",
			Skipped: true,
			Reason:  "go not found in PATH; install Go or download a release binary to update tail-agent-browser",
		})
	default:
		steps = append(steps, ActionStep{
			Name:    "tail-agent-browser",
			Command: "go",
			Args:    []string{"install", SelfModule},
		})
	}

	if len(errs) > 0 {
		return steps, errors.New(strings.Join(errs, "; "))
	}
	return steps, nil
}

// Update plans and executes (or prints if opts.DryRun) dependency and self-update steps.
func (m *Manager) Update(ctx context.Context, opts Options) ([]ActionStep, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	steps, err := m.PlanUpdate(opts)
	if err != nil {
		return steps, err
	}
	if err := m.executeSteps(ctx, steps, opts.DryRun); err != nil {
		return steps, err
	}
	return steps, nil
}

func (m *Manager) probeDependency(ctx context.Context, name string, versionArgs []string, required bool, installHint string) DependencyStatus {
	status := DependencyStatus{
		Name:        name,
		Required:    required,
		InstallHint: installHint,
	}

	binPath, err := m.exec.LookPath(name)
	if err != nil {
		return status
	}

	status.Installed = true
	status.Path = binPath

	res, err := m.exec.Run(ctx, name, versionArgs, nil)
	if err == nil {
		status.Version = firstNonEmptyLine(res.Stdout, res.Stderr)
	}
	return status
}

func (m *Manager) hasCommand(name string) bool {
	_, err := m.exec.LookPath(name)
	return err == nil
}

func (m *Manager) executeSteps(ctx context.Context, steps []ActionStep, dryRun bool) error {
	for _, step := range steps {
		if step.Skipped {
			fmt.Fprintf(m.out, "[skip] %s: %s\n", step.Name, step.Reason)
			continue
		}
		cmdLine := formatCommand(step.Command, step.Args)
		if dryRun {
			fmt.Fprintf(m.out, "[dry-run] %s: %s\n", step.Name, cmdLine)
			continue
		}

		fmt.Fprintf(m.out, "[run] %s: %s\n", step.Name, cmdLine)
		res, err := m.exec.Run(ctx, step.Command, step.Args, nil)
		if err != nil {
			detail := formatFailureOutput(res)
			if detail != "" {
				return fmt.Errorf("failed to run %s (%s): %w\n%s", step.Name, cmdLine, err, detail)
			}
			return fmt.Errorf("failed to run %s (%s): %w", step.Name, cmdLine, err)
		}
		if line := firstNonEmptyLine(res.Stdout, nil); line != "" {
			fmt.Fprintf(m.out, "[ok] %s: %s\n", step.Name, line)
		} else {
			fmt.Fprintf(m.out, "[ok] %s\n", step.Name)
		}
	}
	return nil
}

func chooseAgentBrowserInstall(goos string, hasBrew, hasNpm bool) (ActionStep, error) {
	if goos == "darwin" {
		if hasBrew {
			return ActionStep{Name: "agent-browser", Command: "brew", Args: []string{"install", "agent-browser"}}, nil
		}
		if hasNpm {
			return ActionStep{Name: "agent-browser", Command: "npm", Args: []string{"install", "-g", "agent-browser"}}, nil
		}
	} else {
		if hasNpm {
			return ActionStep{Name: "agent-browser", Command: "npm", Args: []string{"install", "-g", "agent-browser"}}, nil
		}
		if hasBrew {
			return ActionStep{Name: "agent-browser", Command: "brew", Args: []string{"install", "agent-browser"}}, nil
		}
	}
	return ActionStep{}, errors.New("cannot install agent-browser: neither brew nor npm was found in PATH (install Homebrew or Node.js/npm, then run 'brew install agent-browser' or 'npm install -g agent-browser')")
}

func chooseTailcatInstall(goos string, hasBrew, hasGo bool) (ActionStep, error) {
	if goos == "darwin" {
		if hasBrew {
			return ActionStep{Name: "tailcat", Command: "brew", Args: []string{"install", "tailcat"}}, nil
		}
		if hasGo {
			return ActionStep{Name: "tailcat", Command: "go", Args: []string{"install", tailcatModule}}, nil
		}
	} else {
		if hasGo {
			return ActionStep{Name: "tailcat", Command: "go", Args: []string{"install", tailcatModule}}, nil
		}
		if hasBrew {
			return ActionStep{Name: "tailcat", Command: "brew", Args: []string{"install", "tailcat"}}, nil
		}
	}
	return ActionStep{}, fmt.Errorf("cannot install tailcat: neither brew nor go was found in PATH (install via 'brew install tailcat' or 'go install %s', or run with --local-only)", tailcatModule)
}

func chooseAgentBrowserUpdate(binPath string, hasBrew, hasNpm bool) (ActionStep, error) {
	if isHomebrewPath(binPath) {
		if hasBrew {
			return ActionStep{Name: "agent-browser", Command: "brew", Args: []string{"upgrade", "agent-browser"}}, nil
		}
		if hasNpm {
			return ActionStep{Name: "agent-browser", Command: "npm", Args: []string{"install", "-g", "agent-browser@latest"}}, nil
		}
	} else {
		if hasNpm {
			return ActionStep{Name: "agent-browser", Command: "npm", Args: []string{"install", "-g", "agent-browser@latest"}}, nil
		}
		if hasBrew {
			return ActionStep{Name: "agent-browser", Command: "brew", Args: []string{"upgrade", "agent-browser"}}, nil
		}
	}
	return ActionStep{}, errors.New("cannot update agent-browser: neither brew nor npm was found in PATH")
}

func chooseTailcatUpdate(binPath string, hasBrew, hasGo bool) (ActionStep, error) {
	if isHomebrewPath(binPath) {
		if hasBrew {
			return ActionStep{Name: "tailcat", Command: "brew", Args: []string{"upgrade", "tailcat"}}, nil
		}
		if hasGo {
			return ActionStep{Name: "tailcat", Command: "go", Args: []string{"install", tailcatModule}}, nil
		}
	} else {
		if hasGo {
			return ActionStep{Name: "tailcat", Command: "go", Args: []string{"install", tailcatModule}}, nil
		}
		if hasBrew {
			return ActionStep{Name: "tailcat", Command: "brew", Args: []string{"upgrade", "tailcat"}}, nil
		}
	}
	return ActionStep{}, errors.New("cannot update tailcat: neither brew nor go was found in PATH")
}

func isHomebrewPath(binPath string) bool {
	if matchesHomebrewPrefix(binPath) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil && resolved != binPath {
		return matchesHomebrewPrefix(resolved)
	}
	return false
}

func matchesHomebrewPrefix(p string) bool {
	normalized := filepath.ToSlash(strings.TrimSpace(p))
	return strings.Contains(normalized, "/opt/homebrew/") ||
		strings.Contains(normalized, "/usr/local/Cellar/") ||
		strings.Contains(normalized, "/usr/local/opt/") ||
		strings.Contains(normalized, "/.linuxbrew/")
}

func effectiveGOOS(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	return runtime.GOOS
}

func firstNonEmptyLine(primary, secondary []byte) string {
	for _, buf := range [][]byte{primary, secondary} {
		for _, line := range strings.Split(string(buf), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func formatCommand(cmd string, args []string) string {
	if len(args) == 0 {
		return cmd
	}
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, cmd)
	for _, a := range args {
		if strings.ContainsAny(a, " \t\n\"'") {
			parts = append(parts, fmt.Sprintf("%q", a))
		} else {
			parts = append(parts, a)
		}
	}
	return strings.Join(parts, " ")
}

func formatFailureOutput(res execx.CmdResult) string {
	stderr := strings.TrimSpace(string(res.Stderr))
	stdout := strings.TrimSpace(string(res.Stdout))
	switch {
	case stderr != "" && stdout != "":
		return "stderr: " + stderr + "\nstdout: " + stdout
	case stderr != "":
		return "stderr: " + stderr
	case stdout != "":
		return "stdout: " + stdout
	default:
		return ""
	}
}

// stubLookupExecutor satisfies preflight.Check binary lookups so Doctor can evaluate
// Chrome attach readiness even when agent-browser or tailcat is not yet installed.
type stubLookupExecutor struct{}

func (stubLookupExecutor) LookPath(file string) (string, error) {
	return "/stub/" + file, nil
}

func (stubLookupExecutor) Run(context.Context, string, []string, []string) (execx.CmdResult, error) {
	return execx.CmdResult{}, errors.New("unexpected command execution during Chrome preflight probe")
}

func (stubLookupExecutor) Start(context.Context, string, []string, []string) (execx.Process, error) {
	return nil, errors.New("unexpected process start during Chrome preflight probe")
}
