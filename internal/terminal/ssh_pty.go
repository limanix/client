package terminal

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// runWithInput gives OpenSSH a real tty while replaying typeahead or waiting for color replies.
func runWithInput(ctx context.Context, command *exec.Cmd, input *os.File, pending []byte, replies *colorReplies) (failure error) {
	master, slave, err := pty.Open()
	if err != nil {
		return err
	}
	defer func() {
		_ = slave.Close()
		_ = master.Close()
	}()

	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	defer signal.Stop(resized)
	if err = pty.InheritSize(input, master); err != nil {
		return err
	}

	inputFD, masterFD := int(input.Fd()), int(master.Fd())
	if err = unix.SetNonblock(masterFD, true); err != nil {
		return err
	}
	outer, err := term.MakeRaw(inputFD)
	if err != nil {
		return err
	}
	defer func() {
		if err := term.Restore(inputFD, outer); failure == nil {
			failure = err
		}
		runtime.KeepAlive(input)
	}()

	// OpenSSH uses these modes to configure the remote PTY before making its own stdin raw.
	if err = term.Restore(int(slave.Fd()), outer); err != nil {
		return err
	}
	raw, err := term.GetState(inputFD)
	if err != nil {
		return err
	}

	output := command.Stdout
	if diagnostics, ok := command.Stderr.(*os.File); ok && diagnostics != nil && sameTerminal(input, diagnostics) {
		command.Stderr = slave
	}
	command.Stdin = slave
	command.Stdout = slave
	attrs := syscall.SysProcAttr{}
	if command.SysProcAttr != nil {
		attrs = *command.SysProcAttr
	}
	attrs.Setsid = true
	attrs.Setctty = true
	attrs.Ctty = 0
	command.SysProcAttr = &attrs
	if err = command.Start(); err != nil {
		return err
	}
	_ = slave.Close()

	waited := make(chan error, 1)
	go func() { waited <- command.Wait() }()
	relay := sshPTY{inputFD: inputFD, masterFD: masterFD, output: output, outer: outer}
	return relay.run(ctx, command.Process, *outer == *raw, pending, replies, resized, waited)
}

type sshPTY struct {
	inputFD  int
	masterFD int
	output   io.Writer
	outer    *term.State
}

func (relay sshPTY) run(ctx context.Context, process *os.Process, ready bool, pending []byte, replies *colorReplies, resized <-chan os.Signal, waited <-chan error) error {
	poll := []unix.PollFd{{Fd: int32(relay.masterFD)}, {Fd: int32(relay.inputFD)}}
	inputBuffer := make([]byte, 4096)
	outputBuffer := make([]byte, 16384)

	for {
		select {
		case result := <-waited:
			// The child can exit before its last output has been read.
			return relay.finish(outputBuffer, result)
		case <-ctx.Done():
			_ = process.Kill()
			return relay.finish(outputBuffer, <-waited)
		default:
		}
		select {
		case <-resized:
			if size, err := unix.IoctlGetWinsize(relay.inputFD, unix.TIOCGWINSZ); err == nil {
				_ = unix.IoctlSetWinsize(relay.masterFD, unix.TIOCSWINSZ, size)
			}
		default:
		}

		// Wait for SSH to enter raw mode so the slave does not echo or interpret replayed keys.
		if !ready {
			if state, err := term.GetState(relay.masterFD); err == nil {
				ready = *state != *relay.outer
			}
		}
		poll[0].Events = unix.POLLIN
		poll[1].Events = 0
		if ready && len(pending) != 0 {
			poll[0].Events |= unix.POLLOUT
		} else if ready {
			poll[1].Events = unix.POLLIN
		}
		if _, err := unix.Poll(poll, 50); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return stopPTY(process, waited, err)
		}

		if poll[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
			_, err := relay.copyOutput(outputBuffer)
			if errors.Is(err, io.EOF) {
				return <-waited
			}
			if err != nil {
				return stopPTY(process, waited, err)
			}
		}
		if poll[0].Revents&unix.POLLOUT != 0 && len(pending) != 0 {
			n, err := unix.Write(relay.masterFD, pending)
			switch {
			case err == nil:
				pending = pending[n:]
			case errors.Is(err, unix.EIO):
				return relay.finish(outputBuffer, <-waited)
			case !retryPTY(err):
				return stopPTY(process, waited, err)
			}
		}
		if poll[1].Events != 0 && poll[1].Revents != 0 {
			n, err := unix.Read(relay.inputFD, inputBuffer)
			if err == nil && n > 0 {
				pending = replies.filter(inputBuffer[:n], false, time.Now())
			} else if !retryPTY(err) {
				_ = process.Signal(syscall.SIGHUP)
				return relay.finish(outputBuffer, <-waited)
			}
		}
		if ready && len(pending) == 0 {
			pending = replies.flushExpired(time.Now())
		}
	}
}

func retryPTY(err error) bool {
	return errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR)
}

func (relay sshPTY) copyOutput(buffer []byte) (int, error) {
	n, err := unix.Read(relay.masterFD, buffer)
	switch {
	case err == nil && n > 0:
		written, err := relay.output.Write(buffer[:n])
		if err == nil && written != n {
			err = io.ErrShortWrite
		}
		return n, err
	case err == nil, errors.Is(err, unix.EIO):
		return 0, io.EOF
	case retryPTY(err):
		return 0, nil
	default:
		return 0, err
	}
}

func (relay sshPTY) finish(buffer []byte, result error) error {
	for {
		n, err := relay.copyOutput(buffer)
		if n > 0 && err == nil {
			continue
		}
		if result == nil && !errors.Is(err, io.EOF) {
			return err
		}
		return result
	}
}

func stopPTY(process *os.Process, waited <-chan error, failure error) error {
	_ = process.Kill()
	if err := <-waited; failure == nil {
		return err
	}
	return failure
}
