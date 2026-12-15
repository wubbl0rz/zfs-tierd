package ui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// testPty is a pseudo terminal: RunPicker gets slave, the test types on
// master and collects what was drawn.
type testPty struct {
	master, slave *os.File
	mu            sync.Mutex
	out           bytes.Buffer
}

func openTestPty(t *testing.T) *testPty {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		m.Close()
		t.Skipf("unlockpt: %v", err)
	}
	n, err := unix.IoctlGetUint32(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		m.Close()
		t.Skipf("ptsname: %v", err)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		t.Skipf("open pts: %v", err)
	}
	if err := unix.IoctlSetWinsize(int(s.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80}); err != nil {
		t.Fatal(err)
	}
	p := &testPty{master: m, slave: s}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := m.Read(buf)
			p.mu.Lock()
			p.out.Write(buf[:n])
			p.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { s.Close(); m.Close() })
	return p
}

func (p *testPty) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

func (p *testPty) waitFor(t *testing.T, s string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(p.text(), s) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %q in %q", s, p.text())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (p *testPty) termios(t *testing.T) unix.Termios {
	t.Helper()
	tio, err := unix.IoctlGetTermios(int(p.slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return *tio
}

func testPicker() *Picker {
	return &Picker{
		Title:   "Pick",
		Columns: []string{"NAME"},
		Items:   []PickItem{{Cells: []string{"one"}}, {Cells: []string{"two"}}, {Cells: []string{"three"}}},
		Footer:  []string{"footer line"},
	}
}

// startPicker runs RunPicker on the pty and returns its result channel.
func startPicker(ctx context.Context, p *testPty, pk *Picker) chan error {
	done := make(chan error, 1)
	go func() { done <- RunPicker(ctx, p.slave, p.slave, pk, false) }()
	return done
}

func wait(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunPicker did not return")
	}
}

func TestRunPickerKeys(t *testing.T) {
	p := openTestPty(t)
	before := p.termios(t)
	pk := testPicker()
	done := startPicker(context.Background(), p, pk)
	p.waitFor(t, "footer line")

	raw := p.termios(t)
	if raw.Lflag&(unix.ECHO|unix.ICANON|unix.ISIG) != 0 {
		t.Errorf("not in raw mode while picking: lflag %#x", raw.Lflag)
	}
	// One key per write, so each arrives in its own read.
	for _, k := range []string{"\x1b[B", " ", "j", "j", " ", "k", "\r"} {
		p.master.Write([]byte(k))
		time.Sleep(20 * time.Millisecond)
	}
	wait(t, done)
	if !pk.Done || pk.Aborted || fmt.Sprint(pk.Selected()) != "[1 2]" {
		t.Errorf("picker: done %v aborted %v selected %v", pk.Done, pk.Aborted, pk.Selected())
	}
	if after := p.termios(t); after != before {
		t.Errorf("terminal not restored:\n%+v\n%+v", before, after)
	}
	p.waitFor(t, "\x1b[?25h")
	out := p.text()
	if !strings.HasPrefix(out, "\x1b[?25l") {
		t.Errorf("cursor not hidden first: %q", out)
	}
	// The final drawing stays, without the cursor marker; OPOST turns
	// \n into \r\n.
	last := out[strings.LastIndex(out, "Pick\r\n"):]
	for _, l := range []string{"      NAME\r\n", "  [ ] one\r\n", "  [x] two\r\n", "  [x] three\r\n", "footer line\r\n"} {
		if !strings.Contains(last, l) {
			t.Errorf("final drawing without %q: %q", l, last)
		}
	}
	if strings.Contains(last, "> ") {
		t.Errorf("cursor marker in the final drawing: %q", last)
	}
}

func TestRunPickerQuit(t *testing.T) {
	p := openTestPty(t)
	before := p.termios(t)
	pk := testPicker()
	done := startPicker(context.Background(), p, pk)
	p.waitFor(t, "footer line")
	n := len(p.text())
	p.master.Write([]byte("q"))
	wait(t, done)
	if !pk.Aborted || pk.Done {
		t.Errorf("picker: done %v aborted %v", pk.Done, pk.Aborted)
	}
	if after := p.termios(t); after != before {
		t.Errorf("terminal not restored")
	}
	p.waitFor(t, "\x1b[?25h")
	// Erased: up over the drawing, clear, nothing drawn again.
	if rest := p.text()[n:]; !strings.HasPrefix(rest, "\x1b[") || strings.Contains(rest, "Pick") {
		t.Errorf("aborted picker not erased: %q", rest)
	}
}

func TestRunPickerContext(t *testing.T) {
	p := openTestPty(t)
	before := p.termios(t)
	pk := testPicker()
	ctx, cancel := context.WithCancel(context.Background())
	done := startPicker(ctx, p, pk)
	p.waitFor(t, "footer line")
	cancel()
	wait(t, done)
	if !pk.Aborted {
		t.Error("cancelled picker not aborted")
	}
	if after := p.termios(t); after != before {
		t.Errorf("terminal not restored")
	}
}

func TestRunPickerNoTerminal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	err = RunPicker(context.Background(), r, w, testPicker(), false)
	if err == nil || !strings.Contains(err.Error(), "not a terminal") {
		t.Fatalf("err %v", err)
	}
}

// After the picker returns, its reader no longer takes input: a line
// typed afterwards (the Continue? [y/N] answer) reaches the next reader.
func TestRunPickerLeavesInput(t *testing.T) {
	p := openTestPty(t)
	done := startPicker(context.Background(), p, testPicker())
	p.waitFor(t, "footer line")
	p.master.Write([]byte("\r"))
	wait(t, done)
	time.Sleep(200 * time.Millisecond) // the reader's poll interval has passed
	p.master.Write([]byte("y\n"))
	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 16)
		n, _ := p.slave.Read(buf)
		got <- string(buf[:n])
	}()
	select {
	case s := <-got:
		if s != "y\n" {
			t.Errorf("read %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the line typed after the picker was swallowed")
	}
}
