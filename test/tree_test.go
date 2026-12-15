//go:build integration

package test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// child creates a filesystem below a test dataset (removed with it) and
// returns its name and mountpoint.
func child(t *testing.T, parent, name string, opts ...string) (string, string) {
	t.Helper()
	ds := parent + "/" + name
	run(t, "zfs", append(append([]string{"create"}, opts...), ds)...)
	mp, _ := prop(t, ds, "mountpoint")
	return ds, mp
}

// A dataset tree: files in the root, in a child mounted below
// it, in a child mounted elsewhere and in a child created after the
// config was written are all moved by one run with windows on the root
// only. A child with a local special_small_blocks=0 is left alone (its
// files stay on the SSD, its property is never flipped). A zvol in the
// tree is reported by check, dry-run and run-once; a locked encrypted
// child is skipped with its reason while the rest moves.
func TestTree(t *testing.T) {
	t.Parallel()
	// Removed after the dataset (cleanups run last first).
	away, err := os.MkdirTemp("", "it-tree-away-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(away) })
	ds, mp := dataset(t, "tree")
	below, belowMp := child(t, ds, "below")
	elsewhere, elsewhereMp := child(t, ds, "elsewhere", "-o", "mountpoint="+away)
	own, ownMp := child(t, ds, "own")
	key := filepath.Join(t.TempDir(), "key")
	os.WriteFile(key, []byte(strings.Repeat("ab", 32)), 0o600)
	enc, encMp := child(t, ds, "enc", "-o", "encryption=on", "-o", "keyformat=hex", "-o", "keylocation=file://"+key)
	run(t, "zfs", "create", "-V", "16M", ds+"/vm-100-disk-0")
	t.Cleanup(func() { exec.Command("zfs", "load-key", enc).Run() })

	writeRandom(t, mp+"/root.bin", 4*MiB)
	writeRandom(t, mp+"/keep/pinned.bin", MiB)
	writeRandom(t, belowMp+"/b.bin", 4*MiB)
	writeRandom(t, belowMp+"/keep/pinned-below.bin", MiB) // pattern "below/keep/**" (root-relative)
	writeRandom(t, elsewhereMp+"/e.bin", 4*MiB)
	writeRandom(t, elsewhereMp+"/keep/pinned-away.bin", MiB) // pattern "keep/**" (own mountpoint)
	writeRandom(t, ownMp+"/o.bin", 4*MiB)
	writeRandom(t, encMp+"/x.bin", 4*MiB)
	// Opt-out after the data was written: it stays on the SSD.
	run(t, "zfs", "set", "special_small_blocks=0", own)
	poolSync(t)
	run(t, "zfs", "unmount", enc)
	run(t, "zfs", "unload-key", enc)
	cfg := config(t, ds, "    ssd_value: 1M\n    rules:\n      pinned: [\"keep/**\", \"below/keep/**\"]\n")

	// check: tree with 4 filesystems (root, below, elsewhere, enc),
	// locked member and zvol as warnings.
	h := human(t, "--config", cfg, "check")
	if h.code != 0 {
		t.Fatalf("check: %s", h)
	}
	expectRows(t, tableRows(t, h.stdout, "NAME "), itPool(t)+" pool mirror * - - ok", ds+" dataset - - 1M 4 warning")
	for _, re := range []string{
		`(?m)^` + regexp.QuoteMeta(ds) + `: tree member ` + regexp.QuoteMeta(enc) + ` is locked \(encryption key not loaded\), the mover skips it\n  zfs mount -l ` + regexp.QuoteMeta(enc) + `$`,
		`(?m)^` + regexp.QuoteMeta(ds) + `: zvols inherit special_small_blocks and stay on the SSD \(zfs rewrite moves files only\): ` + regexp.QuoteMeta(ds+"/vm-100-disk-0") +
			`\n  zfs set special_small_blocks=0 ` + regexp.QuoteMeta(ds+"/vm-100-disk-0") + `   # only affects blocks written afterwards$`,
	} {
		if !regexp.MustCompile(re).MatchString(h.stdout) {
			t.Errorf("check output does not match %s:\n%s", re, h.stdout)
		}
	}

	// A child created after the config: part of the tree on the next run.
	later, laterMp := child(t, ds, "later")
	writeRandom(t, laterMp+"/l.bin", 4*MiB)
	poolSync(t)

	h = human(t, "--config", cfg, "dry-run", "-v")
	if h.code != 0 {
		t.Fatalf("dry-run: %s", h)
	}
	t.Logf("dry-run -v:\n%s%s", h.stdout, h.stderr)
	expectRows(t, tableRows(t, h.stdout, "DATASET "), ds+" 4 16.0 MiB - 3 4 ready")
	expectRows(t, tableRows(t, h.stdout, "ACTION "),
		"move below/b.bin 4.0 MiB 4.0 MiB -", "move later/l.bin 4.0 MiB 4.0 MiB -", "move root.bin 4.0 MiB 4.0 MiB -",
		"move "+elsewhere+":e.bin 4.0 MiB 4.0 MiB -",
		"skip below/keep/pinned-below.bin 1.0 MiB 1.0 MiB pinned", "skip keep/pinned.bin 1.0 MiB 1.0 MiB pinned",
		"skip "+elsewhere+":keep/pinned-away.bin 1.0 MiB 1.0 MiB pinned")
	for _, want := range []string{"member " + enc + " skipped: locked (encryption key not loaded)"} {
		if !strings.Contains(h.stdout, want) {
			t.Errorf("dry-run lacks %q:\n%s", want, h.stdout)
		}
	}
	for _, want := range []string{"zvols inherit special_small_blocks and stay on the SSD", "zfs set special_small_blocks=0 " + ds + "/vm-100-disk-0",
		"tree member skipped", enc} {
		if !strings.Contains(h.stderr, want) {
			t.Errorf("dry-run stderr lacks %q:\n%s", want, h.stderr)
		}
	}

	r := runOnce(t, cfg)
	if p := r.must(t, "plan"); p.num("members") != 4 || p.num("move.files") != 4 {
		t.Errorf("plan: %v", p)
	}
	if z := r.must(t, "zvols inherit special_small_blocks and stay on the SSD (zfs rewrite moves files only)"); z.str("level") != "WARN" || z.str("zvols") != ds+"/vm-100-disk-0" {
		t.Errorf("zvol record: %v", z)
	}
	if s := r.must(t, "tree member skipped"); s.str("member") != enc || !strings.Contains(s.str("reason"), "locked") {
		t.Errorf("skipped member: %v", s)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"root.bin": onHDD, "keep/pinned.bin": onSSD})
	expectPlaces(t, placement(t, below, belowMp), map[string]place{"b.bin": onHDD, "keep/pinned-below.bin": onSSD})
	expectPlaces(t, placement(t, elsewhere, elsewhereMp), map[string]place{"e.bin": onHDD, "keep/pinned-away.bin": onSSD})
	expectPlaces(t, placement(t, later, laterMp), map[string]place{"l.bin": onHDD})
	expectPlaces(t, placement(t, own, ownMp), map[string]place{"o.bin": onSSD})
	if v, src := prop(t, own, "special_small_blocks"); v != "0" || src != "local" {
		t.Errorf("own: special_small_blocks %s (%s)", v, src)
	}
	for _, d := range []string{below, elsewhere, later} {
		if v, src := prop(t, d, "special_small_blocks"); v != "1048576" || src != "inherited from "+ds {
			t.Errorf("%s: special_small_blocks %s (%s) after the run", d, v, src)
		}
		if _, src := prop(t, d, "zfs-tierd:window"); src == "local" {
			t.Errorf("%s: window journal set locally", d)
		}
	}
	run(t, "zfs", "load-key", enc)
	run(t, "zfs", "mount", enc)
	expectPlaces(t, placement(t, enc, encMp), map[string]place{"x.bin": onSSD})
}

// Writes into a child filesystem during a window (the window on the root
// flips the child too) are brought back to the SSD by the correction run.
func TestTreeChildWritesCorrected(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "treeforeign")
	kid, kidMp := child(t, ds, "kid")
	writeRandom(t, mp+"/big.bin", 400*MiB)
	poolSync(t)

	var (
		wg      sync.WaitGroup
		stop    = make(chan struct{})
		started atomic.Bool
		n       atomic.Int32
	)
	writer := func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			writeRandom(t, fmt.Sprintf("%s/foreign/f%04d.bin", kidMp, i), 256<<10)
			n.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
	}
	r := cli(t, func(rec record, _ *os.Process) {
		if rec.msg() == "plan" && !started.Swap(true) {
			wg.Add(1)
			go writer()
		}
		if rec.msg() == "mover done" && started.Load() {
			close(stop)
		}
	}, "--config", config(t, ds, ""), "--now", "run-once")
	if started.Load() {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}
	wg.Wait()
	if r.code != 0 {
		t.Fatalf("run-once: %s", r.raw)
	}
	done := r.must(t, "mover done")
	if done.num("windows.count") < 5 || done.num("corrected.files") == 0 {
		t.Fatalf("expected several windows and corrections: %v", done)
	}
	bad := 0
	for p, pl := range placement(t, kid, kidMp) {
		if pl != onSSD {
			t.Errorf("%s: %s", p, pl)
			bad++
		}
	}
	if pl := placement(t, ds, mp)["big.bin"]; pl != onHDD {
		t.Errorf("big.bin: %s", pl)
	}
	t.Logf("%d files written into the child, %d windows, %d corrected, %d misplaced", n.Load(),
		done.num("windows.count"), done.num("corrected.files"), bad)
}

// A configured dataset inside another configured dataset's tree: check
// reports an error, run-once refuses both and moves nothing.
func TestTreeOverlap(t *testing.T) {
	t.Parallel()
	ds, mp := dataset(t, "overlap")
	inner, innerMp := child(t, ds, "inner")
	writeRandom(t, mp+"/a.bin", MiB)
	writeRandom(t, innerMp+"/b.bin", MiB)
	poolSync(t)
	cfg := config(t, ds, "  - name: "+inner+"\n")

	h := human(t, "--config", cfg, "check")
	if h.code != 1 || !strings.Contains(h.stdout, "overlapping datasets: configured dataset(s) "+inner+" inherit special_small_blocks from "+ds) ||
		!strings.Contains(h.stdout, inner+": overlapping datasets: "+inner+" inherits special_small_blocks from configured dataset(s) "+ds) {
		t.Errorf("check: %s", h)
	}
	r := cli(t, nil, "--config", cfg, "--now", "run-once")
	if r.code != 1 || r.find("plan") != nil {
		t.Errorf("run-once with overlap: exit %d\n%s", r.code, r.raw)
	}
	expectPlaces(t, placement(t, ds, mp), map[string]place{"a.bin": onSSD})
	expectPlaces(t, placement(t, inner, innerMp), map[string]place{"b.bin": onSSD})
}
