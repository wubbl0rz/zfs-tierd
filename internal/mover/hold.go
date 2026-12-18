package mover

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"

	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/shell"
)

// holdRoots opens the root directory of every member of batch (each
// once) whose mountpoint still shows the member's filesystem (st_dev of
// the plan's scan; verify checked the mount before the batch) and
// returns a func that closes them. While a window is open these fds
// keep the member filesystems busy: `zpool export` (also `-f`), `zfs
// unmount` and a `zfs rename` that remounts fail instead of carrying the
// window (special_small_blocks=0 and the journal) away to another host.
// Members that cannot be opened are left
// out (DEBUG); the window opens all the same.
func (e *Env) holdRoots(p *Plan, batch []unit, res *Result) (held int, release func()) {
	seen := map[int]bool{}
	var fds []int
	for _, u := range batch {
		m := u.c.Member
		if seen[m] || res.lost[m] {
			continue
		}
		seen[m] = true
		mem := p.Members[m]
		fd, err := unix.Open(mem.Mountpoint, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			e.Log.Debug("cannot hold the member root during the window", "member", mem.Name, "path", mem.Mountpoint, "err", err)
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil || (mem.Tree != nil && mem.Tree.Dev != 0 && uint64(st.Dev) != mem.Tree.Dev) {
			unix.Close(fd)
			e.Log.Debug("member root is not the member's filesystem, not held", "member", mem.Name, "path", mem.Mountpoint)
			continue
		}
		fds = append(fds, fd)
	}
	return len(fds), func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}
}

// WindowHookEnv names a program the mover runs right after a window
// opened, before the rewrite child starts, with the pool and the dataset
// as arguments (integration tests only: an export racing the window;
// read only by binaries built with the testhook tag).
const WindowHookEnv = "ZFS_TIERD_TEST_WINDOW_HOOK"

// MarkHookEnv names a program the mover runs right after it set the
// pending markers of a night, before the night is closed (integration
// tests only: a crash in between).
const MarkHookEnv = "ZFS_TIERD_TEST_MARK_HOOK"

// runWindowHook runs the window hook, if any.
func runWindowHook(pool, dataset string) { runHook(windowHook(), pool, dataset) }

// runMarkHook runs the mark hook, if any.
func runMarkHook(pool, dataset string) { runHook(markHook(), pool, dataset) }

func runHook(h, pool, dataset string) {
	if h == "" {
		return
	}
	cmd := exec.Command(h, pool, dataset)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	_ = cmd.Run()
}

// UnmountedInWindowMsg is the WARN about a tree member found unmounted
// right after a window closed. The likely cause: a `zpool export` that
// failed busy on the held member roots (holdRoots) has unmounted and
// unshared the datasets before the busy one in its unmount order.
const UnmountedInWindowMsg = "member unmounted during a window: skipped for this run"

// UnmountedInWindowFix restores what a refused export unmounted and
// unshared.
const UnmountedInWindowFix = "zfs mount -a && zfs share -a"

// PoolGoneMsg is the WARN when the pool of a window that could not be
// closed is no longer imported: exported (or destroyed) with the window
// open, it carries special_small_blocks=0 and the journal away.
const PoolGoneMsg = "pool exported during a window: recover closes it after the import"

// afterWindow looks for signs that a `zpool export` hit the window that
// just closed:
// closeErr set and the pool gone → PoolGoneMsg; else every member of the
// plan that is no longer mounted → UnmountedInWindowMsg once, and the
// member is left alone for the rest of the run (like verify).
func (e *Env) afterWindow(ctx context.Context, p *Plan, res *Result, closeErr error) {
	if closeErr != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		ok, err := e.ZFS.PoolExists(pctx, p.Pool)
		cancel()
		if err == nil && !ok {
			e.Log.Warn(PoolGoneMsg, "pool", p.Pool, "dataset", p.Dataset.Name,
				"fix", fmt.Sprintf("zpool import %s && zfs-tierd recover", shell.Quote(p.Pool)))
		}
		return
	}
	if e.MountInfo == "" {
		return
	}
	mounted, err := scan.MountedZFS(e.MountInfo)
	if err != nil {
		e.Log.Debug("cannot read the mount table after the window", "err", err)
		return
	}
	for m, mem := range p.Members {
		if res.lost[m] || mounted[mem.Name] {
			continue
		}
		res.loseMember(m)
		if to := e.renamedMember(ctx, mem); to != "" {
			if res.renamed == nil {
				res.renamed = map[int]string{}
			}
			res.renamed[m] = to
			e.Log.Warn(RenamedInWindowMsg, "dataset", p.Dataset.Name, "member", mem.Name, "renamed", to,
				"mountpoint", mem.Mountpoint, "fix", RemountFix(to))
			continue
		}
		e.Log.Warn(UnmountedInWindowMsg, "dataset", p.Dataset.Name, "member", mem.Name,
			"mountpoint", mem.Mountpoint, "fix", UnmountedInWindowFix)
	}
}

// RenamedInWindowMsg is the WARN about a tree member renamed with `zfs
// rename -u` while a window was open: still mounted on its old
// mountpoint under the new name.
const RenamedInWindowMsg = "member renamed during a window: skipped for this run"

// RemountFix mounts name on its own mountpoint again (it is mounted
// elsewhere, e.g. after `zfs rename -u`).
func RemountFix(name string) string {
	q := shell.Quote(name)
	return "zfs unmount " + q + " && zfs mount " + q
}

// renamedMember returns the name mem has now if it is still mounted on its
// mountpoint under another name (same dataset GUID), "" if not.
func (e *Env) renamedMember(ctx context.Context, mem *Member) string {
	if mem.GUID == 0 || e.ZFS == nil {
		return ""
	}
	mp := filepath.Clean(mem.Mountpoint)
	point, src, fstype, ok, err := scan.MountUnder(e.MountInfo, mp)
	if err != nil || !ok || fstype != "zfs" || point != mp || src == mem.Name {
		return ""
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	g, err := e.ZFS.GUIDs(gctx, []string{src})
	if err != nil || g[src] != mem.GUID {
		return ""
	}
	return src
}
