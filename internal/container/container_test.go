package container

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRoot builds a root with the host PID namespace link and the
// given files (path → content; content "->x" makes a symlink to x).
func fakeRoot(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if _, ok := files["/proc/self/ns/pid"]; !ok {
		files["/proc/self/ns/pid"] = "->" + HostPIDNamespace
	}
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if target, ok := strings.CutPrefix(c, "->"); ok {
			err = os.Symlink(target, full)
		} else {
			err = os.WriteFile(full, []byte(c), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func virt(name string, ok bool) func() (string, bool) {
	return func() (string, bool) { return name, ok }
}

func TestDetect(t *testing.T) {
	hostCgroup := "0::/system.slice/zfs-tierd.service\n"
	for _, tc := range []struct {
		name     string
		files    map[string]string
		virt     func() (string, bool)
		want     bool
		wantName string
		wantBy   string
	}{
		{name: "host, detect-virt none", files: map[string]string{"/proc/self/cgroup": hostCgroup}, virt: virt("none", true)},
		{name: "host without detect-virt", files: map[string]string{"/proc/self/cgroup": hostCgroup, "/proc/1/environ": "HOME=/\x00TERM=linux\x00"}},
		{name: "host, docker.service in cgroup", files: map[string]string{"/proc/self/cgroup": "0::/system.slice/docker.service\n"}},
		{name: "detect-virt lxc", files: map[string]string{}, virt: virt("lxc", true), want: true, wantName: "lxc", wantBy: "systemd-detect-virt --container"},
		// detect-virt says none, the PID namespace still counts.
		{name: "own PID namespace", files: map[string]string{"/proc/self/ns/pid": "->pid:[4026532611]"}, virt: virt("none", true),
			want: true, wantName: "unknown", wantBy: "own PID namespace pid:[4026532611], not the host's pid:[4026531836]"},
		// detect-virt answered none: the marker files are not read.
		{name: "detect-virt none wins over files", files: map[string]string{"/.dockerenv": ""}, virt: virt("none", true)},
		{name: "dockerenv", files: map[string]string{"/.dockerenv": ""}, virt: virt("", false), want: true, wantName: "docker", wantBy: "/.dockerenv"},
		{name: "containerenv", files: map[string]string{"/run/.containerenv": "engine=\"podman\"\n"}, want: true, wantName: "podman", wantBy: "/run/.containerenv"},
		{name: "systemd container file", files: map[string]string{"/run/systemd/container": "systemd-nspawn\n"}, want: true, wantName: "systemd-nspawn", wantBy: "/run/systemd/container"},
		// Alpine CT on Proxmox: no detect-virt, own PID namespace; the
		// environment of PID 1 names it.
		{name: "alpine lxc", files: map[string]string{"/proc/self/ns/pid": "->pid:[4026532592]", "/proc/1/environ": "container=lxc\x00"},
			virt: virt("", false), want: true, wantName: "lxc", wantBy: "container= in /proc/1/environ"},
		{name: "environ", files: map[string]string{"/proc/1/environ": "PATH=/bin\x00container=lxc\x00"}, want: true, wantName: "lxc", wantBy: "container= in /proc/1/environ"},
		{name: "cgroup v1 docker", files: map[string]string{"/proc/self/cgroup": "12:pids:/docker/0123abcd\n0::/\n"}, want: true, wantName: "docker", wantBy: "/proc/self/cgroup (/docker/0123abcd)"},
		{name: "cgroup lxc payload", files: map[string]string{"/proc/self/cgroup": "0::/lxc.payload.101/init.scope\n"}, want: true, wantName: "lxc"},
		{name: "cgroup kubepods", files: map[string]string{"/proc/self/cgroup": "0::/kubepods/besteffort/pod1/abc\n"}, want: true, wantName: "kubepods"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, in := Detect(Env{Root: fakeRoot(t, tc.files), DetectVirt: tc.virt})
			if in != tc.want || (tc.wantName != "" && r.Name != tc.wantName) || (tc.wantBy != "" && r.By != tc.wantBy) {
				t.Errorf("got %v %+v", in, r)
			}
		})
	}
}

// No /proc at all (unreadable namespace link): no false positive.
func TestDetectNoProc(t *testing.T) {
	if r, in := Detect(Env{Root: t.TempDir()}); in {
		t.Errorf("empty root detected as container: %+v", r)
	}
}

func TestMsg(t *testing.T) {
	m := Result{Name: "lxc", By: "systemd-detect-virt --container"}.Msg()
	for _, want := range []string{"running inside a container (lxc, detected by systemd-detect-virt --container) is not supported",
		"/dev/zfs", "zdb reads the vdevs directly", "PID namespace", "privileged root"} {
		if !strings.Contains(m, want) {
			t.Errorf("message lacks %q: %s", want, m)
		}
	}
}

// The test machine itself is a host (tests never run in a container).
func TestSystemIsHost(t *testing.T) {
	if r, in := Detect(System()); in {
		t.Skipf("running in a container: %+v", r)
	}
}

// systemd-detect-virt sends EXIT_STATUS= to $NOTIFY_SOCKET when it exits
// (systemd 257); it must not reach the daemon's socket.
func TestDetectVirtNoNotify(t *testing.T) {
	if _, err := exec.LookPath("systemd-detect-virt"); err != nil {
		t.Skip("no systemd-detect-virt")
	}
	sock := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	t.Setenv("NOTIFY_SOCKET", sock)
	if _, ok := detectVirt(); !ok {
		t.Error("systemd-detect-virt gave no answer")
	}
	conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	buf := make([]byte, 256)
	if n, err := conn.Read(buf); err == nil {
		t.Errorf("notification from systemd-detect-virt: %q", buf[:n])
	}
}
