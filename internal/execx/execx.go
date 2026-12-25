package execx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
)

// CmdResult holds the captured output and exit status of a completed command.
type CmdResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Process represents a running subprocess whose streams and lifecycle can be managed.
type Process interface {
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	Wait() error
	Kill() error
	SignalInterrupt() error
}

// Executor abstracts external command lookup and execution for testability.
type Executor interface {
	LookPath(file string) (string, error)
	Run(ctx context.Context, name string, args []string, env []string) (CmdResult, error)
	Start(ctx context.Context, name string, args []string, env []string) (Process, error)
}

// OSExecutor executes commands using the host operating system via os/exec.
type OSExecutor struct{}

// NewOSExecutor returns a new OSExecutor.
func NewOSExecutor() *OSExecutor {
	return &OSExecutor{}
}

var (
	_ Executor = (*OSExecutor)(nil)
	_ Process  = (*osProcess)(nil)
)

// LookPath searches for an executable named file in the directories named by PATH.
func (OSExecutor) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

// Run executes a command to completion, capturing its stdout, stderr, and exit code.
func (OSExecutor) Run(ctx context.Context, name string, args []string, env []string) (CmdResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := CmdResult{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, err
	}

	return res, nil
}

// Start launches a command in the background with readable stdout and stderr pipes.
func (OSExecutor) Start(ctx context.Context, name string, args []string, env []string) (Process, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	return &osProcess{
		cmd:    cmd,
		stdout: stdout,
		stderr: stderr,
	}, nil
}

type osProcess struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func (p *osProcess) Stdout() io.ReadCloser {
	return p.stdout
}

func (p *osProcess) Stderr() io.ReadCloser {
	return p.stderr
}

func (p *osProcess) Wait() error {
	return p.cmd.Wait()
}

func (p *osProcess) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	err := p.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func (p *osProcess) SignalInterrupt() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	err := p.cmd.Process.Signal(os.Interrupt)
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
