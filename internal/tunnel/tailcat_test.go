package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/execx"
)

type fakeExecutor struct {
	mu       sync.Mutex
	lastName string
	lastArgs []string
	lastEnv  []string
	startFn  func(ctx context.Context, name string, args []string, env []string) (execx.Process, error)
}

func (e *fakeExecutor) LookPath(file string) (string, error) {
	return "/usr/local/bin/" + file, nil
}

func (e *fakeExecutor) Run(ctx context.Context, name string, args []string, env []string) (execx.CmdResult, error) {
	return execx.CmdResult{}, nil
}

func (e *fakeExecutor) Start(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
	e.mu.Lock()
	e.lastName = name
	e.lastArgs = append([]string(nil), args...)
	e.lastEnv = append([]string(nil), env...)
	fn := e.startFn
	e.mu.Unlock()
	if fn == nil {
		return nil, errors.New("unexpected Start call")
	}
	return fn(ctx, name, args, env)
}

type fakeProcess struct {
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter

	exitCh   chan struct{}
	exitOnce sync.Once
	mu       sync.Mutex
	exitErr  error

	ignoreInterrupt bool
	interruptCalls  atomic.Int32
	killCalls       atomic.Int32
	waitCalls       atomic.Int32
}

func newFakeProcess() *fakeProcess {
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	return &fakeProcess{
		stdoutR: outR,
		stdoutW: outW,
		stderrR: errR,
		stderrW: errW,
		exitCh:  make(chan struct{}),
	}
}

func (p *fakeProcess) Stdout() io.ReadCloser { return p.stdoutR }
func (p *fakeProcess) Stderr() io.ReadCloser { return p.stderrR }

func (p *fakeProcess) finish(err error) {
	p.exitOnce.Do(func() {
		p.mu.Lock()
		p.exitErr = err
		p.mu.Unlock()
		_ = p.stdoutW.Close()
		_ = p.stderrW.Close()
		close(p.exitCh)
	})
}

func (p *fakeProcess) Wait() error {
	p.waitCalls.Add(1)
	<-p.exitCh
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitErr
}

func (p *fakeProcess) SignalInterrupt() error {
	p.interruptCalls.Add(1)
	if !p.ignoreInterrupt {
		p.finish(errors.New("signal: interrupt"))
	}
	return nil
}

func (p *fakeProcess) Kill() error {
	p.killCalls.Add(1)
	p.finish(errors.New("signal: killed"))
	return nil
}

func TestTailcatTunnel_StartJSONStdoutAndCloseInterrupt(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stderrW, "# Selected bootstrap relay region 1, nyc\n")
				_, _ = io.WriteString(proc.stdoutW, `{"other":"ignored"}`+"\n")
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"not-valid"}`+"\n")
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tc"}`+"\n")
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tcAbc123_XYZ-9"}`+"\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 2 * time.Second,
		StopTimeout:    500 * time.Millisecond,
	})

	ep, err := tun.Start(context.Background(), "127.0.0.1:43210")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	wantArgs := []string{"--json", "serve", "--key=new", "80:127.0.0.1:43210"}
	if exec.lastName != "tailcat" {
		t.Errorf("binary = %q, want %q", exec.lastName, "tailcat")
	}
	if !reflect.DeepEqual(exec.lastArgs, wantArgs) {
		t.Errorf("args = %v, want %v", exec.lastArgs, wantArgs)
	}

	wantEP := Endpoint{
		Address:            "tcAbc123_XYZ-9",
		BaseURL:            "http://tcAbc123_XYZ-9",
		CurlPrefix:         "tailcat socks curl -s",
		FallbackCurlPrefix: "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s",
	}
	if ep != wantEP {
		t.Errorf("endpoint = %+v, want %+v", ep, wantEP)
	}

	// Second Start while running must fail.
	if _, err := tun.Start(context.Background(), "127.0.0.1:43210"); err == nil {
		t.Errorf("expected error on duplicate Start, got nil")
	}

	if err := tun.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got := proc.interruptCalls.Load(); got != 1 {
		t.Errorf("SignalInterrupt calls = %d, want 1", got)
	}
	if got := proc.killCalls.Load(); got != 0 {
		t.Errorf("Kill calls = %d, want 0", got)
	}
	if got := proc.waitCalls.Load(); got != 1 {
		t.Errorf("Wait calls = %d, want 1", got)
	}

	// Idempotent second Close.
	if err := tun.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
}

func TestTailcatTunnel_StartStderrRegexFallback(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stderrW, "# Selected bootstrap relay region 4, fra\n")
				_, _ = io.WriteString(proc.stderrW, "# 🐈 Server listening with new address: tcFallback_42-ok\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		Binary:         "/opt/bin/tailcat",
		StartupTimeout: 2 * time.Second,
		StopTimeout:    500 * time.Millisecond,
	})

	ep, err := tun.Start(context.Background(), "127.0.0.1:8080")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = tun.Close() }()

	if exec.lastName != "/opt/bin/tailcat" {
		t.Errorf("binary = %q, want %q", exec.lastName, "/opt/bin/tailcat")
	}
	if ep.Address != "tcFallback_42-ok" {
		t.Errorf("Address = %q, want %q", ep.Address, "tcFallback_42-ok")
	}
	if ep.BaseURL != "http://tcFallback_42-ok" {
		t.Errorf("BaseURL = %q, want %q", ep.BaseURL, "http://tcFallback_42-ok")
	}
}

func TestTailcatTunnel_StartTimeoutStopsProcessAndIncludesStderr(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stderrW, "connecting to DERP relay...\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 60 * time.Millisecond,
		StopTimeout:    200 * time.Millisecond,
	})

	_, err := tun.Start(context.Background(), "127.0.0.1:9999")
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %q, want substring %q", err.Error(), "timed out")
	}
	if !strings.Contains(err.Error(), "connecting to DERP relay") {
		t.Errorf("error = %q, want stderr details included", err.Error())
	}
	if proc.interruptCalls.Load() != 1 {
		t.Errorf("SignalInterrupt calls = %d, want 1", proc.interruptCalls.Load())
	}
	if proc.waitCalls.Load() != 1 {
		t.Errorf("Wait calls = %d, want 1", proc.waitCalls.Load())
	}
}

func TestTailcatTunnel_StartContextCancelled(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 5 * time.Second,
		StopTimeout:    200 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()

	_, err := tun.Start(ctx, "127.0.0.1:9999")
	if err == nil {
		t.Fatal("expected cancellation error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if proc.waitCalls.Load() != 1 {
		t.Errorf("Wait calls = %d, want 1", proc.waitCalls.Load())
	}
}

func TestTailcatTunnel_PrematureExitIncludesStderr(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stderrW, "failed to fetch https://tailcat.dev/derpmap.json: dial tcp: no route to host\n")
				proc.finish(errors.New("exit status 1"))
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 2 * time.Second,
		StopTimeout:    200 * time.Millisecond,
	})

	_, err := tun.Start(context.Background(), "127.0.0.1:9999")
	if err == nil {
		t.Fatal("expected premature exit error, got nil")
	}
	if !strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("error = %q, want exit status", err.Error())
	}
	if !strings.Contains(err.Error(), "derpmap.json") {
		t.Errorf("error = %q, want stderr details", err.Error())
	}
}

func TestTailcatTunnel_CloseFallsBackToKill(t *testing.T) {
	proc := newFakeProcess()
	proc.ignoreInterrupt = true
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tcStubborn1"}`+"\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 2 * time.Second,
		StopTimeout:    50 * time.Millisecond,
	})

	if _, err := tun.Start(context.Background(), "127.0.0.1:9999"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	if err := tun.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got := proc.interruptCalls.Load(); got != 1 {
		t.Errorf("SignalInterrupt calls = %d, want 1", got)
	}
	if got := proc.killCalls.Load(); got != 1 {
		t.Errorf("Kill calls = %d, want 1", got)
	}
	if got := proc.waitCalls.Load(); got != 1 {
		t.Errorf("Wait calls = %d, want 1", got)
	}
}

func TestTailcatTunnel_ConcurrentCloseSafety(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tcConcurrent1"}`+"\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 2 * time.Second,
		StopTimeout:    200 * time.Millisecond,
	})

	if _, err := tun.Start(context.Background(), "127.0.0.1:9999"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tun.Close(); err != nil {
				t.Errorf("Close returned error: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := proc.interruptCalls.Load(); got != 1 {
		t.Errorf("SignalInterrupt calls = %d, want 1", got)
	}
}

func TestTailcatTunnel_DrainsPipesAfterStartup(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tcDrainTest99"}`+"\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 2 * time.Second,
		StopTimeout:    500 * time.Millisecond,
	})

	if _, err := tun.Start(context.Background(), "127.0.0.1:9999"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Write a large volume of output to both stdout and stderr after Start returns.
	// Because io.Pipe is completely unbuffered, any stall in draining would block these writes.
	writeDone := make(chan error, 1)
	go func() {
		chunk := strings.Repeat("log-line-data-0123456789\n", 1024)
		for i := 0; i < 16; i++ {
			if _, err := io.WriteString(proc.stdoutW, fmt.Sprintf("out-%d-%s", i, chunk)); err != nil {
				writeDone <- err
				return
			}
			if _, err := io.WriteString(proc.stderrW, fmt.Sprintf("err-%d-%s", i, chunk)); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("pipe writes failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pipe writes blocked; stdout/stderr are not being drained after startup")
	}

	if err := tun.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestTailcatTunnel_JSONPrimaryBeatsStderrFallbackAndNoGoroutineLeaks(t *testing.T) {
	beforeGoroutines := runtime.NumGoroutine()

	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				// Emit stderr fallback slightly before stdout JSON; primary JSON must win.
				_, _ = io.WriteString(proc.stderrW, "# 🐈 Server listening with new address: tcFromStderr\n")
				time.Sleep(5 * time.Millisecond)
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tcFromStdoutJSON"}`+"\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 2 * time.Second,
		StopTimeout:    200 * time.Millisecond,
	})

	// Close before Start must be a safe no-op.
	if err := tun.Close(); err != nil {
		t.Fatalf("Close before Start failed: %v", err)
	}

	ep, err := tun.Start(context.Background(), "127.0.0.1:43210")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if ep.Address != "tcFromStdoutJSON" {
		t.Errorf("Address = %q, want %q", ep.Address, "tcFromStdoutJSON")
	}

	if err := tun.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Verify helper goroutines exited cleanly.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= beforeGoroutines {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > beforeGoroutines {
		t.Errorf("goroutines after Close = %d, want <= %d", got, beforeGoroutines)
	}
}

func TestTailcatTunnel_ExecStartFailureAllowsRetry(t *testing.T) {
	var attempts int
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("executable file not found in $PATH")
			}
			proc := newFakeProcess()
			go func() {
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tcRetryOK"}`+"\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: time.Second,
		StopTimeout:    200 * time.Millisecond,
	})

	if _, err := tun.Start(context.Background(), "127.0.0.1:43210"); err == nil {
		t.Fatal("expected first Start to fail, got nil")
	}

	ep, err := tun.Start(context.Background(), "127.0.0.1:43210")
	if err != nil {
		t.Fatalf("retry Start failed: %v", err)
	}
	defer func() { _ = tun.Close() }()

	if ep.Address != "tcRetryOK" {
		t.Errorf("Address = %q, want %q", ep.Address, "tcRetryOK")
	}
}

func TestLocalTunnel(t *testing.T) {
	tun := NewLocalTunnel()

	ep, err := tun.Start(context.Background(), "127.0.0.1:43210")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	want := Endpoint{
		Address:            "127.0.0.1:43210",
		BaseURL:            "http://127.0.0.1:43210",
		CurlPrefix:         "curl -s",
		FallbackCurlPrefix: "",
	}
	if ep != want {
		t.Errorf("endpoint = %+v, want %+v", ep, want)
	}

	if err := tun.Close(); err != nil {
		t.Errorf("Close failed: %v", err)
	}

	if _, err := tun.Start(context.Background(), "  "); err == nil {
		t.Errorf("expected error for empty localAddr, got nil")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tun.Start(ctx, "127.0.0.1:43210"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Start error = %v, want context.Canceled", err)
	}

	if got := tun.HealthStatus(); got != HealthLocal {
		t.Errorf("LocalTunnel.HealthStatus() = %q, want %q", got, HealthLocal)
	}
}

func TestTailcatTunnel_PersistentKeyFlag(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		wantFlag string
		stderr   string
		stdout   string
		wantAddr string
	}{
		{
			name:     "empty key uses ephemeral new",
			key:      "",
			wantFlag: "--key=new",
			stdout:   `{"listenAddr":"tcEphemeral1"}` + "\n",
			wantAddr: "tcEphemeral1",
		},
		{
			name:     "named key passes --key=<name>",
			key:      "default",
			wantFlag: "--key=default",
			stdout:   `{"listenAddr":"tcPersistentDefault"}` + "\n",
			wantAddr: "tcPersistentDefault",
		},
		{
			name:     "file path key passes --key=<path> and parses saved-key stderr fallback",
			key:      "  /etc/tailcat/browser.private.json  ",
			wantFlag: "--key=/etc/tailcat/browser.private.json",
			stderr:   "# 🐈 Server listening with saved key \"/etc/tailcat/browser.private.json\": tcSavedKeyPath99\n",
			wantAddr: "tcSavedKeyPath99",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			proc := newFakeProcess()
			exec := &fakeExecutor{
				startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
					go func() {
						if tc.stderr != "" {
							_, _ = io.WriteString(proc.stderrW, tc.stderr)
						}
						if tc.stdout != "" {
							_, _ = io.WriteString(proc.stdoutW, tc.stdout)
						}
					}()
					return proc, nil
				},
			}

			tun := NewTailcatTunnel(exec, TailcatOptions{
				Key:            tc.key,
				StartupTimeout: 2 * time.Second,
				StopTimeout:    200 * time.Millisecond,
			})

			if got := tun.HealthStatus(); got != HealthStopped {
				t.Fatalf("HealthStatus before Start = %q, want %q", got, HealthStopped)
			}

			ep, err := tun.Start(context.Background(), "127.0.0.1:43210")
			if err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			defer func() { _ = tun.Close() }()

			wantArgs := []string{"--json", "serve", tc.wantFlag, "80:127.0.0.1:43210"}
			if !reflect.DeepEqual(exec.lastArgs, wantArgs) {
				t.Errorf("args = %v, want %v", exec.lastArgs, wantArgs)
			}
			if ep.Address != tc.wantAddr {
				t.Errorf("Address = %q, want %q", ep.Address, tc.wantAddr)
			}
			if got := tun.HealthStatus(); got != HealthOK {
				t.Errorf("HealthStatus after Start = %q, want %q", got, HealthOK)
			}
		})
	}
}

func TestTailcatTunnel_HealthStatusTransitionsWithoutAutoReconnect(t *testing.T) {
	proc := newFakeProcess()
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			go func() {
				_, _ = io.WriteString(proc.stdoutW, `{"listenAddr":"tcHealthNoReconnect"}`+"\n")
			}()
			return proc, nil
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout: 2 * time.Second,
		StopTimeout:    200 * time.Millisecond,
	})

	if got := tun.HealthStatus(); got != HealthStopped {
		t.Fatalf("initial HealthStatus = %q, want %q", got, HealthStopped)
	}

	if _, err := tun.Start(context.Background(), "127.0.0.1:43210"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if got := tun.HealthStatus(); got != HealthOK {
		t.Fatalf("running HealthStatus = %q, want %q", got, HealthOK)
	}

	// Simulate unexpected exit while AutoReconnect is false.
	proc.finish(errors.New("exit status 1"))
	waitForCondition(t, time.Second, func() bool {
		return tun.HealthStatus() == HealthStopped
	}, "HealthStatus to become stopped after process exit")

	if err := tun.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got := tun.HealthStatus(); got != HealthStopped {
		t.Errorf("closed HealthStatus = %q, want %q", got, HealthStopped)
	}
}

func TestTailcatTunnel_AutoReconnectRecoversAfterUnexpectedExit(t *testing.T) {
	beforeGoroutines := runtime.NumGoroutine()

	var (
		mu       sync.Mutex
		attempts int
		procs    []*fakeProcess
		events   []string
	)
	reconnectedCh := make(chan Endpoint, 2)
	secondAttemptGate := make(chan struct{})
	secondAttemptReached := make(chan struct{})

	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			mu.Lock()
			attempts++
			attempt := attempts
			mu.Unlock()

			switch attempt {
			case 1:
				p := newFakeProcess()
				mu.Lock()
				procs = append(procs, p)
				mu.Unlock()
				go func() {
					_, _ = io.WriteString(p.stdoutW, `{"listenAddr":"tcInitialAddr"}`+"\n")
				}()
				return p, nil
			case 2:
				// Signal that reconnect attempt started and fail once to exercise backoff retry.
				close(secondAttemptReached)
				<-secondAttemptGate
				return nil, errors.New("temporary DERP unreachable")
			default:
				p := newFakeProcess()
				mu.Lock()
				procs = append(procs, p)
				mu.Unlock()
				go func() {
					_, _ = io.WriteString(p.stdoutW, `{"listenAddr":"tcReconnectedAddr"}`+"\n")
				}()
				return p, nil
			}
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		Key:                  "my-persistent-key",
		StartupTimeout:       2 * time.Second,
		StopTimeout:          200 * time.Millisecond,
		AutoReconnect:        true,
		ReconnectBaseBackoff: 10 * time.Millisecond,
		ReconnectMaxBackoff:  40 * time.Millisecond,
		OnReconnect: func(ep Endpoint) {
			reconnectedCh <- ep
		},
		OnEvent: func(msg string) {
			mu.Lock()
			events = append(events, msg)
			mu.Unlock()
		},
	})

	ep, err := tun.Start(context.Background(), "127.0.0.1:43210")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if ep.Address != "tcInitialAddr" {
		t.Fatalf("initial Address = %q, want %q", ep.Address, "tcInitialAddr")
	}
	if got := tun.HealthStatus(); got != HealthOK {
		t.Fatalf("initial HealthStatus = %q, want %q", got, HealthOK)
	}

	// Kill the first tailcat process unexpectedly.
	mu.Lock()
	firstProc := procs[0]
	mu.Unlock()
	firstProc.finish(errors.New("exit status 2"))

	// Wait until supervisor enters reconnect loop and calls attempt #2.
	select {
	case <-secondAttemptReached:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect attempt")
	}

	if got := tun.HealthStatus(); got != HealthReconnecting {
		t.Errorf("HealthStatus during reconnect = %q, want %q", got, HealthReconnecting)
	}

	// Unblock attempt #2 (which fails), letting attempt #3 succeed.
	close(secondAttemptGate)

	select {
	case reconnectedEP := <-reconnectedCh:
		if reconnectedEP.Address != "tcReconnectedAddr" {
			t.Errorf("reconnected Address = %q, want %q", reconnectedEP.Address, "tcReconnectedAddr")
		}
		if reconnectedEP.BaseURL != "http://tcReconnectedAddr" {
			t.Errorf("reconnected BaseURL = %q, want %q", reconnectedEP.BaseURL, "http://tcReconnectedAddr")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnReconnect callback")
	}

	if got := tun.HealthStatus(); got != HealthOK {
		t.Errorf("HealthStatus after reconnect = %q, want %q", got, HealthOK)
	}

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	lastProc := procs[len(procs)-1]
	mu.Unlock()

	if len(gotEvents) < 3 {
		t.Errorf("expected at least 3 supervisor events (exit, retry fail, reconnected), got %v", gotEvents)
	}

	if err := tun.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got := tun.HealthStatus(); got != HealthStopped {
		t.Errorf("HealthStatus after Close = %q, want %q", got, HealthStopped)
	}
	if got := lastProc.interruptCalls.Load(); got != 1 {
		t.Errorf("reconnected proc interrupt calls = %d, want 1", got)
	}

	// Verify zero goroutine leaks after Close.
	waitForCondition(t, 500*time.Millisecond, func() bool {
		return runtime.NumGoroutine() <= beforeGoroutines
	}, fmt.Sprintf("goroutines to return to <= %d", beforeGoroutines))
}

func TestTailcatTunnel_CloseWhileReconnectingCancelsImmediately(t *testing.T) {
	beforeGoroutines := runtime.NumGoroutine()

	firstProc := newFakeProcess()
	var startCalls atomic.Int32
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			if startCalls.Add(1) == 1 {
				go func() {
					_, _ = io.WriteString(firstProc.stdoutW, `{"listenAddr":"tcBeforeDrop"}`+"\n")
				}()
				return firstProc, nil
			}
			return nil, errors.New("should not reconnect after Close")
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout:       2 * time.Second,
		StopTimeout:          200 * time.Millisecond,
		AutoReconnect:        true,
		ReconnectBaseBackoff: 10 * time.Second, // Very long backoff to prove Close cancels immediately.
		ReconnectMaxBackoff:  30 * time.Second,
	})

	if _, err := tun.Start(context.Background(), "127.0.0.1:43210"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Trigger unexpected exit so supervisor sleeps on the 10s backoff timer.
	firstProc.finish(errors.New("exit status 1"))
	waitForCondition(t, time.Second, func() bool {
		return tun.HealthStatus() == HealthReconnecting
	}, "HealthStatus to become reconnecting")

	closeStart := time.Now()
	if err := tun.Close(); err != nil {
		t.Fatalf("Close while reconnecting failed: %v", err)
	}
	elapsed := time.Since(closeStart)
	if elapsed > time.Second {
		t.Errorf("Close took %s while reconnecting, expected immediate cancellation", elapsed)
	}
	if got := tun.HealthStatus(); got != HealthStopped {
		t.Errorf("HealthStatus after Close = %q, want %q", got, HealthStopped)
	}
	if got := startCalls.Load(); got != 1 {
		t.Errorf("exec.Start calls = %d, want 1", got)
	}

	// Idempotent second Close.
	if err := tun.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}

	waitForCondition(t, 500*time.Millisecond, func() bool {
		return runtime.NumGoroutine() <= beforeGoroutines
	}, fmt.Sprintf("goroutines to return to <= %d", beforeGoroutines))
}

func TestTailcatTunnel_CloseDuringInFlightReconnectSpawn(t *testing.T) {
	beforeGoroutines := runtime.NumGoroutine()

	firstProc := newFakeProcess()
	secondProc := newFakeProcess()
	secondStarted := make(chan struct{})

	var startCalls atomic.Int32
	exec := &fakeExecutor{
		startFn: func(ctx context.Context, name string, args []string, env []string) (execx.Process, error) {
			switch startCalls.Add(1) {
			case 1:
				go func() {
					_, _ = io.WriteString(firstProc.stdoutW, `{"listenAddr":"tcFirstAlive"}`+"\n")
				}()
				return firstProc, nil
			case 2:
				// Never emit listenAddr; stay blocked until Close interrupts it.
				close(secondStarted)
				return secondProc, nil
			default:
				return nil, errors.New("unexpected third Start call")
			}
		},
	}

	tun := NewTailcatTunnel(exec, TailcatOptions{
		StartupTimeout:       10 * time.Second,
		StopTimeout:          200 * time.Millisecond,
		AutoReconnect:        true,
		ReconnectBaseBackoff: 5 * time.Millisecond,
		ReconnectMaxBackoff:  20 * time.Millisecond,
	})

	if _, err := tun.Start(context.Background(), "127.0.0.1:43210"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	firstProc.finish(errors.New("exit status 1"))
	select {
	case <-secondStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect spawn to start")
	}

	closeStart := time.Now()
	if err := tun.Close(); err != nil {
		t.Fatalf("Close during in-flight reconnect spawn failed: %v", err)
	}
	if elapsed := time.Since(closeStart); elapsed > time.Second {
		t.Errorf("Close took %s, expected immediate interruption of in-flight reconnect", elapsed)
	}
	if got := secondProc.interruptCalls.Load(); got != 1 {
		t.Errorf("secondProc interrupt calls = %d, want 1", got)
	}
	if got := tun.HealthStatus(); got != HealthStopped {
		t.Errorf("HealthStatus after Close = %q, want %q", got, HealthStopped)
	}

	waitForCondition(t, 500*time.Millisecond, func() bool {
		return runtime.NumGoroutine() <= beforeGoroutines
	}, fmt.Sprintf("goroutines to return to <= %d", beforeGoroutines))
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}
