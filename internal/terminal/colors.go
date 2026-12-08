// Package terminal applies a catalog theme for the lifetime of a local SSH session.
package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	colorQuery        = "\x1b]10;?\x1b\\\x1b]11;?\x1b\\"
	colorQueryTimeout = 150 * time.Millisecond
	colorQueryLimit   = 4096
)

var (
	rgbColor   = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	colorReply = regexp.MustCompile(`\x1b\](10|11);(rgb:[0-9a-fA-F]{1,4}/[0-9a-fA-F]{1,4}/[0-9a-fA-F]{1,4})(?:\x07|\x1b\\)`)
)

// Colors contains the default foreground and background of a named VM theme.
// The zero value leaves the terminal's colors alone.
type Colors struct {
	Foreground string
	Background string
}

// Run starts command with its configured streams. On a real terminal, a named theme
// uses the terminal's dynamic colors only when both original colors can be restored.
func Run(ctx context.Context, command *exec.Cmd, colors Colors) error {
	input, inputIsFile := command.Stdin.(*os.File)
	output, outputIsFile := command.Stdout.(*os.File)
	terminalType := os.Getenv("TERM")
	if !inputIsFile || !outputIsFile || input == nil || output == nil || terminalType == "" || terminalType == "dumb" ||
		!rgbColor.MatchString(colors.Foreground) || !rgbColor.MatchString(colors.Background) ||
		!sameTerminal(input, output) {
		return command.Run()
	}

	fd := int(input.Fd())
	saved, err := term.MakeRaw(fd)
	if err != nil {
		return command.Run()
	}
	previous, pending := queryColors(ctx, fd, output)
	if err = term.Restore(fd, saved); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}

	if previous.complete() {
		defer func() {
			// A canceled OpenSSH process may not restore its own tty mode.
			_ = term.Restore(fd, saved)
			writeColors(output, previous)
			runtime.KeepAlive(input)
		}()
		writeColors(output, colors)
	}

	if len(pending) != 0 {
		return runWithInput(ctx, command, input, pending)
	}

	return command.Run()
}

func sameTerminal(input, output *os.File) bool {
	if !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(output.Fd())) {
		return false
	}
	inputInfo, inputErr := input.Stat()
	outputInfo, outputErr := output.Stat()
	return inputErr == nil && outputErr == nil && os.SameFile(inputInfo, outputInfo)
}

func (colors Colors) complete() bool {
	return colors.Foreground != "" && colors.Background != ""
}

func writeColors(output *os.File, colors Colors) {
	_, _ = fmt.Fprintf(output, "\x1b]10;%s\x1b\\\x1b]11;%s\x1b\\", colors.Foreground, colors.Background)
}

func queryColors(ctx context.Context, fd int, output *os.File) (colors Colors, pending []byte) {
	if _, err := output.WriteString(colorQuery); err != nil {
		return Colors{}, nil
	}

	deadline := time.Now().Add(colorQueryTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}

	var received [colorQueryLimit]byte
	length := 0
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for length < len(received) && ctx.Err() == nil {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		count, pollErr := unix.Poll(poll, int(remaining.Milliseconds())+1)
		if errors.Is(pollErr, unix.EINTR) {
			continue
		}
		if pollErr != nil || count == 0 || poll[0].Revents&unix.POLLIN == 0 {
			break
		}
		count, readErr := unix.Read(fd, received[length:])
		if errors.Is(readErr, unix.EINTR) {
			continue
		}
		if readErr != nil || count == 0 {
			break
		}

		length += count
		colors, pending = parseColorReplies(received[:length])
		if colors.complete() {
			break
		}
	}
	return colors, pending
}

// parseColorReplies removes only matching replies. Other bytes, including keys
// received between replies, belong to SSH and must remain in order.
func parseColorReplies(received []byte) (colors Colors, pending []byte) {
	end := 0
	for _, match := range colorReply.FindAllSubmatchIndex(received, -1) {
		pending = append(pending, received[end:match[0]]...)
		end = match[1]
		value := string(received[match[4]:match[5]])
		switch string(received[match[2]:match[3]]) {
		case "10":
			if colors.Foreground == "" {
				colors.Foreground = value
			}
		case "11":
			if colors.Background == "" {
				colors.Background = value
			}
		}
	}
	return colors, append(pending, received[end:]...)
}
