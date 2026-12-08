package terminal

import (
	"os/exec"
	"testing"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func TestParseColorRepliesPreservesTypeahead(t *testing.T) {
	received := "echo first" + "\x1b]11;rgb:1234/5678/9abc\x1b\\" + "\r\x1b[A" +
		"\x1b]10;rgb:ff/ee/dd\x07" + "\x1b]10;rgb:aa/bb/cc\x07" + "last\r"

	colors, pending := parseColorReplies([]byte(received))
	want := Colors{Foreground: "rgb:ff/ee/dd", Background: "rgb:1234/5678/9abc"}
	if colors != want || string(pending) != "echo first\r\x1b[Alast\r" {
		t.Fatalf("unexpected colors or input: %+v %q", colors, pending)
	}
}

func TestParseColorRepliesAcceptsOnlyCompleteRGBReplies(t *testing.T) {
	keyboardInput := "\x1b]10;rgb:0000/0000/nope\x07" + "\x1b[A" + "\x1b]11;rgb:1/2/3"
	received := "\x1b]10;rgb:0/1/2\x07" + keyboardInput

	colors, pending := parseColorReplies([]byte(received))
	if colors.complete() || colors.Foreground != "rgb:0/1/2" || string(pending) != keyboardInput {
		t.Fatalf("unexpected colors or input: %+v %q", colors, pending)
	}
}

func TestRunSystemThemeLeavesTheTerminalAlone(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	t.Cleanup(func() { _ = slave.Close() })
	command := exec.CommandContext(t.Context(), "sh", "-c", "printf 'shell output'")
	command.Stdin, command.Stdout = slave, slave
	if err := Run(t.Context(), command, Colors{}); err != nil {
		t.Fatal(err)
	}

	fd := int(master.Fd())
	if ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 1000); err != nil || ready != 1 {
		t.Fatalf("terminal did not receive shell output: %v", err)
	}
	var output [256]byte
	count, err := unix.Read(fd, output[:])
	if err != nil || string(output[:count]) != "shell output" {
		t.Fatalf("unexpected terminal output: %s (%v)", output[:max(0, count)], err)
	}
}
