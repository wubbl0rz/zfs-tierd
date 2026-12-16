package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"zfs-tierd/guide"
	"zfs-tierd/internal/mdrender"
)

// pageRule separates the guide pages in help --guide.
var pageRule = strings.Repeat("=", 78)

// guideText is the guide pages of the commands names (none: all, in
// the order of the command list), rendered as text. overstrike marks
// bold and underline for a pager (less and more show them).
func guideText(pages fs.FS, overstrike bool, names ...string) (string, error) {
	if len(names) == 0 {
		for _, c := range commands {
			names = append(names, c.name)
		}
	}
	var b strings.Builder
	for i, name := range names {
		src, err := fs.ReadFile(pages, name+".md")
		if err != nil {
			return "", err
		}
		text, err := mdrender.Text(src, mdrender.TextOptions{Overstrike: overstrike})
		if err != nil {
			return "", fmt.Errorf("%s.md: %w", name, err)
		}
		if i > 0 {
			b.WriteString("\n" + pageRule + "\n\n")
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

// pagers returns the pager command lines to try, in this order: $PAGER
// (split at white space, no shell quoting), less -FRX (quit when the text
// fits, keep colors, leave it on the screen), more. Only the ones found
// are returned.
func pagers(getenv func(string) string, lookPath func(string) (string, error)) [][]string {
	var cands [][]string
	if p := strings.Fields(getenv("PAGER")); len(p) > 0 {
		cands = append(cands, p)
	}
	cands = append(cands, []string{"less", "-FRX"}, []string{"more"})
	var found [][]string
	for _, c := range cands {
		if _, err := lookPath(c[0]); err == nil {
			found = append(found, c)
		}
	}
	return found
}

// showGuide prints the guide pages of the commands names (none: all):
// on a terminal through the first pager that starts, otherwise (or
// without one) to stdout.
func showGuide(stdout, stderr io.Writer, tty bool, getenv func(string) string, lookPath func(string) (string, error), names ...string) int {
	if tty {
		text, err := guideText(guide.Pages, true, names...)
		if err != nil {
			fmt.Fprintf(stderr, "zfs-tierd: cannot read the guide pages: %v\n", err)
			return 1
		}
		// Ctrl-C belongs to the pager (less ignores it): dying here
		// would hand the terminal back to the shell while it still runs.
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		defer signal.Stop(sig)
		for _, p := range pagers(getenv, lookPath) {
			cmd := exec.Command(p[0], p[1:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(text), stdout, stderr
			if cmd.Start() != nil {
				continue
			}
			if err := cmd.Wait(); err != nil && !quitByCtrlC(err) {
				fmt.Fprintf(stderr, "zfs-tierd: pager %s: %v\n", strings.Join(p, " "), err)
				return 1
			}
			return 0
		}
	}
	text, err := guideText(guide.Pages, false, names...)
	if err != nil {
		fmt.Fprintf(stderr, "zfs-tierd: cannot read the guide pages: %v\n", err)
		return 1
	}
	// A reader that stops early (help --guide | head) is no failure.
	if _, err := io.WriteString(stdout, text); err != nil && !errors.Is(err, syscall.EPIPE) {
		fmt.Fprintf(stderr, "zfs-tierd: %v\n", err)
		return 1
	}
	return 0
}

// quitByCtrlC tells whether the pager ended through SIGINT: the user
// quit it on purpose (more dies from Ctrl-C), which is no failure.
func quitByCtrlC(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGINT
}
