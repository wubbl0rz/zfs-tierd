// Package container detects whether zfs-tierd runs inside a container,
// which is not supported: the tool needs what only the host has.
package container

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// HostPIDNamespace is the link of /proc/<pid>/ns/pid in the initial
// (host) PID namespace: its inode is the kernel constant
// PROC_PID_INIT_INO (0xEFFFFFFC) since Linux 3.8. Every container
// runtime (LXC, Docker, Podman, nspawn, Kubernetes) gives its processes
// a PID namespace of their own, with a different inode.
const HostPIDNamespace = "pid:[4026531836]"

// Why the tool refuses to run in a container.
const Why = "zfs-tierd needs the host: /dev/zfs with a matching ZFS userland, every disk of the pool " +
	"(zdb reads the vdevs directly), the datasets at the host's mount paths, the host's PID namespace " +
	"(the open-file check must see every process) and a privileged root"

// Fix is the suggested remedy.
const Fix = "run zfs-tierd on the host that imports the pool (e.g. the Proxmox node), not inside a container"

// Result names the container and the signal that showed it.
type Result struct {
	Name string // "lxc", "docker", "podman" …; "unknown" if the signal does not say
	By   string // e.g. "systemd-detect-virt --container", "/.dockerenv"
}

// Msg is the error message for r.
func (r Result) Msg() string {
	return "running inside a container (" + r.Name + ", detected by " + r.By + ") is not supported: " + Why
}

// Env is what Detect reads; tests point it at a fake root.
type Env struct {
	// Root prefixes every file path ("" = "/").
	Root string
	// DetectVirt runs `systemd-detect-virt --container`. ok is false
	// if it could not run or gave no clear answer (not installed, odd
	// exit code); then the file signals decide.
	DetectVirt func() (name string, ok bool)
}

// System reads the real system.
func System() Env { return Env{DetectVirt: detectVirt} }

// detectVirt runs systemd-detect-virt --container: exit 0 prints the
// container type, exit 1 prints "none".
func detectVirt() (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := exec.LookPath("systemd-detect-virt")
	if err != nil {
		for _, d := range []string{"/usr/bin", "/bin"} {
			if _, serr := os.Stat(filepath.Join(d, "systemd-detect-virt")); serr == nil {
				p, err = filepath.Join(d, "systemd-detect-virt"), nil
				break
			}
		}
		if err != nil {
			return "", false
		}
	}
	cmd := exec.CommandContext(ctx, p, "--container")
	// systemd tools send EXIT_STATUS= to $NOTIFY_SOCKET when they exit
	// (measured: systemd 257): the daemon's socket must not get "1".
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "NOTIFY_SOCKET=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	out, err := cmd.Output()
	name := strings.TrimSpace(string(out))
	var ee *exec.ExitError
	switch {
	case err == nil && name != "" && name != "none":
		return name, true
	case errors.As(err, &ee) && ee.ExitCode() == 1:
		return "none", true
	}
	return "", false
}

// Detect reports whether the process runs inside a container. The
// signals, in this order:
//
//  1. systemd-detect-virt --container (when installed): its answer
//     covers LXC, Docker, Podman, nspawn, WSL, OpenVZ ….
//  2. Only without an answer from 1 (not installed, e.g. Alpine or
//     Docker images): the marker files of the runtimes (/.dockerenv,
//     /run/.containerenv, /run/systemd/container), the container=
//     variable in the environment of PID 1, and paths of
//     /proc/self/cgroup naming docker, lxc, kubepods or libpod (cgroup
//     v1 or no cgroup namespace). They name the container type.
//  3. Always: our PID namespace is not the host's (HostPIDNamespace).
//     True in every container, whatever the runtime, even with none of
//     the signals above; also for a process started in a PID namespace
//     of its own (unshare -p, a unit with PrivatePIDs=), where the
//     open-file check would be blind as well.
//
// Not used: /proc/1/sched ("systemd (1, …" on the host) and /proc/1/comm
// depend on the init system and are flaky; with cgroup v2 and a cgroup
// namespace /proc/self/cgroup shows "0::/" inside and says nothing.
func Detect(env Env) (Result, bool) {
	virt := ""
	if env.DetectVirt != nil {
		if name, ok := env.DetectVirt(); ok {
			if name != "none" {
				return Result{Name: name, By: "systemd-detect-virt --container"}, true
			}
			virt = "none"
		}
	}
	if virt == "" {
		if r, in := markers(env); in {
			return r, true
		}
	}
	if ns, err := os.Readlink(env.path("/proc/self/ns/pid")); err == nil && ns != HostPIDNamespace {
		return Result{Name: "unknown", By: "own PID namespace " + ns + ", not the host's " + HostPIDNamespace}, true
	}
	return Result{}, false
}

// markers checks the files of the container runtimes.
func markers(env Env) (Result, bool) {
	for _, m := range []struct{ file, name string }{
		{"/.dockerenv", "docker"},
		{"/run/.containerenv", "podman"},
		{"/run/systemd/container", ""},
	} {
		b, err := os.ReadFile(env.path(m.file))
		if err != nil {
			continue
		}
		name := m.name
		if name == "" {
			name = strings.TrimSpace(string(b))
		}
		return Result{Name: orUnknown(name), By: m.file}, true
	}
	if b, err := os.ReadFile(env.path("/proc/1/environ")); err == nil {
		for _, kv := range bytes.Split(b, []byte{0}) {
			if v, ok := bytes.CutPrefix(kv, []byte("container=")); ok {
				return Result{Name: orUnknown(string(v)), By: "container= in /proc/1/environ"}, true
			}
		}
	}
	if b, err := os.ReadFile(env.path("/proc/self/cgroup")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			// "hierarchy-ID:controllers:path"
			parts := strings.SplitN(l, ":", 3)
			if len(parts) != 3 {
				continue
			}
			for _, seg := range strings.Split(parts[2], "/") {
				for _, n := range []string{"docker", "lxc", "kubepods", "libpod"} {
					// docker-<id>.scope, lxc.payload.<id> (LXC 4+)
					if seg == n || strings.HasPrefix(seg, n+"-") || strings.HasPrefix(seg, n+".payload") {
						return Result{Name: n, By: "/proc/self/cgroup (" + parts[2] + ")"}, true
					}
				}
			}
		}
	}
	return Result{}, false
}

func (e Env) path(p string) string {
	if e.Root == "" {
		return p
	}
	return filepath.Join(e.Root, p)
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
