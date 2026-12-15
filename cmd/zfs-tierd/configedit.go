package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/ui"
)

// Replaced in tests.
var (
	// editTerminal: config edit needs a terminal on stdin and stdout.
	editTerminal = func() bool { return isTerminal(os.Stdin) && isTerminal(os.Stdout) }
	editGetenv   = os.Getenv
	editLookPath = exec.LookPath
)

// editorCommand returns the editor to run: $VISUAL, else $EDITOR (split
// at white space, no shell), else the first of editor, nano, vi found.
func editorCommand(getenv func(string) string, lookPath func(string) (string, error)) ([]string, bool) {
	// SUDO_EDITOR first, as sudoedit does: sudo keeps it, VISUAL/EDITOR mostly not.
	for _, v := range []string{"SUDO_EDITOR", "VISUAL", "EDITOR"} {
		if f := strings.Fields(getenv(v)); len(f) > 0 {
			return f, true
		}
	}
	for _, e := range []string{"editor", "nano", "vi"} {
		if _, err := lookPath(e); err == nil {
			return []string{e}, true
		}
	}
	return nil, false
}

// errEditing: another config edit holds the lock.
var errEditing = errors.New("config edit already running")

// lockEdit takes the lock of config edits: a flock on path, a file next
// to the config that unlock removes again. A lock file removed by
// another edit between open and flock is retried.
func lockEdit(path string) (unlock func(), err error) {
	for range 10 {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			f.Close()
			if errors.Is(err, unix.EWOULDBLOCK) {
				return nil, errEditing
			}
			return nil, err
		}
		var held, now unix.Stat_t
		if unix.Fstat(int(f.Fd()), &held) == nil && unix.Lstat(path, &now) == nil &&
			held.Dev == now.Dev && held.Ino == now.Ino {
			return func() {
				os.Remove(path) // before the unlock: an edit that opened it meanwhile retries
				f.Close()
			}, nil
		}
		f.Close()
	}
	return nil, fmt.Errorf("cannot lock %s", path)
}

// cmdConfigEdit opens a copy of the config in an editor, validates it
// like the daemon does when loading and replaces the config with it.
// An invalid copy can be edited again; a config changed on disk
// meanwhile is not overwritten (the copy is kept).
func cmdConfigEdit(ctx context.Context, log *slog.Logger, out *ui.Out, path string) int {
	p, err := configPath(path)
	if err != nil {
		log.Error("cannot locate default config path", "err", err)
		return 1
	}
	if !editTerminal() {
		log.Error("config edit needs a terminal; edit " + p + " directly, then run zfs-tierd check")
		return 2
	}
	warnBinary(log)
	if err := checkConfig(p); err != nil {
		log.Error("refusing the config", errAttrs(err)...)
		return 1
	}
	editor, ok := editorCommand(editGetenv, editLookPath)
	if !ok {
		log.Error("no editor found; set EDITOR")
		return 1
	}
	say := func(msg string, attrs ...any) {
		if out != nil {
			out.Println(msg)
		} else {
			log.Info(msg, attrs...)
		}
	}

	lockPath := filepath.Join(filepath.Dir(p), "."+filepath.Base(p)+".edit.lock")
	unlock, err := lockEdit(lockPath)
	if errors.Is(err, errEditing) {
		msg := "config edit already running on " + p
		if pid, held, _ := lock.Holder(lockPath); held {
			msg += fmt.Sprintf(" (pid %d)", pid)
		}
		log.Error(msg)
		return 1
	}
	if err != nil {
		log.Error("cannot lock the config for editing", "path", lockPath, "err", err)
		return 1
	}
	defer unlock()

	old, err := os.ReadFile(p)
	start := old
	if errors.Is(err, os.ErrNotExist) {
		old, start = nil, []byte(config.Template(nil))
	} else if err != nil {
		log.Error("cannot read config", "path", p, "err", err)
		return 1
	}
	tmp, err := fsx.WriteTemp(filepath.Dir(p), strings.TrimSuffix(filepath.Base(p), ".yaml")+".edit-*.yaml", start)
	if err != nil {
		log.Error("cannot write the copy to edit", "dir", filepath.Dir(p), "err", err)
		return 1
	}
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmp)
		}
	}()

	in := bufio.NewReader(confirmInput)
	for {
		if err := runEditor(editor, tmp); err != nil {
			log.Error("editor failed, nothing written", "editor", strings.Join(editor, " "), "err", err)
			return 1
		}
		if ctx.Err() != nil {
			return aborted(log, out)
		}
		text, err := os.ReadFile(tmp)
		if err != nil {
			log.Error("cannot read the edited copy", "path", tmp, "err", err)
			return 1
		}
		if bytes.Equal(text, start) {
			say("no changes, nothing written", "path", p)
			return 0
		}
		_, perr := config.Parse(text)
		if perr == nil {
			return saveEdit(log, out, p, tmp, old, &keep)
		}
		for _, l := range strings.Split(perr.Error(), "\n") {
			if l = strings.TrimSpace(l); l != "" && l != "yaml: unmarshal errors:" {
				log.Error("invalid config", "err", l)
			}
		}
		again, err := askEditAgain(ctx, out, in)
		if err != nil {
			return aborted(log, out)
		}
		if !again {
			say("nothing written", "path", p)
			return 1
		}
	}
}

// runEditor runs the editor on file with the terminal of zfs-tierd.
func runEditor(editor []string, file string) error {
	cmd := exec.Command(editor[0], append(editor[1:], file)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// askEditAgain asks what to do with an invalid copy: true is edit again.
// End of input is quit.
func askEditAgain(ctx context.Context, out *ui.Out, in *bufio.Reader) (bool, error) {
	for {
		const q = "What now? (e)dit again, (q)uit without saving [e]: "
		if out != nil {
			out.Printf(q)
		} else {
			fmt.Fprint(os.Stderr, q)
		}
		// readLine keeps in as its reader: in is a *bufio.Reader already.
		s, err := readLine(ctx, in)
		if err != nil {
			if out != nil {
				out.Println("")
			}
			return false, err
		}
		if s == "" {
			return false, nil
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "e", "edit":
			return true, nil
		case "q", "quit":
			return false, nil
		}
	}
}

// saveEdit replaces the config at path with the edited copy tmp, unless
// the config is no longer old (nil: missing): then the copy is kept
// (*keep) and its path named.
func saveEdit(log *slog.Logger, out *ui.Out, path, tmp string, old []byte, keep *bool) int {
	now, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		now, err = nil, nil
	}
	if err != nil {
		log.Error("cannot read config", "path", path, "err", err)
		return 1
	}
	if !bytes.Equal(now, old) || (now == nil) != (old == nil) {
		*keep = true
		log.Error(path + " changed while editing, not saved; your copy: " + tmp)
		return 1
	}
	if err := replaceConfig(path, tmp, old != nil); err != nil {
		log.Error("cannot write config", "path", path, "err", err)
		return 1
	}
	const next = "next: zfs-tierd check, then " + reloadCmd
	if out != nil {
		out.Println("saved " + path + "; " + next)
	} else {
		log.Info("config written", "path", path)
		log.Info(next)
	}
	return 0
}

// replaceConfig renames tmp over path with the owner and mode of the old
// file (exists) or mode 0644.
func replaceConfig(path, tmp string, exists bool) error {
	perm, uid, gid := os.FileMode(0o644), -1, -1
	if exists {
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		perm = fi.Mode().Perm()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	return fsx.ReplaceWith(path, tmp, perm, uid, gid)
}
