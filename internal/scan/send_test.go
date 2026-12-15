package scan

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestParseSend(t *testing.T) {
	for _, tc := range []struct {
		cmd       string
		ok        bool
		datasets  []string
		props     bool
		recursive bool
	}{
		{"zfs send tank/a@s1", true, []string{"tank/a"}, false, false},
		{"/usr/sbin/zfs send -p tank/a@s1", true, []string{"tank/a"}, true, false},
		{"zfs send -Rw -i @s1 tank@s2", true, []string{"tank"}, true, true},
		{"zfs send -I tank/a@s1 tank/a@s2 -v", true, []string{"tank/a", "tank/a"}, false, false},
		{"zfs send -i tank/a#bm -p tank/a@s2", true, []string{"tank/a", "tank/a"}, true, false},
		{"zfs send --replicate --exclude tank/a/x tank/a@s", true, []string{"tank/a"}, true, true},
		{"zfs send --props --redact=book tank/b@s", true, []string{"tank/b"}, true, false},
		{"zfs send -X tank/x,tank/y -R tank@s", true, []string{"tank"}, true, true},
		{"zfs send -t 1-abc-def", true, nil, false, false},
		{"zfs send -p -- tank/c@s", true, []string{"tank/c"}, true, false},
		{"zfs: sending tank/d@auto-1 (42%: 1.2G/3G)", true, []string{"tank/d"}, true, false},
		{"zfs receive tank/a", false, nil, false, false},
		{"zfs", false, nil, false, false},
		{"sh -c zfs send -p tank/a@s", false, nil, false, false},
	} {
		s, ok := ParseSend(strings.Split(tc.cmd, " "))
		if tc.cmd == "zfs: sending tank/d@auto-1 (42%: 1.2G/3G)" {
			s, ok = ParseSend([]string{tc.cmd})
		}
		if ok != tc.ok || !reflect.DeepEqual(s.Datasets, tc.datasets) || s.Props != tc.props || s.Recursive != tc.recursive {
			t.Errorf("%q: ok %v datasets %q props %v recursive %v", tc.cmd, ok, s.Datasets, s.Props, s.Recursive)
		}
	}
}

func TestSendCarries(t *testing.T) {
	p, _ := ParseSend(strings.Split("zfs send -p tank/data@s", " "))
	r, _ := ParseSend(strings.Split("zfs send -R tank@s", " "))
	plain, _ := ParseSend(strings.Split("zfs send tank/data@s", " "))
	dry, _ := ParseSend(strings.Split("zfs send -nR tank@s", " "))
	for _, tc := range []struct {
		s    Send
		ds   string
		want bool
	}{
		{p, "tank/data", true},
		{p, "tank/data/child", false}, // -p without -R: only tank/data's own properties
		{p, "tank", false},
		{r, "tank/data", true}, // -R of an ancestor
		{r, "tank", true},
		{r, "tankx/data", false},
		{plain, "tank/data", false}, // no properties in the stream
		{dry, "tank/data", false},
	} {
		if got := tc.s.Carries(tc.ds); got != tc.want {
			t.Errorf("%q carries %s: %v", strings.Join(tc.s.Args, " "), tc.ds, got)
		}
	}
}

// fakeProc writes /proc/<pid> of a process with command line cmd, uid
// (real and effective) and exe pointing at target.
func fakeProc(t *testing.T, root, pid, cmd, uid, target string) {
	t.Helper()
	dir := filepath.Join(root, pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmd), 0o644); err != nil {
		t.Fatal(err)
	}
	status := "Name:\tx\nUid:\t" + uid + "\t" + uid + "\t" + uid + "\t" + uid + "\n"
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
	if target != "" {
		if err := os.Symlink(target, filepath.Join(dir, "exe")); err != nil {
			t.Fatal(err)
		}
	}
}

// Only processes of root running the zfs binary count: any user can give a
// process the command line of a zfs send.
func TestSends(t *testing.T) {
	bin := t.TempDir()
	zfsBin, other := filepath.Join(bin, "zfs"), filepath.Join(bin, "perl")
	for _, f := range []string{zfsBin, other, zfsBin + " (deleted)"} {
		if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := ExeOf(zfsBin)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fakeProc(t, root, "100", "zfs\x00send\x00-p\x00tank/a@s\x00", "0", zfsBin)
	fakeProc(t, root, "200", "bash\x00", "0", other)
	fakeProc(t, root, "300", "", "0", "") // kernel thread
	fakeProc(t, root, "self", "zfs\x00send\x00tank/x@s\x00", "0", zfsBin)
	fakeProc(t, root, "400", "zfs\x00send\x00-p\x00tank/b@s\x00", "65534", zfsBin)  // not root
	fakeProc(t, root, "500", "zfs: sending tank/c@s\x00", "0", other)               // not zfs
	fakeProc(t, root, "600", "zfs: sending tank/d@s\x00", "0", zfsBin+" (deleted)") // zfs upgraded meanwhile
	fakeProc(t, root, "700", "zfs\x00send\x00-p\x00tank/e@s\x00", "0", "")          // exe unreadable
	ss, err := Sends(root, exe)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range ss {
		got = append(got, strconv.Itoa(s.PID)+":"+strings.Join(s.Datasets, ","))
	}
	if want := []string{"100:tank/a", "600:tank/d"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A root process with the command line of a zfs send whose exe cannot
// be read (EACCES, as for a process with capabilities we lack) counts as
// an unverified send; one that is gone (no exe) does not.
func TestSendsUnverified(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads the locked directory")
	}
	zfsBin := filepath.Join(t.TempDir(), "zfs")
	if err := os.WriteFile(zfsBin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := ExeOf(zfsBin)
	if err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fakeProc(t, root, "100", "zfs\x00send\x00-p\x00tank/a@s\x00", "0", filepath.Join(locked, "zfs"))
	fakeProc(t, root, "200", "zfs\x00send\x00-p\x00tank/b@s\x00", "65534", filepath.Join(locked, "zfs")) // not root
	fakeProc(t, root, "300", "zfs\x00send\x00-p\x00tank/c@s\x00", "0", filepath.Join(root, "gone"))      // ENOENT
	fakeProc(t, root, "400", "bash\x00", "0", filepath.Join(locked, "bash"))
	ss, err := Sends(root, exe)
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 || ss[0].PID != 100 || !ss[0].Unverified || !ss[0].Carries("tank/a") {
		t.Fatalf("got %+v", ss)
	}
}

// A process with a faked zfs send command line in the real /proc is not a
// send.
func TestSendsFakeTitle(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "60")
	cmd.Args[0] = "zfs: sending tank/fake@s"
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	exe, err := ExeOf("/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	ss, err := Sends("/proc", exe)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ss {
		if s.PID == cmd.Process.Pid {
			t.Fatalf("faked send counted: %+v", s)
		}
	}
	// The faked title parses as a send: only the owner and exe checks
	// keep it out.
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "cmdline"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ParseSend(strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")); !ok {
		t.Fatalf("cmdline %q", b)
	}
}
