package ui

import (
	"context"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// RunPicker shows p on the terminal out and reads keys from the terminal
// in (raw mode) until p is Done or Aborted, or ctx ends (counts as
// aborted). The terminal is always restored, also on a panic. A
// confirmed picker stays on screen (without cursor), an aborted one is
// erased.
func RunPicker(ctx context.Context, in, out *os.File, p *Picker, color bool) error {
	fd := int(in.Fd())
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return fmt.Errorf("stdin is not a terminal: %w", err)
	}
	raw := *old
	// Like cfmakeraw, but keep output processing (OPOST): Ctrl-C arrives
	// as a byte (no ISIG), no echo, byte by byte.
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
		return fmt.Errorf("cannot set raw mode: %w", err)
	}
	drawn := 0
	defer func() {
		// Deferred calls run during a panic as well.
		unix.IoctlSetTermios(fd, unix.TCSETS, old)
		fmt.Fprint(out, "\x1b[?25h") // show cursor
	}()
	fmt.Fprint(out, "\x1b[?25l") // hide cursor

	draw := func() {
		w, h := 0, 0
		if ws, err := unix.IoctlGetWinsize(int(out.Fd()), unix.TIOCGWINSZ); err == nil {
			w, h = int(ws.Col), int(ws.Row)
		}
		var b strings.Builder
		b.WriteString(clearUp(drawn))
		if !p.Aborted {
			lines := p.Render(w, h, color)
			for _, l := range lines {
				b.WriteString(l + "\n") // OPOST stays on: \n is \r\n
			}
			drawn = len(lines)
		}
		fmt.Fprint(out, b.String())
	}

	// The reader polls, so it stops when the picker is done instead of
	// staying blocked in read: a later prompt on the same terminal gets
	// every byte typed after the picker.
	keys := make(chan []byte)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(keys)
		for {
			select {
			case <-stop:
				return
			default:
			}
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			n, err := unix.Poll(fds, 50)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return
			}
			if n == 0 {
				continue
			}
			buf := make([]byte, 64)
			n, err = unix.Read(fd, buf)
			if err == unix.EINTR || err == unix.EAGAIN {
				continue
			}
			if err != nil || n <= 0 {
				return
			}
			select {
			case keys <- buf[:n]:
			case <-stop:
				return
			}
		}
	}()

	draw()
	for !p.Done && !p.Aborted {
		select {
		case <-ctx.Done():
			p.Aborted = true
		case b, ok := <-keys:
			if !ok {
				p.Aborted = true
				break
			}
			for _, k := range ParseKeys(b) {
				p.Handle(k)
			}
		}
		draw()
	}
	return nil
}

// clearUp moves the cursor up n lines to column 1 and clears to the end
// of the screen, erasing the last drawing.
func clearUp(n int) string {
	if n == 0 {
		return "\r\x1b[J"
	}
	return fmt.Sprintf("\x1b[%dF\x1b[J", n)
}
