package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

const (
	ptyTestHelper  = "LIMANIX_TEST_SSH_PTY_HELPER"
	ptyTestPending = "\x03\x1b[A\r"
	ptyTestLive    = "live\r"
)

func TestRunWithInputReplaysKeysAndPreservesTerminal(t *testing.T) {
	master, input, err := pty.Open()
	if err != nil {
		t.Skipf("open test PTY: %v", err)
	}
	t.Cleanup(func() {
		_ = master.Close()
		_ = input.Close()
	})
	if err := pty.Setsize(master, &pty.Winsize{Rows: 24, Cols: 80}); err != nil {
		t.Fatal(err)
	}
	before, err := term.GetState(int(input.Fd()))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output := &ptyTestOutput{ready: make(chan struct{}, 1), resized: make(chan struct{}, 1)}
	var diagnostics bytes.Buffer
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSSHPTYHelper$")
	command.Env = append(os.Environ(), ptyTestHelper+"=1")
	command.Stdin, command.Stdout, command.Stderr = input, output, &diagnostics
	live := make(chan error, 1)
	go func() {
		select {
		case <-output.ready:
		case <-ctx.Done():
			live <- ctx.Err()
			return
		}
		if err := pty.Setsize(master, &pty.Winsize{Rows: 35, Cols: 100}); err != nil {
			live <- err
			return
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
			live <- err
			return
		}
		select {
		case <-output.resized:
		case <-ctx.Done():
			live <- ctx.Err()
			return
		}
		_, err := io.WriteString(master, ptyTestLive)
		live <- err
	}()

	err = runWithInput(ctx, command, input, []byte(ptyTestPending), nil)
	after, stateErr := term.GetState(int(input.Fd()))
	if stateErr != nil || *before != *after {
		t.Fatalf("outer terminal modes not restored: %v", stateErr)
	}
	if liveErr := <-live; liveErr != nil {
		t.Fatalf("send live input: %v, SSH error %v, output %q, diagnostics %q", liveErr, err, output.String(), diagnostics.String())
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 17 {
		t.Fatalf("expected child exit 17: %v, output %q, diagnostics %q", err, output.String(), diagnostics.String())
	}
	if want := fmt.Sprintf("input %x", ptyTestPending+ptyTestLive); !bytes.Contains(output.Bytes(), []byte(want)) {
		t.Fatalf("replayed input out of order: %q, want %q", output.String(), want)
	}
	if diagnostics.String() != "diagnostic\n" {
		t.Fatalf("redirected stderr changed: %q", diagnostics.String())
	}
}

type ptyTestOutput struct {
	bytes.Buffer
	ready   chan struct{}
	resized chan struct{}
}

func (output *ptyTestOutput) Write(data []byte) (int, error) {
	n, err := output.Buffer.Write(data)
	if bytes.Contains(output.Bytes(), []byte("ready\n")) {
		select {
		case output.ready <- struct{}{}:
		default:
		}
	}
	if bytes.Contains(output.Bytes(), []byte("resized\n")) {
		select {
		case output.resized <- struct{}{}:
		default:
		}
	}
	return n, err
}

func TestSSHPTYHelper(t *testing.T) {
	if os.Getenv(ptyTestHelper) != "1" {
		return
	}
	initial, err := pty.GetsizeFull(os.Stdin)
	if err != nil || initial.Rows != 24 || initial.Cols != 80 {
		t.Fatalf("initial terminal size: %+v (%v)", initial, err)
	}
	// SSH does not read interactive keys until the local tty switches to raw mode.
	if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
		t.Fatal(err)
	}
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
		t.Fatal(err)
	}
	<-resized
	size, err := pty.GetsizeFull(os.Stdin)
	if err != nil || size.Rows != 35 || size.Cols != 100 {
		t.Fatalf("updated terminal size: %+v (%v)", size, err)
	}
	if _, err := fmt.Fprintln(os.Stdout, "resized"); err != nil {
		t.Fatal(err)
	}
	keys := make([]byte, len(ptyTestPending)+len(ptyTestLive))
	if _, err := io.ReadFull(os.Stdin, keys); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(os.Stdout, "input %x\n", keys); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(os.Stderr, "diagnostic"); err != nil {
		t.Fatal(err)
	}
	os.Exit(17)
}
