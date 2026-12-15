//go:build integration

package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/rewrite"
)

// childRun runs the rewrite child of the binary on req with the extra
// environment env and returns its outcomes.
func childRun(t *testing.T, env []string, req rewrite.Request) []rewrite.Outcome {
	t.Helper()
	in, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, rewrite.ChildCommand)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = bytes.NewReader(in)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rewrite-child: %v\n%s", err, stderr.String())
	}
	var res []rewrite.Outcome
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var o rewrite.Outcome
		if err := dec.Decode(&o); err != nil {
			t.Fatal(err)
		}
		res = append(res, o)
	}
	if len(res) != len(req.Files) {
		t.Fatalf("outcomes %+v for %d files", res, len(req.Files))
	}
	return res
}

// physicalReq asks for a whole-file rewrite with -P of every name
// below mp.
func physicalReq(t *testing.T, mp string, names ...string) rewrite.Request {
	t.Helper()
	req := rewrite.Request{Pool: itPool(t), Members: []rewrite.Member{{Path: mp}}}
	for _, n := range names {
		req.Files = append(req.Files, rewrite.File{Rel: n, Ino: inode(t, filepath.Join(mp, n)), Flags: rewrite.FlagPhysical})
	}
	return req
}

func physicalOK(t *testing.T) {
	t.Helper()
	if v := strings.TrimSpace(run(t, "zpool", "get", "-H", "-o", "value", "feature@physical_rewrite", itPool(t))); v != "enabled" && v != "active" {
		t.Skipf("physical_rewrite is %s", v)
	}
}

// OpenZFS #19368 without leases: openers during a rewrite with -P are
// not held up, also non-blocking ones (GNU tar, borg, gzip and ksmbd
// open with O_NONBLOCK and would fail with EAGAIN against a write
// lease held by the child). An O_NONBLOCK append
// during the call succeeds at once, the after-check sees it and the
// child rewrites the file again without -P; GNU tar archives the file;
// an incremental send carries the append (the replica matches).
func TestPhysicalNonblockOpeners(t *testing.T) {
	slow(t)
	physicalOK(t)
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar")
	}
	ds, mp := dataset(t, "nbopen")
	recv := itPool(t) + "/it-nbopen-recv"
	exec.Command("zfs", "destroy", "-r", recv).Run()
	t.Cleanup(func() { exec.Command("zfs", "destroy", "-r", recv).Run() })
	writeRandom(t, mp+"/big.bin", 1<<30)
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@1")
	sendRecv(t, []string{ds + "@1"}, []string{"-u", recv})
	// Off the SSD: the rewrite has real work (an already rewritten,
	// still dirty block costs nothing).
	run(t, "zfs", "set", "special_small_blocks=0", ds)

	marker := filepath.Join(t.TempDir(), "ioctl")
	hook := rewriteHook(t, fmt.Sprintf("touch %q\n", marker))
	type opened struct {
		took time.Duration
		err  error
		tar  []byte
	}
	done := make(chan opened, 1)
	go func() {
		for {
			if _, err := os.Stat(marker); err == nil {
				break
			}
			time.Sleep(200 * time.Microsecond)
		}
		time.Sleep(2 * time.Millisecond) // the child is in its ioctl by now
		start := time.Now()
		fd, err := syscall.Open(mp+"/big.bin", syscall.O_WRONLY|syscall.O_APPEND|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		took := time.Since(start)
		if err == nil {
			_, err = syscall.Write(fd, []byte("appended while the rewrite ran\n"))
			syscall.Close(fd)
		}
		var out []byte
		if err == nil {
			out, err = exec.Command("sh", "-c", `tar -cf - -C "$1" big.bin | wc -c`, "sh", mp).CombinedOutput()
		}
		done <- opened{took, err, out}
	}()
	start := time.Now()
	got := childRun(t, []string{hook}, physicalReq(t, mp, "big.bin"))
	callTook := time.Since(start)
	op := <-done
	if op.err != nil {
		t.Fatalf("opener: %v %s", op.err, op.tar)
	}
	t.Logf("outcome %+v, child %v, O_NONBLOCK open took %v, tar wrote %s bytes", got[0], callTook, op.took, strings.TrimSpace(string(op.tar)))
	if o := got[0]; o.Errno != 0 || o.AgainErrno != 0 || !o.Raced {
		t.Errorf("outcome %+v, want a rewrite again without -P", o)
	}
	if n, _ := strconv.Atoi(strings.TrimSpace(string(op.tar))); n < 1<<30 {
		t.Errorf("tar archived %s bytes", op.tar)
	}
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@2")
	sendRecv(t, []string{"-i", "@1", ds + "@2"}, []string{"-u", "-F", recv})
	run(t, "zfs", "mount", recv)
	if a, b := sha(t, mp+"/big.bin"), sha(t, "/"+recv+"/big.bin"); a != b {
		t.Errorf("replica differs after the incremental send")
	}
}

// Appenders racing the rewrites (open, append, close at a random
// moment around each call, as kernel NFSv3 or ksmbd write): the
// incremental send carries every append.
func TestPhysicalAppendRacers(t *testing.T) {
	slow(t)
	physicalOK(t)
	ds, mp := dataset(t, "appendrace")
	recv := itPool(t) + "/it-appendrace-recv"
	exec.Command("zfs", "destroy", "-r", recv).Run()
	t.Cleanup(func() { exec.Command("zfs", "destroy", "-r", recv).Run() })
	var names []string
	for i := range 60 {
		n := fmt.Sprintf("f%02d.bin", i)
		names = append(names, n)
		writeRandom(t, filepath.Join(mp, n), 16*MiB+4096) // EOF inside a block
	}
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@1")
	sendRecv(t, []string{ds + "@1"}, []string{"-u", recv})
	run(t, "zfs", "set", "special_small_blocks=0", ds)
	// The racer starts 0–7 ms after the hook (the call takes a few ms).
	hook := rewriteHook(t, `exec bash -c 'p=$1; (sleep 0.00$((RANDOM % 8)); printf "%0100d" 0 >> "$p") </dev/null >/dev/null 2>&1 & disown' bash "$1"
`)
	got := childRun(t, []string{hook}, physicalReq(t, mp, names...))
	raced := 0
	for i, o := range got {
		if o.Errno != 0 || o.AgainErrno != 0 {
			t.Errorf("%s: %+v", names[i], o)
		}
		if o.Raced {
			raced++
		}
	}
	t.Logf("%d of %d files changed during the call", raced, len(names))
	time.Sleep(100 * time.Millisecond) // the last racer
	poolSync(t)
	run(t, "zfs", "snapshot", ds+"@2")
	sendRecv(t, []string{"-i", "@1", ds + "@2"}, []string{"-u", "-F", recv})
	run(t, "zfs", "mount", recv)
	grown := 0
	for _, n := range names {
		if fi, err := os.Stat(filepath.Join(mp, n)); err == nil && fi.Size() > 16*MiB+4096 {
			grown++
		}
		if a, b := sha(t, mp+"/.zfs/snapshot/2/"+n), sha(t, "/"+recv+"/"+n); a != b {
			t.Errorf("%s: replica differs after the incremental send", n)
		}
	}
	if grown != len(names) {
		t.Errorf("%d of %d files appended to", grown, len(names))
	}
}
