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
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	foregroundQuery   = "\x1b]10;?\x1b\\"
	backgroundQuery   = "\x1b]11;?\x1b\\"
	colorQuery        = foregroundQuery + backgroundQuery
	colorQueryTimeout = 150 * time.Millisecond
	colorQueryLimit   = 4096
)

// PaletteSize is the number of ANSI colors a named theme can set.
const PaletteSize = 16

var rgbColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Colors contains the dynamic colors and optional ANSI palette of a named VM theme.
// A zero Palette leaves the indexed colors alone. A zero Colors leaves all colors alone.
type Colors struct {
	Foreground string
	Background string
	Palette    [PaletteSize]string
}

// Run starts command with its configured streams. On a real terminal, a named theme
// uses the terminal's dynamic colors only when both original colors can be restored.
// It applies the palette only when all 16 original indexed colors can also be restored.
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
	queryPalette := colors.hasPalette(rgbColor)
	replies, pending := queryColors(ctx, fd, output, queryPalette)
	replies.lateUntil = time.Now().Add(lateColorReplyWait)
	if err = term.Restore(fd, saved); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}

	previous := replies.colors
	if previous.complete() {
		if !queryPalette || !previous.hasPalette(rgbReply) {
			colors.Palette = [PaletteSize]string{}
			previous.Palette = [PaletteSize]string{}
		}
		defer func() {
			// A canceled OpenSSH process may not restore its own tty mode.
			_ = term.Restore(fd, saved)
			writeColors(output, previous)
			runtime.KeepAlive(input)
		}()
		writeColors(output, colors)
	}

	if len(pending) != 0 || replies.needsRelay() {
		return runWithInput(ctx, command, input, pending, &replies)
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

func (colors Colors) hasPalette(format *regexp.Regexp) bool {
	for _, color := range colors.Palette {
		if !format.MatchString(color) {
			return false
		}
	}
	return true
}

func writeColors(output *os.File, colors Colors) {
	sequence := fmt.Sprintf("\x1b]10;%s\x1b\\\x1b]11;%s\x1b\\", colors.Foreground, colors.Background)
	if colors.Palette != [PaletteSize]string{} {
		sequence += paletteSequence(colors.Palette)
	}
	_, _ = output.WriteString(sequence)
}

// paletteSequence encodes a complete palette, or queries every index when given the zero value.
func paletteSequence(palette [PaletteSize]string) string {
	var sequence strings.Builder
	for index, color := range palette {
		if color == "" {
			color = "?"
		}
		_, _ = fmt.Fprintf(&sequence, "\x1b]4;%d;%s\x1b\\", index, color)
	}
	return sequence.String()
}

func queryColors(ctx context.Context, fd int, output *os.File, queryPalette bool) (replies colorReplies, pending []byte) {
	request := colorQuery
	if queryPalette {
		request += paletteSequence([PaletteSize]string{})
	}
	written, err := output.WriteString(request)
	replies.requested = colorReplyMask(strings.Count(request[:written], "\x1b\\"))
	if err != nil {
		return replies, nil
	}

	deadline := time.Now().Add(colorQueryTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}

	var received [colorQueryLimit]byte
	total := 0
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for total < len(received) && ctx.Err() == nil {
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
		count, readErr := unix.Read(fd, received[:len(received)-total])
		if errors.Is(readErr, unix.EINTR) {
			continue
		}
		if readErr != nil || count == 0 {
			break
		}

		total += count
		pending = append(pending, replies.filter(received[:count], true, time.Now())...)
		if replies.outstanding() == 0 {
			pending = append(pending, replies.flushPartial()...)
			break
		}
	}
	return replies, pending
}
