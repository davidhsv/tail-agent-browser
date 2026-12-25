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
}
