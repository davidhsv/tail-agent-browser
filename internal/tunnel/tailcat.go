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
	defaultTailcatBinary        = "tailcat"
	defaultStartupTimeout       = 30 * time.Second
	defaultStopTimeout          = 2 * time.Second
	defaultReconnectBaseBackoff = 2 * time.Second
	defaultReconnectMaxBackoff  = 30 * time.Second
	tailcatCurlPrefix           = "tailcat socks curl -s"
	tailcatFallbackCurlPrefix   = "go run github.com/tailscale/tailcat/cmd/tailcat@latest socks curl -s"
	maxCapturedStderrBytes      = 64 * 1024
	fallbackGraceWindow         = 25 * time.Millisecond
)

var (
	validTailcatAddrRe = regexp.MustCompile(`^tc[A-Za-z0-9_-]+$`)
	stderrListenRe     = regexp.MustCompile(`listening with .*?:\s*(tc[A-Za-z0-9_-]+)`)
)

var (
	_ Tunnel         = (*TailcatTunnel)(nil)
	_ HealthReporter = (*TailcatTunnel)(nil)
	_ Tunnel         = (*LocalTunnel)(nil)
	_ HealthReporter = (*LocalTunnel)(nil)
)

// TailcatOptions configures how TailcatTunnel spawns, supervises, and shuts down tailcat.
type TailcatOptions struct {
	Binary               string
	Key                  string
	StartupTimeout       time.Duration
	StopTimeout          time.Duration
	AutoReconnect        bool
	ReconnectBaseBackoff time.Duration
	ReconnectMaxBackoff  time.Duration
	OnReconnect          func(Endpoint)
	OnEvent              func(msg string)
}

// TailcatTunnel exposes a local TCP address over a tailcat tunnel.
type TailcatTunnel struct {
	exec execx.Executor
	opts TailcatOptions

	closeMu sync.Mutex

	mu             sync.Mutex
	starting       bool
	active         bool
	status         string
	rp             *runningProc
	stopCh         chan struct{}
	supervisorDone chan struct{}
}

type runningProc struct {
	proc     execx.Process
	waitDone chan struct{}
	waitErr  error

	stopMu sync.Mutex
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
	opts.Key = strings.TrimSpace(opts.Key)
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = defaultStopTimeout
	}
	if opts.ReconnectBaseBackoff <= 0 {
		opts.ReconnectBaseBackoff = defaultReconnectBaseBackoff
	}
	if opts.ReconnectMaxBackoff <= 0 {
		opts.ReconnectMaxBackoff = defaultReconnectMaxBackoff
	}
	if opts.ReconnectMaxBackoff < opts.ReconnectBaseBackoff {
		opts.ReconnectMaxBackoff = opts.ReconnectBaseBackoff
	}
	return &TailcatTunnel{
		exec:   exec,
		opts:   opts,
		status: HealthStopped,
	}
}

// HealthStatus returns the current tunnel health state ("ok", "reconnecting", or "stopped").
func (t *TailcatTunnel) HealthStatus() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.status == "" {
		return HealthStopped
	}
	if t.status == HealthOK && !t.opts.AutoReconnect && t.rp != nil {
		select {
		case <-t.rp.waitDone:
			return HealthStopped
		default:
		}
	}
	return t.status
}

func (t *TailcatTunnel) tailcatArgs(localAddr string) []string {
	keyArg := "new"
	if t.opts.Key != "" {
		keyArg = t.opts.Key
	}
	return []string{"--json", "serve", "--key=" + keyArg, "80:" + localAddr}
}

func (t *TailcatTunnel) emitEvent(msg string) {
	if t.opts.OnEvent != nil {
		t.opts.OnEvent(msg)
	}
}

// Start spawns tailcat, waits for the tc... listen address, and keeps draining
// stdout/stderr in the background until the process exits. When AutoReconnect
// is enabled, Start also launches a supervisor that restarts tailcat on
// unexpected exits.
func (t *TailcatTunnel) Start(ctx context.Context, localAddr string) (Endpoint, error) {
	localAddr = strings.TrimSpace(localAddr)
	if localAddr == "" {
		return Endpoint{}, errors.New("local address must not be empty")
	}
	if err := ctx.Err(); err != nil {
		return Endpoint{}, fmt.Errorf("start tailcat tunnel: %w", err)
	}

	t.mu.Lock()
	if t.active || t.starting {
		t.mu.Unlock()
		return Endpoint{}, errors.New("tailcat tunnel already started")
	}
	stopCh := make(chan struct{})
	t.starting = true
	t.stopCh = stopCh
	t.mu.Unlock()

	rp, ep, err := t.spawnOnce(ctx, localAddr, stopCh)
	if err != nil {
		t.mu.Lock()
		t.starting = false
		if t.stopCh == stopCh {
			t.stopCh = nil
		}
		t.status = HealthStopped
		t.mu.Unlock()
		return Endpoint{}, err
	}

	t.mu.Lock()
	t.starting = false
	closed := false
	select {
	case <-stopCh:
		closed = true
	default:
	}
	if closed || t.rp != rp {
		if t.rp == rp {
			t.rp = nil
		}
		t.active = false
		t.status = HealthStopped
		t.mu.Unlock()
		_ = t.stopProc(rp)
		return Endpoint{}, errors.New("tailcat tunnel closed during startup")
	}

	t.active = true
	t.status = HealthOK
	if t.opts.AutoReconnect {
		supDone := make(chan struct{})
		t.supervisorDone = supDone
		go t.supervise(localAddr, rp, stopCh, supDone)
	}
	t.mu.Unlock()

	return ep, nil
}

func (t *TailcatTunnel) spawnOnce(ctx context.Context, localAddr string, stopCh <-chan struct{}) (*runningProc, Endpoint, error) {
	select {
	case <-stopCh:
		return nil, Endpoint{}, errors.New("tailcat tunnel closed")
	default:
	}

	args := t.tailcatArgs(localAddr)
	proc, err := t.exec.Start(context.Background(), t.opts.Binary, args, nil)
	if err != nil {
		return nil, Endpoint{}, fmt.Errorf("start %s: %w", t.opts.Binary, err)
	}

	rp := &runningProc{
		proc:     proc,
		waitDone: make(chan struct{}),
	}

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

	t.mu.Lock()
	select {
	case <-stopCh:
		t.mu.Unlock()
		_ = t.stopProc(rp)
		return nil, Endpoint{}, errors.New("tailcat tunnel closed")
	default:
		t.rp = rp
		t.mu.Unlock()
	}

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
			return nil, Endpoint{}, formatPrematureExitErr(rp.waitErr, stderrBuf.String())
		case <-startupTimer.C:
			if fallbackAddr != "" {
				addr = fallbackAddr
				break
			}
			_ = t.stopAndClear(rp)
			return nil, Endpoint{}, formatStartupTimeoutErr(t.opts.StartupTimeout, stderrBuf.String())
		case <-ctx.Done():
			_ = t.stopAndClear(rp)
			return nil, Endpoint{}, formatContextErr(ctx.Err(), stderrBuf.String())
		case <-stopCh:
			_ = t.stopAndClear(rp)
			return nil, Endpoint{}, errors.New("tailcat tunnel closed")
		}
	}

	// Ensure the process did not exit or get closed right as the address was parsed.
	select {
	case <-rp.waitDone:
		t.clearRunning(rp)
		return nil, Endpoint{}, formatPrematureExitErr(rp.waitErr, stderrBuf.String())
	case <-stopCh:
		_ = t.stopAndClear(rp)
		return nil, Endpoint{}, errors.New("tailcat tunnel closed")
	default:
	}

	return rp, Endpoint{
		Address:            addr,
		BaseURL:            "http://" + addr,
		CurlPrefix:         tailcatCurlPrefix,
		FallbackCurlPrefix: tailcatFallbackCurlPrefix,
	}, nil
}

func (t *TailcatTunnel) supervise(localAddr string, rp *runningProc, stopCh <-chan struct{}, done chan struct{}) {
	defer close(done)

	backoff := t.opts.ReconnectBaseBackoff
	for {
		select {
		case <-stopCh:
			return
		case <-rp.waitDone:
		}

		// Re-check stopCh in case both channels became ready simultaneously.
		select {
		case <-stopCh:
			return
		default:
		}

		t.mu.Lock()
		if t.rp == rp {
			t.rp = nil
		}
		select {
		case <-stopCh:
			t.mu.Unlock()
			return
		default:
		}
		t.status = HealthReconnecting
		t.mu.Unlock()

		if rp.waitErr != nil {
			t.emitEvent(fmt.Sprintf("tailcat exited unexpectedly (%v); reconnecting in %s", rp.waitErr, backoff))
		} else {
			t.emitEvent(fmt.Sprintf("tailcat exited unexpectedly; reconnecting in %s", backoff))
		}

		for {
			if !waitBackoff(stopCh, backoff) {
				return
			}

			nextRP, ep, err := t.spawnOnce(context.Background(), localAddr, stopCh)
			if err != nil {
				select {
				case <-stopCh:
					return
				default:
				}
				nextBackoff := backoff * 2
				if nextBackoff > t.opts.ReconnectMaxBackoff {
					nextBackoff = t.opts.ReconnectMaxBackoff
				}
				t.emitEvent(fmt.Sprintf("tailcat reconnect failed (%v); retrying in %s", err, nextBackoff))
				backoff = nextBackoff
				continue
			}

			t.mu.Lock()
			select {
			case <-stopCh:
				if t.rp == nextRP {
					t.rp = nil
				}
				t.mu.Unlock()
				_ = t.stopProc(nextRP)
				return
			default:
			}
			t.status = HealthOK
			t.mu.Unlock()

			backoff = t.opts.ReconnectBaseBackoff
			rp = nextRP
			t.emitEvent(fmt.Sprintf("tailcat reconnected: %s", ep.Address))
			if t.opts.OnReconnect != nil {
				t.opts.OnReconnect(ep)
			}
			break
		}
	}
}

func waitBackoff(stopCh <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-stopCh:
		return false
	case <-timer.C:
		return true
	}
}

// Close cancels any auto-reconnect loop, gracefully interrupts tailcat, waits
// up to StopTimeout, kills it if still running, and waits for the supervisor to
// exit. Close is idempotent and safe for concurrent use.
func (t *TailcatTunnel) Close() error {
	t.closeMu.Lock()
	defer t.closeMu.Unlock()

	t.mu.Lock()
	if t.stopCh != nil {
		close(t.stopCh)
		t.stopCh = nil
	}
	rp := t.rp
	t.rp = nil
	t.active = false
	t.status = HealthStopped
	supDone := t.supervisorDone
	t.mu.Unlock()

	err := t.stopProc(rp)

	if supDone != nil {
		<-supDone
		t.mu.Lock()
		if t.supervisorDone == supDone {
			t.supervisorDone = nil
		}
		t.mu.Unlock()
	}

	return err
}

func (t *TailcatTunnel) stopAndClear(rp *runningProc) error {
	t.mu.Lock()
	if t.rp == rp {
		t.rp = nil
	}
	t.mu.Unlock()
	return t.stopProc(rp)
}

func (t *TailcatTunnel) clearRunning(rp *runningProc) {
	t.mu.Lock()
	if t.rp == rp {
		t.rp = nil
	}
	t.mu.Unlock()
}

func (t *TailcatTunnel) stopProc(rp *runningProc) error {
	if rp == nil {
		return nil
	}
	rp.stopMu.Lock()
	defer rp.stopMu.Unlock()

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

// HealthStatus reports that LocalTunnel serves directly on localhost.
func (LocalTunnel) HealthStatus() string {
	return HealthLocal
}
