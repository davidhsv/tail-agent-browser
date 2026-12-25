package deps

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/execx"
	"github.com/davidhsv/tail-agent-browser/internal/preflight"
)

type recordedCall struct {
	Name string
	Args []string
}

type fakeExecutor struct {
	paths     map[string]string
	runFn     func(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error)
	runCalls  []recordedCall
	lookCalls []string
}

func (f *fakeExecutor) LookPath(file string) (string, error) {
	f.lookCalls = append(f.lookCalls, file)
	if p, ok := f.paths[file]; ok {
		return p, nil
	}
	return "", errors.New("executable file not found in $PATH")
}

func (f *fakeExecutor) Run(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
	argsCopy := append([]string(nil), args...)
	f.runCalls = append(f.runCalls, recordedCall{Name: name, Args: argsCopy})
	if f.runFn != nil {
		return f.runFn(ctx, name, argsCopy, env)
	}
	return execx.CmdResult{}, nil
}

func (f *fakeExecutor) Start(context.Context, string, []string, []string) (execx.Process, error) {
	return nil, errors.New("not implemented")
}

type fakeFileInfo struct{ dir bool }

func (f fakeFileInfo) Name() string       { return "DevToolsActivePort" }
func (f fakeFileInfo) Size() int64        { return 16 }
func (f fakeFileInfo) Mode() fs.FileMode  { return 0o644 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func TestDoctorAllReady(t *testing.T) {
	exec := &fakeExecutor{
		paths: map[string]string{
			"agent-browser": "/opt/homebrew/bin/agent-browser",
			"tailcat":       "/opt/homebrew/bin/tailcat",
			"go":            "/usr/local/go/bin/go",
			"brew":          "/opt/homebrew/bin/brew",
			"npm":           "/opt/homebrew/bin/npm",
		},
		runFn: func(_ context.Context, name string, args []string, _ []string) (execx.CmdResult, error) {
			switch name {
			case "agent-browser":
				if !reflect.DeepEqual(args, []string{"--version"}) {
					t.Errorf("unexpected agent-browser args: %v", args)
				}
				return execx.CmdResult{Stdout: []byte("agent-browser 0.45.1\n")}, nil
			case "tailcat":
				if !reflect.DeepEqual(args, []string{"version"}) {
					t.Errorf("unexpected tailcat args: %v", args)
				}
				return execx.CmdResult{Stdout: []byte("v0.8.0\n")}, nil
			case "go":
				return execx.CmdResult{Stdout: []byte("go version go1.23.4 darwin/arm64\n")}, nil
			case "brew":
				return execx.CmdResult{Stdout: []byte("Homebrew 4.4.0\n")}, nil
			case "npm":
				return execx.CmdResult{Stdout: []byte("10.9.0\n")}, nil
			default:
				return execx.CmdResult{}, errors.New("unexpected command")
			}
		},
	}

	pfOpts := preflight.Options{
		GOOS:    "darwin",
		HomeDir: "/Users/testuser",
		StatFunc: func(path string) (os.FileInfo, error) {
			if strings.HasSuffix(path, "Google/Chrome/DevToolsActivePort") {
				return fakeFileInfo{}, nil
			}
			return nil, os.ErrNotExist
		},
		DialFunc: func(context.Context, string, string) error {
			return errors.New("should not dial when DevToolsActivePort exists")
		},
	}

	mgr := NewManager(exec, nil)
	report := mgr.Doctor(context.Background(), Options{
		GOOS:          "darwin",
		PreflightOpts: pfOpts,
	})

	if !report.OK() {
		t.Fatalf("expected DoctorReport.OK() == true, got false: %+v", report)
	}
	if !report.ChromeAttachReady {
		t.Fatalf("expected ChromeAttachReady == true, got false (%s)", report.ChromeAttachDetail)
	}
	if len(report.Dependencies) != 5 {
		t.Fatalf("expected 5 dependencies, got %d", len(report.Dependencies))
	}
	if report.Dependencies[0].Name != "agent-browser" || report.Dependencies[0].Version != "agent-browser 0.45.1" {
		t.Fatalf("unexpected agent-browser status: %+v", report.Dependencies[0])
	}
	if report.Dependencies[1].Name != "tailcat" || report.Dependencies[1].Version != "v0.8.0" || !report.Dependencies[1].Required {
		t.Fatalf("unexpected tailcat status: %+v", report.Dependencies[1])
	}

	formatted := mgr.FormatDoctor(report)
	for _, want := range []string{
		"[ok]",
		"agent-browser",
		"agent-browser 0.45.1 (/opt/homebrew/bin/agent-browser)",
		"tailcat",
		"v0.8.0 (/opt/homebrew/bin/tailcat)",
		"chrome-attach",
		"tail-agent-browser attach-prompt",
	} {
		if !strings.Contains(formatted, want) {
			t.Errorf("FormatDoctor output missing %q:\n%s", want, formatted)
		}
	}
}

func TestDoctorMissingDepsStillChecksChromeInOnePass(t *testing.T) {
	exec := &fakeExecutor{
		paths: map[string]string{}, // everything missing
	}

	var dialedAddrs []string
	pfOpts := preflight.Options{
		GOOS:    "darwin",
		HomeDir: "/Users/testuser",
		StatFunc: func(string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		},
		DialFunc: func(_ context.Context, _, addr string) error {
			dialedAddrs = append(dialedAddrs, addr)
			return errors.New("connection refused")
		},
	}

	mgr := NewManager(exec, nil)
	report := mgr.Doctor(context.Background(), Options{
		PreflightOpts: pfOpts,
	})

	if report.OK() {
		t.Fatalf("expected DoctorReport.OK() == false when required deps missing")
	}
	if report.ChromeAttachReady {
		t.Fatalf("expected ChromeAttachReady == false")
	}
	if len(dialedAddrs) == 0 {
		t.Fatalf("expected Chrome preflight probe to run even when agent-browser is missing")
	}

	formatted := mgr.FormatDoctor(report)
	for _, want := range []string{
		"[missing]",
		"[optional]",
		"tail-agent-browser install",
		"chrome://inspect/#remote-debugging",
		"--remote-debugging-port=9222",
		"tail-agent-browser attach-prompt",
	} {
		if !strings.Contains(formatted, want) {
			t.Errorf("FormatDoctor output missing %q:\n%s", want, formatted)
		}
	}
}

func TestDoctorLocalOnlyAndExplicitCDP(t *testing.T) {
	exec := &fakeExecutor{
		paths: map[string]string{
			"agent-browser": "/usr/local/bin/agent-browser",
		},
		runFn: func(_ context.Context, _ string, _ []string, _ []string) (execx.CmdResult, error) {
			return execx.CmdResult{Stdout: []byte("0.45.1\n")}, nil
		},
	}

	var dialed string
	pfOpts := preflight.Options{
		GOOS: "linux",
		DialFunc: func(_ context.Context, _, addr string) error {
			dialed = addr
			return nil
		},
	}

	mgr := NewManager(exec, nil)
	report := mgr.Doctor(context.Background(), Options{
		LocalOnly:     true,
		CDP:           "9222",
		PreflightOpts: pfOpts,
	})

	if !report.OK() {
		t.Fatalf("expected OK() == true in local-only mode when tailcat is missing")
	}
	if !report.ChromeAttachReady {
		t.Fatalf("expected ChromeAttachReady == true for reachable CDP 9222")
	}
	if dialed != "127.0.0.1:9222" {
		t.Fatalf("expected dial to 127.0.0.1:9222, got %q", dialed)
	}
	if report.Dependencies[1].Required {
		t.Fatalf("expected tailcat Required == false in local-only mode")
	}

	formatted := mgr.FormatDoctor(report)
	if !strings.Contains(formatted, "[optional] tailcat") {
		t.Errorf("expected tailcat to be marked [optional] in local-only mode:\n%s", formatted)
	}
	if !strings.Contains(formatted, "reachable at 9222") {
		t.Errorf("expected explicit CDP target in output:\n%s", formatted)
	}
}

func TestPlanAndInstallDarwinBrew(t *testing.T) {
	exec := &fakeExecutor{
		paths: map[string]string{
			"brew": "/opt/homebrew/bin/brew",
			"npm":  "/opt/homebrew/bin/npm",
			"go":   "/usr/local/go/bin/go",
		},
	}
	var out bytes.Buffer
	mgr := NewManager(exec, &out)

	steps, err := mgr.Install(context.Background(), Options{
		GOOS:         "darwin",
		WithChromium: true,
	})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}

	wantCalls := []recordedCall{
		{Name: "brew", Args: []string{"install", "agent-browser"}},
		{Name: "agent-browser", Args: []string{"install"}},
		{Name: "brew", Args: []string{"install", "tailcat"}},
	}
	if !reflect.DeepEqual(exec.runCalls, wantCalls) {
		t.Fatalf("unexpected executed commands:\ngot:  %#v\nwant: %#v", exec.runCalls, wantCalls)
	}
	if len(steps) != 3 {
		t.Fatalf("expected 3 steps, got %d", len(steps))
	}
	if !strings.Contains(out.String(), "[run] agent-browser: brew install agent-browser") ||
		!strings.Contains(out.String(), "[run] chromium: agent-browser install") ||
		!strings.Contains(out.String(), "[run] tailcat: brew install tailcat") {
		t.Errorf("unexpected output:\n%s", out.String())
	}
}

func TestPlanInstallNpmAndGoFallback(t *testing.T) {
	exec := &fakeExecutor{
		paths: map[string]string{
			"npm": "/usr/local/bin/npm",
			"go":  "/usr/local/go/bin/go",
		},
	}
	mgr := NewManager(exec, nil)

	// Darwin without brew should fall back to npm and go install.
	steps, err := mgr.PlanInstall(Options{GOOS: "darwin"})
	if err != nil {
		t.Fatalf("PlanInstall failed: %v", err)
	}

	want := []ActionStep{
		{Name: "agent-browser", Command: "npm", Args: []string{"install", "-g", "agent-browser"}},
		{Name: "tailcat", Command: "go", Args: []string{"install", "github.com/tailscale/tailcat/cmd/tailcat@latest"}},
	}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("unexpected plan:\ngot:  %#v\nwant: %#v", steps, want)
	}
}

func TestPlanInstallLinuxPrefersNpmAndGoWithBrewFallback(t *testing.T) {
	execAll := &fakeExecutor{
		paths: map[string]string{
			"brew": "/home/linuxbrew/.linuxbrew/bin/brew",
			"npm":  "/usr/bin/npm",
			"go":   "/usr/local/go/bin/go",
		},
	}
	steps, err := NewManager(execAll, nil).PlanInstall(Options{GOOS: "linux"})
	if err != nil {
		t.Fatalf("PlanInstall linux failed: %v", err)
	}
	if steps[0].Command != "npm" || steps[1].Command != "go" {
		t.Fatalf("expected linux to prefer npm and go, got %#v", steps)
	}

	execBrewOnly := &fakeExecutor{
		paths: map[string]string{
			"brew": "/home/linuxbrew/.linuxbrew/bin/brew",
		},
	}
	steps, err = NewManager(execBrewOnly, nil).PlanInstall(Options{GOOS: "linux"})
	if err != nil {
		t.Fatalf("PlanInstall linux brew fallback failed: %v", err)
	}
	if steps[0].Command != "brew" || steps[1].Command != "brew" {
		t.Fatalf("expected linux brew fallback, got %#v", steps)
	}
}

func TestInstallDryRunAndLocalOnlyAndAlreadyInstalled(t *testing.T) {
	// Dry-run executes nothing and prints planned commands.
	exec := &fakeExecutor{
		paths: map[string]string{
			"brew": "/opt/homebrew/bin/brew",
		},
	}
	var out bytes.Buffer
	mgr := NewManager(exec, &out)

	steps, err := mgr.Install(context.Background(), Options{
		GOOS:      "darwin",
		LocalOnly: true,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("Install dry-run failed: %v", err)
	}
	if len(exec.runCalls) != 0 {
		t.Fatalf("expected zero executed commands in dry-run, got %#v", exec.runCalls)
	}
	if len(steps) != 2 || steps[0].Skipped || !steps[1].Skipped {
		t.Fatalf("expected agent-browser runnable and tailcat skipped, got %#v", steps)
	}
	if !strings.Contains(out.String(), "[dry-run] agent-browser: brew install agent-browser") ||
		!strings.Contains(out.String(), "[skip] tailcat: skipped in --local-only mode") {
		t.Errorf("unexpected dry-run output:\n%s", out.String())
	}

	// Already installed skips everything.
	execInstalled := &fakeExecutor{
		paths: map[string]string{
			"agent-browser": "/opt/homebrew/bin/agent-browser",
			"tailcat":       "/opt/homebrew/bin/tailcat",
		},
	}
	out.Reset()
	steps, err = NewManager(execInstalled, &out).Install(context.Background(), Options{GOOS: "darwin"})
	if err != nil {
		t.Fatalf("Install when already installed failed: %v", err)
	}
	if len(execInstalled.runCalls) != 0 {
		t.Fatalf("expected zero commands when already installed, got %#v", execInstalled.runCalls)
	}
	for _, s := range steps {
		if !s.Skipped {
			t.Errorf("expected step %q to be skipped", s.Name)
		}
	}
}

func TestInstallNoInstallersAndCommandFailure(t *testing.T) {
	// No installers available.
	execEmpty := &fakeExecutor{paths: map[string]string{}}
	_, err := NewManager(execEmpty, nil).PlanInstall(Options{GOOS: "darwin"})
	if err == nil {
		t.Fatalf("expected error when no installers are available")
	}
	if !strings.Contains(err.Error(), "agent-browser") || !strings.Contains(err.Error(), "tailcat") {
		t.Errorf("expected actionable error mentioning both missing deps, got: %v", err)
	}

	// Execution failure returns actionable error and stops execution.
	execFail := &fakeExecutor{
		paths: map[string]string{
			"brew": "/opt/homebrew/bin/brew",
		},
		runFn: func(_ context.Context, name string, args []string, _ []string) (execx.CmdResult, error) {
			return execx.CmdResult{Stderr: []byte("network unreachable\n"), ExitCode: 1}, errors.New("exit status 1")
		},
	}
	var out bytes.Buffer
	_, err = NewManager(execFail, &out).Install(context.Background(), Options{GOOS: "darwin"})
	if err == nil {
		t.Fatalf("expected error on command failure")
	}
	if !strings.Contains(err.Error(), "brew install agent-browser") || !strings.Contains(err.Error(), "network unreachable") {
		t.Errorf("expected actionable error with command and stderr, got: %v", err)
	}
	if len(execFail.runCalls) != 1 {
		t.Fatalf("expected execution to stop after first failed step, got %d calls", len(execFail.runCalls))
	}
}

func TestUpdateHomebrewAndSelf(t *testing.T) {
	exec := &fakeExecutor{
		paths: map[string]string{
			"agent-browser": "/opt/homebrew/bin/agent-browser",
			"tailcat":       "/usr/local/Cellar/tailcat/0.8.0/bin/tailcat",
			"brew":          "/opt/homebrew/bin/brew",
			"npm":           "/opt/homebrew/bin/npm",
			"go":            "/usr/local/go/bin/go",
		},
	}
	var out bytes.Buffer
	mgr := NewManager(exec, &out)

	steps, err := mgr.Update(context.Background(), Options{})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	wantCalls := []recordedCall{
		{Name: "brew", Args: []string{"upgrade", "agent-browser"}},
		{Name: "brew", Args: []string{"upgrade", "tailcat"}},
		{Name: "go", Args: []string{"install", SelfModule}},
	}
	if !reflect.DeepEqual(exec.runCalls, wantCalls) {
		t.Fatalf("unexpected update commands:\ngot:  %#v\nwant: %#v", exec.runCalls, wantCalls)
	}
	if len(steps) != 3 {
		t.Fatalf("expected 3 steps, got %d", len(steps))
	}
}

func TestUpdateNpmGoAndFlags(t *testing.T) {
	// Non-Homebrew paths -> npm @latest + go install tailcat + go install self.
	exec := &fakeExecutor{
		paths: map[string]string{
			"agent-browser": "/usr/local/bin/agent-browser",
			"tailcat":       "/Users/dev/go/bin/tailcat",
			"npm":           "/usr/local/bin/npm",
			"go":            "/usr/local/go/bin/go",
		},
	}
	steps, err := NewManager(exec, nil).PlanUpdate(Options{WithChromium: true})
	if err != nil {
		t.Fatalf("PlanUpdate failed: %v", err)
	}
	want := []ActionStep{
		{Name: "agent-browser", Command: "npm", Args: []string{"install", "-g", "agent-browser@latest"}},
		{Name: "chromium", Command: "agent-browser", Args: []string{"install"}},
		{Name: "tailcat", Command: "go", Args: []string{"install", "github.com/tailscale/tailcat/cmd/tailcat@latest"}},
		{Name: "tail-agent-browser", Command: "go", Args: []string{"install", SelfModule}},
	}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("unexpected update plan:\ngot:  %#v\nwant: %#v", steps, want)
	}

	// --no-self + --local-only + --dry-run
	var out bytes.Buffer
	exec2 := &fakeExecutor{
		paths: map[string]string{
			"agent-browser": "/usr/local/bin/agent-browser",
			"tailcat":       "/Users/dev/go/bin/tailcat",
			"npm":           "/usr/local/bin/npm",
			"go":            "/usr/local/go/bin/go",
		},
	}
	steps, err = NewManager(exec2, &out).Update(context.Background(), Options{
		NoSelf:    true,
		LocalOnly: true,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("Update with flags failed: %v", err)
	}
	if len(exec2.runCalls) != 0 {
		t.Fatalf("expected zero commands in dry-run, got %#v", exec2.runCalls)
	}
	if len(steps) != 3 || steps[0].Skipped || !steps[1].Skipped || !steps[2].Skipped {
		t.Fatalf("unexpected skipped states: %#v", steps)
	}
	if !strings.Contains(out.String(), "[dry-run] agent-browser: npm install -g agent-browser@latest") ||
		!strings.Contains(out.String(), "[skip] tailcat: skipped in --local-only mode") ||
		!strings.Contains(out.String(), "[skip] tail-agent-browser: skipped (--no-self)") {
		t.Errorf("unexpected output:\n%s", out.String())
	}

	// Missing go skips self-update cleanly without failing.
	execNoGo := &fakeExecutor{
		paths: map[string]string{
			"agent-browser": "/opt/homebrew/bin/agent-browser",
			"brew":          "/opt/homebrew/bin/brew",
		},
	}
	steps, err = NewManager(execNoGo, nil).PlanUpdate(Options{LocalOnly: true})
	if err != nil {
		t.Fatalf("expected PlanUpdate to succeed when go is missing, got: %v", err)
	}
	selfStep := steps[len(steps)-1]
	if selfStep.Name != "tail-agent-browser" || !selfStep.Skipped || !strings.Contains(selfStep.Reason, "go not found") {
		t.Fatalf("expected self step to be skipped with clear reason when go is missing, got: %+v", selfStep)
	}
}

func TestUpdateUninstalledDepsSkippedAndHomebrewPrefixes(t *testing.T) {
	exec := &fakeExecutor{
		paths: map[string]string{
			"go": "/usr/local/go/bin/go",
		},
	}
	steps, err := NewManager(exec, nil).PlanUpdate(Options{})
	if err != nil {
		t.Fatalf("PlanUpdate failed: %v", err)
	}
	if len(steps) != 3 {
		t.Fatalf("expected 3 steps, got %d", len(steps))
	}
	if !steps[0].Skipped || !strings.Contains(steps[0].Reason, "not installed") {
		t.Errorf("expected agent-browser skipped as not installed, got %+v", steps[0])
	}
	if !steps[1].Skipped || !strings.Contains(steps[1].Reason, "not installed") {
		t.Errorf("expected tailcat skipped as not installed, got %+v", steps[1])
	}
	if steps[2].Skipped || steps[2].Command != "go" || !reflect.DeepEqual(steps[2].Args, []string{"install", SelfModule}) {
		t.Errorf("expected self update via go install, got %+v", steps[2])
	}

	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/opt/homebrew/bin/agent-browser", true},
		{"/usr/local/Cellar/tailcat/0.8.0/bin/tailcat", true},
		{"/usr/local/opt/agent-browser/bin/agent-browser", true},
		{"/home/linuxbrew/.linuxbrew/bin/tailcat", true},
		{"/usr/local/bin/agent-browser", false},
		{"/Users/dev/go/bin/tailcat", false},
	} {
		if got := matchesHomebrewPrefix(tc.path); got != tc.want {
			t.Errorf("matchesHomebrewPrefix(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestRenderAttachPromptDefault(t *testing.T) {
	prompt := RenderAttachPrompt(AttachPromptOptions{})

	for _, want := range []string{
		"interactive question/checkbox UI",
		"- [x] Remote via tailcat",
		"- [ ] Local only (`--local-only`",
		"- [x] Attach to open Chrome (`--attach`",
		"- [ ] Isolated browser (`--isolated`",
		"- [x] One-off ephemeral session",
		"- [ ] Persistent 24/7 session (`--persistent`",
		"- [ ] Domain allowlist (`--allow-domains`",
		"- [ ] Terminal confirmation before destructive actions (`--confirm-actions destructive`)",
		"`tail-agent-browser doctor`",
		"`tail-agent-browser install`",
		"`tail-agent-browser install --with-chromium`",
		"`tail-agent-browser --isolated`",
		"chrome://inspect/#remote-debugging",
		"--remote-debugging-port=9222",
		"`tail-agent-browser`",
		"GET /health",
		"GET /state",
		"Control Prompt",
		"paste THAT prompt into the connecting AI (e.g. Cloud Claude or remote agent)",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("default attach prompt missing %q:\n%s", want, prompt)
		}
	}
	for _, unwanted := range []string{
		"tailcat genkey",
		"TAIL_AGENT_BROWSER_TOKEN",
		"- [x] Local only",
		"- [x] Persistent",
		"`tail-agent-browser doctor --local-only`",
		"`tail-agent-browser install --local-only`",
		"`tail-agent-browser --local-only`",
	} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("default attach prompt should not contain %q:\n%s", unwanted, prompt)
		}
	}
}

func TestRenderAttachPromptPersistentWithDomains(t *testing.T) {
	prompt := RenderAttachPrompt(AttachPromptOptions{
		Persistent:   true,
		TailcatKey:   "whatsapp",
		AllowDomains: []string{"web.whatsapp.com", "example.com"},
	})

	for _, want := range []string{
		"interactive question/checkbox UI",
		"- [x] Remote via tailcat",
		"- [ ] Local only (`--local-only`",
		"- [ ] One-off ephemeral session",
		"- [x] Persistent 24/7 session (`--persistent`",
		`- [x] Domain allowlist (` + "`" + `--allow-domains "web.whatsapp.com,example.com"` + "`" + `)`,
		"`--confirm-actions destructive`",
		"`tail-agent-browser doctor`",
		"`tail-agent-browser install`",
		"`tail-agent-browser install --with-chromium`",
		"chrome://inspect/#remote-debugging",
		"`tailcat genkey --key=whatsapp --fixed-region`",
		"TAIL_AGENT_BROWSER_TOKEN",
		`tail-agent-browser --isolated --persistent --tailcat-key whatsapp --allow-domains "web.whatsapp.com,example.com"`,
		`tail-agent-browser --persistent --tailcat-key whatsapp --allow-domains "web.whatsapp.com,example.com"`,
		"GET /health",
		"GET /state",
		"Control Prompt",
		"paste THAT prompt into the connecting AI",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("persistent attach prompt missing %q:\n%s", want, prompt)
		}
	}

	// Default key name when Persistent is true and TailcatKey is omitted.
	promptDefaultKey := RenderAttachPrompt(AttachPromptOptions{Persistent: true})
	if !strings.Contains(promptDefaultKey, "tailcat genkey --key=my-browser --fixed-region") {
		t.Errorf("expected default key name in persistent prompt:\n%s", promptDefaultKey)
	}
}

func TestRenderAttachPromptLocalOnlyPersistent(t *testing.T) {
	prompt := RenderAttachPrompt(AttachPromptOptions{
		LocalOnly:  true,
		Persistent: true,
		TailcatKey: "ignored-in-local-only",
	})

	for _, want := range []string{
		"interactive question/checkbox UI",
		"- [ ] Remote via tailcat",
		"- [x] Local only (`--local-only`",
		"- [ ] One-off ephemeral session",
		"- [x] Persistent 24/7 session (`--persistent`",
		"`tail-agent-browser doctor --local-only`",
		"`tail-agent-browser install --local-only`",
		"`tail-agent-browser install --local-only --with-chromium`",
		"`tail-agent-browser --local-only --isolated --persistent`",
		"TAIL_AGENT_BROWSER_TOKEN",
		"`tail-agent-browser --local-only --persistent`",
		"Control Prompt",
		"paste THAT prompt into the connecting AI",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("local-only persistent prompt missing %q:\n%s", want, prompt)
		}
	}
	for _, unwanted := range []string{
		"tailcat genkey",
		"--tailcat-key",
		"- [x] Remote via tailcat",
		"`tail-agent-browser doctor`",
		"`tail-agent-browser install`",
		"`tail-agent-browser install --with-chromium`",
	} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("local-only prompt should not contain %q:\n%s", unwanted, prompt)
		}
	}
}

func TestRenderAttachPromptLocalOnlyEphemeral(t *testing.T) {
	prompt := RenderAttachPrompt(AttachPromptOptions{
		LocalOnly: true,
	})

	for _, want := range []string{
		"- [ ] Remote via tailcat",
		"- [x] Local only (`--local-only`",
		"- [x] One-off ephemeral session",
		"- [ ] Persistent 24/7 session (`--persistent`",
		"`tail-agent-browser doctor --local-only`",
		"`tail-agent-browser install --local-only`",
		"`tail-agent-browser install --local-only --with-chromium`",
		"`tail-agent-browser --local-only --isolated`",
		"`tail-agent-browser --local-only`",
		"Control Prompt",
		"paste THAT prompt into the connecting AI",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("local-only ephemeral prompt missing %q:\n%s", want, prompt)
		}
	}
	for _, unwanted := range []string{
		"tailcat genkey",
		"--tailcat-key",
		"TAIL_AGENT_BROWSER_TOKEN",
		"`tail-agent-browser doctor`",
		"`tail-agent-browser install`",
		"`tail-agent-browser install --with-chromium`",
		"`tail-agent-browser --isolated`",
	} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("local-only ephemeral prompt should not contain %q:\n%s", unwanted, prompt)
		}
	}
}
