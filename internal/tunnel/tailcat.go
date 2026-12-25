package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/davidhsv/tail-agent-browser/internal/execx"
)

const (
	defaultTailcatBinary      = "tailcat"
	defaultStartupTimeout     = 30 * time.Second
	defaultStopTimeout        = 2 * time.Second
	tailcatCurlPrefix         = "tailcat socks curl -s"
	tailcatFallbackCurlPrefix = "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s"
	maxCapturedStderrBytes    = 64 * 1024
	fallbackGraceWindow       = 25 * time.Millisecond
)

var (
	validTailcatAddrRe = regexp.MustCompile(`^tc[A-Za-z0-9_-]+$`)
	stderrListenRe     = regexp.MustCompile(`listening with .*?:\s*(tc[A-Za-z0-9_-]+)`)
)

var (
	_ Tunnel = (*TailcatTunnel)(nil)
	_ Tunnel = (*LocalTunnel)(nil)
)

// TailcatOptions configures how TailcatTunnel spawns and shuts down tailcat.
type TailcatOptions struct {
	Binary         string
	StartupTimeout time.Duration
	StopTimeout    time.Duration
}

// TailcatTunnel exposes a local TCP address over an ephemeral tailcat tunnel.
type TailcatTunnel struct {
	exec execx.Executor
	opts TailcatOptions

	mu       sync.Mutex
	starting bool
	rp       *runningProc
}

type runningProc struct {
	proc     execx.Process
	waitDone chan struct{}
	waitErr  error
}

type tailcatJSONLine struct {
	ListenAddr string `json:"listenAddr"`
}

// NewTailcatTunnel creates a TailcatTunnel using the given executor and options.
func NewTailcatTunnel(exec execx.Executor, opts TailcatOptions) *TailcatTunnel {
	if exec == nil {
		exec = execx.NewOSExecutor()
	}
	if opts.Binary == "" {
		opts.Binary = defaultTailcatBinary
	}
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = defaultStopTimeout
	}
	return &TailcatTunnel{
		exec: exec,
		opts: opts,
	}
}

// Start spawns tailcat, waits for the ephemeral tc... listen address, and keeps
// draining stdout/stderr in the background until the process exits.
func (t *TailcatTunnel) Start(ctx context.Context, localAddr string) (Endpoint, error) {
	localAddr = strings.TrimSpace(localAddr)
	if localAddr == "" {
		return Endpoint{}, errors.New("local address must not be empty")
	}
	if err := ctx.Err(); err != nil {
		return Endpoint{}, fmt.Errorf("start tailcat tunnel: %w", err)
	}

	t.mu.Lock()
	if t.rp != nil || t.starting {
		t.mu.Unlock()
		return Endpoint{}, errors.New("tailcat tunnel already started")
	}
	t.starting = true
	t.mu.Unlock()

	args := []string{"--json", "serve", "--key=new", "80:" + localAddr}
	proc, err := t.exec.Start(context.Background(), t.opts.Binary, args, nil)
	if err != nil {
		t.mu.Lock()
		t.starting = false
		t.mu.Unlock()
		return Endpoint{}, fmt.Errorf("start %s: %w", t.opts.Binary, err)
	}

	rp := &runningProc{
		proc:     proc,
		waitDone: make(chan struct{}),
	}
	t.mu.Lock()
	t.rp = rp
	t.mu.Unlock()

	startupDone := make(chan struct{})
	defer close(startupDone)

	stdoutAddrCh := make(chan string, 1)
	stderrAddrCh := make(chan string, 1)
	stdoutDone := make(chan struct{})
	stderrBuf := newCappedBuffer(maxCapturedStderrBytes)

	var pipesWG sync.WaitGroup

	if stdout := proc.Stdout(); stdout != nil {
		pipesWG.Add(1)
		go func() {
			defer pipesWG.Done()
			defer close(stdoutDone)
			drainStdout(stdout, startupDone, stdoutAddrCh)
		}()
	} else {
		close(stdoutDone)
	}

	if stderr := proc.Stderr(); stderr != nil {
		pipesWG.Add(1)
		go func() {
			defer pipesWG.Done()
			drainStderr(stderr, startupDone, stderrAddrCh, stderrBuf)
		}()
	}

	go func() {
		pipesWG.Wait()
		rp.waitErr = proc.Wait()
		close(rp.waitDone)
	}()

	startupTimer := time.NewTimer(t.opts.StartupTimeout)
	defer startupTimer.Stop()

	var (
		fallbackAddr  string
		fallbackTimer *time.Timer
		fallbackC     <-chan time.Time
	)
	defer func() {
		if fallbackTimer != nil {
			fallbackTimer.Stop()
		}
	}()

	var addr string
	for addr == "" {
		select {
		case a := <-stdoutAddrCh:
			addr = a
		case a := <-stderrAddrCh:
			if fallbackAddr == "" {
				fallbackAddr = a
				select {
				case <-stdoutDone:
					addr = fallbackAddr
				default:
					fallbackTimer = time.NewTimer(fallbackGraceWindow)
					fallbackC = fallbackTimer.C
				}
			}
		case <-stdoutDone:
			stdoutDone = nil
			if fallbackAddr != "" {
				addr = fallbackAddr
			}
		case <-fallbackC:
			fallbackC = nil
			if fallbackAddr != "" {
				addr = fallbackAddr
			}
		case <-rp.waitDone:
			t.clearRunning(rp)
			return Endpoint{}, formatPrematureExitErr(rp.waitErr, stderrBuf.String())
		case <-startupTimer.C:
			if fallbackAddr != "" {
				addr = fallbackAddr
				break
			}
			_ = t.stopAndClear(rp)
			return Endpoint{}, formatStartupTimeoutErr(t.opts.StartupTimeout, stderrBuf.String())
		case <-ctx.Done():
			_ = t.stopAndClear(rp)
			return Endpoint{}, formatContextErr(ctx.Err(), stderrBuf.String())
		}
	}

	// Ensure the process did not exit right as the address was parsed.
	select {
	case <-rp.waitDone:
		t.clearRunning(rp)
		return Endpoint{}, formatPrematureExitErr(rp.waitErr, stderrBuf.String())
	default:
	}

	t.mu.Lock()
	t.starting = false
	stillActive := t.rp == rp
	t.mu.Unlock()
	if !stillActive {
		return Endpoint{}, errors.New("tailcat tunnel closed during startup")
	}

	return Endpoint{
		Address:            addr,
		BaseURL:            "http://" + addr,
		CurlPrefix:         tailcatCurlPrefix,
		FallbackCurlPrefix: tailcatFallbackCurlPrefix,
	}, nil
}

// Close gracefully interrupts tailcat, waits up to StopTimeout, and kills it if
// still running. Close is idempotent and safe for concurrent use.
func (t *TailcatTunnel) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	rp := t.rp
	if rp == nil {
		return nil
	}
	err := t.stopRunningLocked(rp)
	t.rp = nil
	return err
}

func (t *TailcatTunnel) stopAndClear(rp *runningProc) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.starting = false
	if t.rp != rp {
		return nil
	}
	err := t.stopRunningLocked(rp)
	t.rp = nil
	return err
}

func (t *TailcatTunnel) clearRunning(rp *runningProc) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.starting = false
	if t.rp == rp {
		t.rp = nil
	}
}

func (t *TailcatTunnel) stopRunningLocked(rp *runningProc) error {
	select {
	case <-rp.waitDone:
		return nil
	default:
	}

	if err := rp.proc.SignalInterrupt(); err == nil {
		timer := time.NewTimer(t.opts.StopTimeout)
		select {
		case <-rp.waitDone:
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}

	// Re-check before escalating to Kill in case the process exited concurrently.
	select {
	case <-rp.waitDone:
		return nil
	default:
	}

	killErr := rp.proc.Kill()
	if killErr != nil {
		timer := time.NewTimer(t.opts.StopTimeout)
		defer timer.Stop()
		select {
		case <-rp.waitDone:
			return nil
		case <-timer.C:
			return fmt.Errorf("kill tailcat process: %w", killErr)
		}
	}

	<-rp.waitDone
	return nil
}

func drainStdout(r io.Reader, startupDone <-chan struct{}, addrCh chan<- string) {
	br := bufio.NewReader(r)
	found := false
	for {
		if found {
			_, _ = io.Copy(io.Discard, br)
			return
		}
		select {
		case <-startupDone:
			_, _ = io.Copy(io.Discard, br)
			return
		default:
		}

		line, err := br.ReadString('\n')
		if len(line) > 0 {
			if addr, ok := parseTailcatJSONAddr(line); ok {
				select {
				case addrCh <- addr:
				default:
				}
				found = true
			}
		}
		if err != nil {
			return
		}
	}
}

func drainStderr(r io.Reader, startupDone <-chan struct{}, addrCh chan<- string, captured *cappedBuffer) {
	br := bufio.NewReader(r)
	sentAddr := false
	for {
		select {
		case <-startupDone:
			_, _ = io.Copy(io.Discard, br)
			return
		default:
		}

		line, err := br.ReadString('\n')
		if len(line) > 0 {
			captured.WriteString(line)
			if !sentAddr {
				if addr, ok := parseTailcatStderrAddr(line); ok {
					select {
					case addrCh <- addr:
					default:
					}
					sentAddr = true
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func parseTailcatJSONAddr(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "{") {
		return "", false
	}
	var msg tailcatJSONLine
	if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
		return "", false
	}
	addr := strings.TrimSpace(msg.ListenAddr)
	if !validTailcatAddrRe.MatchString(addr) {
		return "", false
	}
	return addr, true
}

func parseTailcatStderrAddr(line string) (string, bool) {
	matches := stderrListenRe.FindStringSubmatch(line)
	if len(matches) < 2 {
		return "", false
	}
	addr := strings.TrimSpace(matches[1])
	if !validTailcatAddrRe.MatchString(addr) {
		return "", false
	}
	return addr, true
}

func formatPrematureExitErr(waitErr error, stderr string) error {
	details := strings.TrimSpace(stderr)
	switch {
	case waitErr != nil && details != "":
		return fmt.Errorf("tailcat exited before emitting an address (%w): %s", waitErr, details)
	case waitErr != nil:
		return fmt.Errorf("tailcat exited before emitting an address: %w", waitErr)
	case details != "":
		return fmt.Errorf("tailcat exited cleanly before emitting an address: %s", details)
	default:
		return errors.New("tailcat exited before emitting an address")
	}
}

func formatStartupTimeoutErr(timeout time.Duration, stderr string) error {
	details := strings.TrimSpace(stderr)
	if details != "" {
		return fmt.Errorf("timed out after %s waiting for tailcat address (stderr: %s)", timeout, details)
	}
	return fmt.Errorf("timed out after %s waiting for tailcat address", timeout)
}

func formatContextErr(ctxErr error, stderr string) error {
	details := strings.TrimSpace(stderr)
	if details != "" {
		return fmt.Errorf("waiting for tailcat address: %w (stderr: %s)", ctxErr, details)
	}
	return fmt.Errorf("waiting for tailcat address: %w", ctxErr)
}

type cappedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newCappedBuffer(maxBytes int) *cappedBuffer {
	return &cappedBuffer{max: maxBytes}
}

func (b *cappedBuffer) WriteString(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem <= 0 {
		return
	}
	if len(s) > rem {
		s = s[:rem]
	}
	_, _ = b.buf.WriteString(s)
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// LocalTunnel exposes the server directly on its local address without a remote tunnel.
type LocalTunnel struct{}

// NewLocalTunnel creates a LocalTunnel.
func NewLocalTunnel() *LocalTunnel {
	return &LocalTunnel{}
}

// Start validates localAddr and returns a local HTTP Endpoint.
func (LocalTunnel) Start(ctx context.Context, localAddr string) (Endpoint, error) {
	if err := ctx.Err(); err != nil {
		return Endpoint{}, fmt.Errorf("start local tunnel: %w", err)
	}
	localAddr = strings.TrimSpace(localAddr)
	if localAddr == "" {
		return Endpoint{}, errors.New("local address must not be empty")
	}
	return Endpoint{
		Address:    localAddr,
		BaseURL:    "http://" + localAddr,
		CurlPrefix: "curl -s",
	}, nil
}

// Close is a no-op for LocalTunnel.
func (LocalTunnel) Close() error {
	return nil
}
