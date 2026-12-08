package terminal

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func parseColorReplies(received []byte, palette bool) (Colors, []byte) {
	replies := colorReplies{requested: foregroundBit | backgroundBit}
	if palette {
		replies.requested |= paletteBits
	}
	keys := replies.filter(received, true, time.Now())
	return replies.colors, append(keys, replies.flushPartial()...)
}

func TestParseColorRepliesPreservesTypeahead(t *testing.T) {
	received := "echo first" + "\x1b]11;rgb:1234/5678/9abc\x1b\\" + "\r\x1b[A" +
		"\x1b]10;rgb:ff/ee/dd\x07" + "\x1b]10;rgb:aa/bb/cc\x07" + "last\r"

	colors, pending := parseColorReplies([]byte(received), false)
	want := Colors{Foreground: "rgb:ff/ee/dd", Background: "rgb:1234/5678/9abc"}
	if colors != want || string(pending) != "echo first\r\x1b[Alast\r" {
		t.Fatalf("unexpected colors or input: %+v %q", colors, pending)
	}
}

func TestParseColorRepliesAcceptsOnlyCompleteRGBReplies(t *testing.T) {
	keyboardInput := "\x1b]10;rgb:0000/0000/nope\x07" + "\x1b[A" + "\x1b]11;rgb:1/2/3"
	received := "\x1b]10;rgb:0/1/2\x07" + keyboardInput

	colors, pending := parseColorReplies([]byte(received), false)
	if colors.complete() || colors.Foreground != "rgb:0/1/2" || string(pending) != keyboardInput {
		t.Fatalf("unexpected colors or input: %+v %q", colors, pending)
	}
}

func TestParsePaletteRepliesPreservesUnmatchedInput(t *testing.T) {
	grouped := "\x1b]4;15;rgb:aa/bb/cc;2;rgb:11/22/33\x07"
	malformed := "\x1b]4;9;rgb:ab/cd/ef;16;rgb:00/11/22\x07"
	keyboard := "\r\x1b[A"
	received := grouped + keyboard + malformed + "\x1b]4;2;rgb:ff/ff/ff\x1b\\" +
		"\x1b]11;rgb:1234/5678/9abc\x1b\\" + "\x1b]4;0;rgb:1/2/3\x1b\\"
	colors, pending := parseColorReplies([]byte(received), true)
	var palette [PaletteSize]string
	palette[0], palette[2], palette[15] = "rgb:1/2/3", "rgb:11/22/33", "rgb:aa/bb/cc"
	if colors.Palette != palette || colors.Background != "rgb:1234/5678/9abc" || string(pending) != keyboard+malformed {
		t.Fatalf("unexpected colors or input: %+v %q", colors, pending)
	}
	colors, pending = parseColorReplies([]byte(grouped+keyboard), false)
	if colors != (Colors{}) || string(pending) != grouped+keyboard {
		t.Fatalf("unqueried palette reply consumed: %+v %q", colors, pending)
	}
}

func TestColorRepliesReleaseTruncatedInputAndLaterReports(t *testing.T) {
	now := time.Unix(0, 0)
	replies := colorReplies{requested: foregroundBit | backgroundBit | paletteBits, lateUntil: now.Add(lateColorReplyWait)}
	const truncated = "\x1b]4;2;rgb:ab/"
	if got := replies.filter([]byte(truncated), false, now); len(got) != 0 {
		t.Fatalf("partial reply released early: %q", got)
	}
	if got := replies.flushExpired(now.Add(colorReplyFragmentWait - time.Nanosecond)); len(got) != 0 {
		t.Fatalf("partial reply released before fragment deadline: %q", got)
	}
	if got := replies.flushExpired(now.Add(colorReplyFragmentWait)); string(got) != truncated {
		t.Fatalf("truncated input lost: got %q, want %q", got, truncated)
	}

	const report = "\x1b]4;2;rgb:ab/cd/ef\x1b\\"
	if got := replies.filter([]byte(report), false, replies.lateUntil); string(got) != report {
		t.Fatalf("later application reply filtered: got %q, want %q", got, report)
	}
}

func TestRunRestoresPaletteAfterShell(t *testing.T) {
	const (
		setForeground = "\x1b]10;#112233\x1b\\"
		setBackground = "\x1b]11;#445566\x1b\\"
		restore       = "\x1b]10;rgb:ace/bdf/ef0\x1b\\\x1b]11;rgb:01/23/45\x1b\\"
	)
	t.Setenv("TERM", "xterm-256color")
	for _, test := range []struct {
		name    string
		palette bool
		replies int
	}{
		{name: "complete palette", palette: true, replies: PaletteSize},
		{name: "missing slot", palette: true, replies: PaletteSize - 1},
		{name: "older generation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = master.Close() })
			t.Cleanup(func() { _ = slave.Close() })

			colors := Colors{Foreground: "#112233", Background: "#445566"}
			query, set := colorQuery, setForeground+setBackground
			replies := "\x1b]11;rgb:01/23/45\x07\x1b]10;rgb:ace/bdf/ef0\x1b\\"
			restoreColors := restore
			if test.palette {
				var setPalette, savedPalette string
				for index := range colors.Palette {
					colors.Palette[index] = fmt.Sprintf("#1234%02x", index)
					query += fmt.Sprintf("\x1b]4;%d;?\x1b\\", index)
					setPalette += fmt.Sprintf("\x1b]4;%d;#1234%02x\x1b\\", index, index)
					savedPalette += fmt.Sprintf("\x1b]4;%d;rgb:abcd/bcde/%04x\x1b\\", index, index)
				}
				for index := test.replies - 1; index >= 0; index-- {
					replies += fmt.Sprintf("\x1b]4;%d;rgb:abcd/bcde/%04x\x07", index, index)
				}
				if test.replies == PaletteSize {
					set += setPalette
					restoreColors += savedPalette
				}
			}
			want := set + "shell output" + restoreColors

			command := exec.CommandContext(t.Context(), "sh", "-c", "printf 'shell output'")
			command.Stdin, command.Stdout = slave, slave
			done := make(chan error, 1)
			go func() { done <- Run(t.Context(), command, colors) }()
			fd := int(master.Fd())
			if got := readColorTestOutput(t, fd, len(query)); got != query {
				t.Fatalf("query: %q, want %q", got, query)
			}
			if _, err := io.WriteString(master, replies); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := readColorTestOutput(t, fd, len(want)); got != want {
				t.Fatalf("terminal output: %q, want %q", got, want)
			}
		})
	}
}

func TestRunUsesRelayOnlyForInputOrPartialReplies(t *testing.T) {
	const helper = "LIMANIX_TEST_ORIGINAL_TTY"
	if original := os.Getenv(helper); original != "" {
		want, err := os.Stat(original)
		if err != nil {
			t.Fatal(err)
		}
		wantOriginal := os.Getenv(helper+"_INHERITED") == "true"
		for _, file := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
			info, err := file.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if same := os.SameFile(want, info); same != wantOriginal {
				t.Fatalf("original TTY inherited on %s: got %t, want %t", file.Name(), same, wantOriginal)
			}
		}
		os.Exit(0)
	}

	const (
		foregroundReply = "\x1b]10;rgb:1/2/3\x1b\\"
		backgroundReply = "\x1b]11;rgb:4/5/6\x07"
		paletteReply    = "\x1b]4;4;rgb:a/b/c\x1b\\"
	)
	t.Setenv("TERM", "xterm-ghostty")
	for _, test := range []struct {
		name     string
		palette  bool
		replies  string
		original bool
	}{
		{name: "legacy silent terminal", original: true},
		{name: "silent terminal", palette: true, original: true},
		{name: "foreground and background only", palette: true, replies: foregroundReply + backgroundReply, original: true},
		{name: "incomplete dynamic colors", palette: true, replies: foregroundReply},
		{name: "incomplete indexed colors", palette: true, replies: foregroundReply + backgroundReply + paletteReply},
		{name: "already consumed input", replies: "keys" + foregroundReply + backgroundReply},
	} {
		t.Run(test.name, func(t *testing.T) {
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = master.Close() })
			t.Cleanup(func() { _ = slave.Close() })

			colors := Colors{Foreground: "#112233", Background: "#445566"}
			query := colorQuery
			if test.palette {
				for i := range colors.Palette {
					colors.Palette[i] = "#123456"
				}
				query += paletteSequence([PaletteSize]string{})
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunUsesRelayOnlyForInputOrPartialReplies$")
			command.Stdin, command.Stdout, command.Stderr = slave, slave, slave
			command.Env = append(os.Environ(), helper+"="+slave.Name(), fmt.Sprintf("%s_INHERITED=%t", helper, test.original))
			done := make(chan error, 1)
			go func() { done <- Run(ctx, command, colors) }()

			fd := int(master.Fd())
			if got := readColorTestOutput(t, fd, len(query)); got != query {
				t.Fatalf("query: %q, want %q", got, query)
			}
			if _, err := io.WriteString(master, test.replies); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("TTY identity check failed: %v\n%s", err, readColorTestOutput(t, fd, 1))
			}
		})
	}
}

func TestRunFiltersDelayedColorRepliesFromSSHInput(t *testing.T) {
	const (
		helper = "LIMANIX_TEST_COLOR_REPLIES_HELPER"
		first  = "early\r\x1b[A"
		second = "\x1b"
		last   = "\x1b]10;rgb:aaaa/bbbb/cccc\x1b\\late\r"
	)
	if os.Getenv(helper) == "1" {
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprint(os.Stdout, "ready"); err != nil {
			t.Fatal(err)
		}
		for _, length := range []int{len(first), len(second), len(last)} {
			keys := make([]byte, length)
			if _, err := io.ReadFull(os.Stdin, keys); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(os.Stdout, "%x", keys); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(0)
	}

	t.Setenv("TERM", "xterm-ghostty")
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	t.Cleanup(func() { _ = slave.Close() })
	colors := Colors{Foreground: "#112233", Background: "#445566"}
	for i := range colors.Palette {
		colors.Palette[i] = "#123456"
	}

	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunFiltersDelayedColorRepliesFromSSHInput$")
	command.Stdin, command.Stdout = slave, slave
	command.Env = append(os.Environ(), helper+"=1")
	done := make(chan error, 1)
	go func() { done <- Run(t.Context(), command, colors) }()

	checkOutput := func(want string) {
		t.Helper()
		if got := readColorTestOutput(t, int(master.Fd()), len(want)); got != want {
			t.Fatalf("terminal output: %q, want %q", got, want)
		}
	}
	sendInput := func(s string) {
		t.Helper()
		if _, err := io.WriteString(master, s); err != nil {
			t.Fatal(err)
		}
	}
	checkOutput(colorQuery + paletteSequence([PaletteSize]string{}))
	sendInput("\x1b]11;rgb:01/23/")
	// The SSH child starts only after the probe times out, with a fragmented OSC 11 reply pending.
	checkOutput("ready")
	sendInput("45\x07" + first + "\x1b]4;12;rgb:1234/")
	checkOutput(fmt.Sprintf("%x", first))
	// Split another reply between reads, including the two-byte ST terminator.
	sendInput("5678/9abc\x1b")
	sendInput("\\\x1b]10;rgb:ace/bdf/ef0\x1b\\" + second)
	checkOutput(fmt.Sprintf("%x", second))
	sendInput(last)
	checkOutput(fmt.Sprintf("%x", last))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func readColorTestOutput(t *testing.T, fd, length int) string {
	t.Helper()
	var output strings.Builder
	var buffer [1024]byte
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for deadline := time.Now().Add(time.Second); output.Len() < length; {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		ready, err := unix.Poll(poll, int(remaining.Milliseconds())+1)
		if err == unix.EINTR {
			continue
		}
		if err != nil || ready != 1 {
			t.Fatalf("terminal did not receive expected output: %q (%v)", output.String(), err)
		}
		count, err := unix.Read(fd, buffer[:])
		if err != nil || count == 0 {
			t.Fatalf("read terminal output: %q (%v)", output.String(), err)
		}
		output.Write(buffer[:count])
	}
	return output.String()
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
