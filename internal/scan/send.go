package scan

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Send is a running `zfs send` found in /proc.
type Send struct {
	PID int
	// Args is the command line without "zfs send".
	Args []string
	// Datasets are the filesystems the stream comes from: the operands
	// with their snapshot or bookmark part cut off ("tank/a@s" →
	// "tank/a"), incremental sources too.
	Datasets []string
	// Props: the stream carries the dataset's local properties (-p,
	// --props, -R, --replicate); Recursive: also of its descendants (-R).
	Props, Recursive bool
	// DryRun: -n, nothing is sent.
	DryRun bool
	// Unverified: its /proc/<pid>/exe is not readable (EACCES or EPERM:
	// a root process with capabilities we lack, CAP_SYS_PTRACE missing),
	// so it may run the zfs binary. It counts as a send.
	Unverified bool
}

// sendArgOpts are the short options of zfs send that take an argument
// (2.4.4: getopt ":i:I:RsDpVvnPLeht:cwbd:SX:").
const sendArgOpts = "iItdX"

// ParseSend parses the command line of a process (argv); ok is false if
// it is not a `zfs send`. Options may follow the operands (getopt_long
// permutes), "--" ends them. A resumed send (-t <token>) names no
// dataset: its token is not decoded.
func ParseSend(argv []string) (s Send, ok bool) {
	// zfs send -V replaces its command line with a progress title
	// (zfs_setproctitle: "zfs: sending <snapshot> (<pct>%: <done>/<size>)",
	// libzfs_sendrecv.c 2.4.4); the options are gone, the snapshot being
	// sent now counts as sent with properties.
	if len(argv) > 0 {
		if rest, found := strings.CutPrefix(argv[0], "zfs: sending "); found {
			s.Args = argv
			s.Props = true
			if f := strings.Fields(rest); len(f) > 0 {
				ds, _, _ := strings.Cut(f[0], "@")
				s.Datasets = []string{ds}
			}
			return s, true
		}
	}
	if len(argv) < 2 || filepath.Base(argv[0]) != "zfs" || argv[1] != "send" {
		return Send{}, false
	}
	s.Args = argv[2:]
	addDS := func(op string) {
		ds := op
		if i := strings.IndexAny(ds, "@#"); i >= 0 {
			ds = ds[:i]
		}
		if ds != "" {
			s.Datasets = append(s.Datasets, ds)
		}
	}
	args := argv[2:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			for _, op := range args[i+1:] {
				addDS(op)
			}
			return s, true
		case strings.HasPrefix(a, "--"):
			name, _, hasVal := strings.Cut(a[2:], "=")
			switch name {
			case "props":
				s.Props = true
			case "replicate":
				s.Props, s.Recursive = true, true
			case "dryrun":
				s.DryRun = true
			case "redact", "resume", "exclude":
				if !hasVal {
					i++
				}
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			for j := 1; j < len(a); j++ {
				c := a[j]
				switch {
				case c == 'p':
					s.Props = true
				case c == 'R':
					s.Props, s.Recursive = true, true
				case c == 'n':
					s.DryRun = true
				case strings.IndexByte(sendArgOpts, c) >= 0:
					val := a[j+1:]
					if val == "" && i+1 < len(args) {
						i++
						val = args[i]
					}
					if c == 'i' || c == 'I' {
						// "@snap" names a snapshot of the sent dataset.
						if !strings.HasPrefix(val, "@") && !strings.HasPrefix(val, "#") {
							addDS(val)
						}
					}
					j = len(a)
				}
			}
		default:
			addDS(a)
		}
	}
	return s, true
}

// Exe identifies the zfs binary whose processes count as a zfs send.
type Exe struct {
	Path     string // symlinks resolved
	Dev, Ino uint64
}

// ExeOf identifies the binary at path (the one zfs commands run,
// zfs.Resolve("zfs")).
func ExeOf(path string) (Exe, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Exe{}, err
	}
	var st syscall.Stat_t
	if err := syscall.Stat(real, &st); err != nil {
		return Exe{}, &os.PathError{Op: "stat", Path: real, Err: err}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return Exe{}, fmt.Errorf("%s is not a regular file", real)
	}
	return Exe{Path: real, Dev: st.Dev, Ino: st.Ino}, nil
}

// Sends returns the running `zfs send` processes (procRoot is "/proc"
// outside of tests). Only processes of root (real and effective uid 0)
// running the binary zfs count: anybody can give a process the command
// line of a zfs send; one whose binary cannot be told is Unverified. A
// send of a delegated user (zfs allow) is not seen, nor are sends from
// tools that call libzfs or the ioctl directly (no `zfs send` process).
func Sends(procRoot string, zfs Exe) ([]Send, error) {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	var out []Send
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(procRoot, e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil || len(b) == 0 {
			continue // gone, or a kernel thread
		}
		argv := strings.Split(string(bytes.TrimRight(b, "\x00")), "\x00")
		s, ok := ParseSend(argv)
		if !ok || !rootProcess(dir) {
			continue
		}
		yes, err := runs(dir, zfs)
		switch {
		case errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM):
			s.Unverified = true
		case !yes:
			continue // also gone meanwhile (ENOENT, ESRCH)
		}
		s.PID = pid
		out = append(out, s)
	}
	return out, nil
}

// rootProcess reports whether the process at dir (/proc/<pid>) runs
// with real and effective uid 0 (the Uid line of its status).
func rootProcess(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(b)) {
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			f := strings.Fields(rest)
			return len(f) >= 2 && f[0] == "0" && f[1] == "0"
		}
	}
	return false
}

// runs reports whether the process at dir executes the binary zfs: its
// exe is that inode, or, after a package upgrade replaced the binary,
// the deleted file of the same path on the same filesystem. The error is
// that of reading the exe.
func runs(dir string, zfs Exe) (bool, error) {
	exe := filepath.Join(dir, "exe")
	var st syscall.Stat_t
	if err := syscall.Stat(exe, &st); err != nil {
		return false, err
	}
	if st.Dev != zfs.Dev {
		return false, nil
	}
	if st.Ino == zfs.Ino {
		return true, nil
	}
	target, err := os.Readlink(exe)
	if err != nil {
		return false, err
	}
	return target == zfs.Path+" (deleted)", nil
}

// Carries reports whether s carries the local properties of dataset ds
// (where a tiering window sets special_small_blocks=0 and the journal):
// a send with -p of ds, or with -R of ds or an ancestor. A send without
// them carries no properties; a dry run sends nothing.
func (s Send) Carries(ds string) bool {
	if !s.Props || s.DryRun {
		return false
	}
	for _, d := range s.Datasets {
		if d == ds || s.Recursive && strings.HasPrefix(ds, d+"/") {
			return true
		}
	}
	return false
}

// Messages of the zfs send self-test.
const (
	// SendBlindMsg is the warning when the zfs send detection cannot read
	// which binary a root process runs: a send then counts as one only by
	// its command line, and the mover waits for it to be safe.
	SendBlindMsg = "cannot tell which binary root processes run (CAP_SYS_PTRACE is missing): every process with the command line of a zfs send is waited for"
	// SendBlindFix is the suggestion for SendBlindMsg.
	SendBlindFix = "run zfs-tierd with CAP_SYS_PTRACE (the shipped unit keeps it)"
)

// capSysPtrace is the bit of CAP_SYS_PTRACE (linux/capability.h).
const capSysPtrace = 19

// SendAccess is the self-test of the zfs send detection: without
// CAP_SYS_PTRACE /proc/<pid>/exe of a root process with more capabilities
// is not readable. It returns false then. procRoot is "/proc" outside of
// tests; an unreadable status counts as fine (nothing to tell).
func SendAccess(procRoot string) bool {
	caps, ok := effectiveCaps(procRoot)
	return !ok || caps&(1<<capSysPtrace) != 0
}
