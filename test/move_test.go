//go:build integration

package test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"zfs-tierd/internal/lock"
	"zfs-tierd/internal/shell"
)

// keepEntries reads keep.json of a state directory.
func keepEntries(t *testing.T, dir string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "keep.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f.Entries
}

// move --target hdd of a file and a directory: only they move (young
// files too: move ignores min_age), pinned files below the directory
// stay, the window is closed and the night state gone after the
// correction run; the overview and the log name the targets. --dry-run
// changes nothing.
func TestMoveToHDD(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "move")
	writeRandom(t, mp+"/dir/a.bin", 3*MiB)
	writeRandom(t, mp+"/dir/sub/b.bin", 5*MiB)
	writeRandom(t, mp+"/dir/sub/p.tmp", MiB)
	writeRandom(t, mp+"/c.bin", 2*MiB)
	writeRandom(t, mp+"/other.bin", 2*MiB)
	poolSync(t)
	cfg := config(t, ds, "    rules:\n      min_age: 24h\n      pinned: [\"*.tmp\"]\n")
	sum := sha(t, mp+"/dir/sub/b.bin")

	dr := cli(t, nil, "--config", cfg, "move", "--target", "hdd", "--dry-run", mp+"/dir", mp+"/c.bin")
	if dr.code != 0 {
		t.Fatalf("dry-run: %d\n%s", dr.code, dr.raw)
	}
	ov := dr.must(t, "move overview")
	if ov.str("target") != mp+"/dir" || ov.num("files") != 3 || ov.num("move.files") != 2 || ov.num("pinned") != 1 || ov.num("young") != 3 {
		t.Errorf("overview: %v", ov)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD, "c.bin": onSSD})

	r := cli(t, nil, "--config", cfg, "move", "--target", "hdd", "--yes", mp+"/dir", mp+"/c.bin")
	if r.code != 0 {
		t.Fatalf("move: %d\n%s", r.code, r.raw)
	}
	if st := r.must(t, "run started"); st.str("move_to") != "hdd" || !strings.Contains(r.raw, `"targets":["`+mp+`/dir","`+mp+`/c.bin"]`) {
		t.Errorf("run started: %v", st)
	}
	if d := r.must(t, "mover done"); d.num("moved.files") != 3 || d.num("windows.count") < 1 {
		t.Errorf("mover done: %v", d)
	}
	r.must(t, "run finished")
	expectPlaces(t, placement(t, ds, mp), map[string]place{
		"dir/a.bin":     onHDD,
		"dir/sub/b.bin": onHDD,
		"c.bin":         onHDD,
		"dir/sub/p.tmp": onSSD,
		"other.bin":     onSSD,
	})
	if sha(t, mp+"/dir/sub/b.bin") != sum {
		t.Error("content changed")
	}
	if v, src := prop(t, ds, "special_small_blocks"); v != "1048576" || src != "local" {
		t.Errorf("special_small_blocks after move: %s %s", v, src)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cfg), "night-"+itPool(t)+".jsonl")); !os.IsNotExist(err) {
		t.Errorf("night state left: %v", err)
	}
}

// move --target ssd brings HDD blocks back without a window and keeps
// the target for min_age: one keep entry for the directory; the nights
// skip its files (kept_on_ssd), also a file moved into it, not one moved
// out; an expired entry no longer protects; move --target hdd of the
// target removes its entry.
func TestMoveToSSDKept(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "movessd")
	writeRandom(t, mp+"/dir/a.bin", 3*MiB)
	writeRandom(t, mp+"/dir/sub/b.bin", 2*MiB)
	writeRandom(t, mp+"/out.bin", 2*MiB)
	poolSync(t)
	state := t.TempDir()
	keepCfg := config(t, ds, "    rules:\n      min_age: 2m\n")
	nightCfg := config(t, ds, "")
	st := []string{"--state-dir", state}

	r := cli(t, nil, append(st, "--config", nightCfg, "--now", "run-once")...)
	if r.code != 0 {
		t.Fatalf("run-once: %s", r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onHDD, "dir/sub/b.bin": onHDD, "out.bin": onHDD})

	r = cli(t, nil, append(st, "--config", keepCfg, "move", "--target", "ssd", "--yes", mp+"/dir")...)
	if r.code != 0 {
		t.Fatalf("move: %d\n%s", r.code, r.raw)
	}
	if ov := r.must(t, "move overview"); ov.num("move.files") != 2 || ov.str("on_hdd") != "5.0 MiB" {
		t.Errorf("overview: %v", ov)
	}
	if d := r.must(t, "mover done"); d.num("moved_to_ssd.files") != 2 || d.num("windows.count") != 0 {
		t.Errorf("mover done: %v", d)
	}
	if strings.Contains(r.raw, "zfs-tierd:window") {
		t.Errorf("a window was opened:\n%s", r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD, "dir/sub/b.bin": onSSD, "out.bin": onHDD})
	ks := keepEntries(t, state)
	if len(ks) != 1 || ks[0]["is_dir"] != true || ks[0]["dataset"] != ds || uint64(ks[0]["inode"].(float64)) != inode(t, mp+"/dir") {
		t.Fatalf("keep list: %v", ks)
	}
	until, _ := time.Parse(time.RFC3339Nano, ks[0]["until"].(string))
	if d := time.Until(until); d < time.Minute || d > 2*time.Minute {
		t.Errorf("until %v", until)
	}

	// A file moved into the kept directory is covered, one moved out
	// is not.
	if err := os.Rename(mp+"/dir/sub/b.bin", mp+"/b-out.bin"); err != nil {
		t.Fatal(err)
	}
	writeRandom(t, mp+"/new.bin", MiB)
	if err := os.Rename(mp+"/new.bin", mp+"/dir/sub/new.bin"); err != nil {
		t.Fatal(err)
	}
	// The nightly run with min_age 0 leaves the kept files alone.
	time.Sleep(1100 * time.Millisecond) // the renames' ctime before the inventory
	r = cli(t, nil, append(st, "--config", nightCfg, "--now", "run-once")...)
	if r.code != 0 {
		t.Fatalf("run-once: %s", r.raw)
	}
	if p := r.must(t, "plan"); !strings.HasPrefix(p.str("skipped.kept_on_ssd"), "2 ") {
		t.Errorf("plan: %v", p)
	}
	if k := r.must(t, "kept on the SSD by zfs-tierd move --target ssd: not moved before the entry expires"); k.num("files") != 2 {
		t.Errorf("kept: %v", k)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD, "dir/sub/new.bin": onSSD, "b-out.bin": onHDD})

	// Expired: moved again.
	b, _ := os.ReadFile(filepath.Join(state, "keep.json"))
	b = []byte(strings.Replace(string(b), ks[0]["until"].(string), time.Now().Add(-time.Minute).Format(time.RFC3339Nano), 1))
	os.WriteFile(filepath.Join(state, "keep.json"), b, 0o600)
	r = cli(t, nil, append(st, "--config", nightCfg, "--now", "run-once")...)
	if p := r.must(t, "plan"); p.str("skipped.kept_on_ssd") != "" || p.num("move.files") != 2 {
		t.Errorf("expired: plan %v", p)
	}

	// move --target hdd of the target drops its entry; a corrupt list
	// is only a warning.
	cli(t, nil, append(st, "--config", keepCfg, "move", "--target", "ssd", "--yes", mp+"/dir")...)
	if len(keepEntries(t, state)) != 1 {
		t.Fatal("no entry after the second move to the SSD")
	}
	r = cli(t, nil, append(st, "--config", keepCfg, "move", "--target", "hdd", "--yes", mp+"/dir")...)
	if r.code != 0 || keepEntries(t, state) != nil {
		t.Errorf("move to the HDDs: %d %v\n%s", r.code, keepEntries(t, state), r.raw)
	}
	os.WriteFile(filepath.Join(state, "keep.json"), []byte("{broken"), 0o600)
	r = cli(t, nil, append(st, "--config", nightCfg, "dry-run")...)
	if r.code != 0 || r.find("keep list unreadable, ignored: files moved with zfs-tierd move --target ssd may move to the HDDs again") == nil {
		t.Errorf("corrupt keep list: %d\n%s", r.code, r.raw)
	}
}

// --dataset moves a whole member (here a child of the tree); the child's
// mountpoint given as a directory is refused with the hint.
func TestMoveDataset(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "movedataset")
	run(t, "zfs", "create", ds+"/child")
	writeRandom(t, mp+"/root.bin", 2*MiB)
	writeRandom(t, mp+"/child/c.bin", 3*MiB)
	poolSync(t)
	cfg := config(t, ds, "")

	r := cli(t, nil, "--config", cfg, "move", "--target", "hdd", "--yes", mp+"/child")
	if r.code != 2 || !strings.Contains(r.raw, "is the mountpoint of "+ds+"/child") || !strings.Contains(r.raw, "--dataset "+ds+"/child") {
		t.Errorf("mountpoint as a directory: %d\n%s", r.code, r.raw)
	}
	r = cli(t, nil, "--config", cfg, "move", "--target", "hdd", "--yes", "--dataset", ds+"/child")
	if r.code != 0 {
		t.Fatalf("--dataset: %d\n%s", r.code, r.raw)
	}
	expectPlaces(t, placement(t, ds+"/child", mp+"/child"), map[string]place{"c.bin": onHDD})
	expectPlaces(t, placement(t, ds, mp), map[string]place{"root.bin": onSSD})
}

// Refusals: no terminal and no --yes (exit 2, nothing planned), the lock
// held by another run (exit 1), a symlink on the path and a path outside
// the configured trees (exit 2).
func TestMoveRefusals(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "moverefuse")
	writeRandom(t, mp+"/dir/a.bin", MiB)
	os.Symlink(mp+"/dir", mp+"/link")
	cfg := config(t, ds, "")

	r := cli(t, nil, "--config", cfg, "move", "--target", "hdd", mp+"/dir")
	if r.code != 2 || !strings.Contains(r.raw, "stdin is not a terminal: pass --yes") || r.find("plan") != nil {
		t.Errorf("no terminal: %d\n%s", r.code, r.raw)
	}

	lockPath := filepath.Join(t.TempDir(), "lock")
	f, err := os.Create(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	r = cli(t, nil, "--config", cfg, "move", "--target", "hdd", "--yes", "--lock", lockPath, mp+"/dir")
	if r.code != 1 || !strings.Contains(r.raw, "another zfs-tierd run holds the lock") {
		t.Errorf("lock held: %d\n%s", r.code, r.raw)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)

	r = cli(t, nil, "--config", cfg, "move", "--target", "hdd", "--yes", mp+"/link/a.bin")
	if r.code != 2 || !strings.Contains(r.raw, "the path leads through the symlink "+mp+"/link") {
		t.Errorf("symlink: %d\n%s", r.code, r.raw)
	}
	r = cli(t, nil, "--config", cfg, "move", "--target", "hdd", "--yes", "/etc/hostname")
	if r.code != 2 || !strings.Contains(r.raw, "not inside a configured, enabled dataset tree") {
		t.Errorf("outside: %d\n%s", r.code, r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"dir/a.bin": onSSD})
}

// An interactive move asks without the mover lock: a prompt left open
// must not keep the daemon from its night. After
// the yes it takes the lock, plans again and moves. A terminal comes
// from script(1).
func TestMovePromptWithoutLock(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "movelock")
	writeRandom(t, mp+"/a.bin", 2*MiB)
	poolSync(t)
	lockPath := filepath.Join(t.TempDir(), "lock")
	c := tierd(t, "--config", config(t, ds, ""), "--lock", lockPath, "move", "--target", "hdd", mp+"/a.bin")
	words := make([]string, len(c.Args))
	for i, a := range c.Args {
		words[i] = shell.Quote(a)
	}
	words[0] = shell.Quote(c.Path)
	cmd := exec.Command("script", "-qfec", strings.Join(words, " "), "/dev/null")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	asked, read := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(read)
		buf := make([]byte, 4096)
		once := false
		for {
			n, err := pr.Read(buf)
			out.Write(buf[:n])
			if !once && strings.Contains(out.String(), "Start? [y/N]") {
				once = true
				close(asked)
			}
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-asked:
	case <-time.After(2 * time.Minute):
		cmd.Process.Kill()
		t.Fatalf("no question")
	}
	l, err := lock.TryLock(lockPath)
	if err != nil {
		t.Fatalf("mover lock held while asking: %v", err)
	}
	l.Unlock()
	stdin.Write([]byte("y\n"))
	err = cmd.Wait()
	pw.Close()
	<-read
	if err != nil {
		t.Fatalf("move: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "planned again: 1 file") {
		t.Errorf("output:\n%s", out.String())
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onHDD})
}
