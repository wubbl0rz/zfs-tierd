package check

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/ssd"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

func top(name, typ, class string, width int, leaves ...string) zfs.TopVdev {
	return zfs.TopVdev{Name: name, Type: typ, Class: class, Width: width, Leaves: leaves, State: "ONLINE"}
}

// Redundancy of the special vdevs against the data vdevs.
func TestSpecialRedundancy(t *testing.T) {
	raidz2 := top("raidz2-0", "raidz", "normal", 6)
	for _, c := range []struct {
		name string
		vs   []zfs.TopVdev
		want string // "LEVEL msg-part", "" for nothing
	}{
		{"single disk", []zfs.TopVdev{top("/dev/sdb", "disk", "normal", 0), top("nvme0n1", "disk", "special", 0, "/dev/nvme0n1")},
			"ERROR NO redundancy"},
		{"raidz2 with a 2-way mirror", []zfs.TopVdev{raidz2, top("mirror-1", "mirror", "special", 2, "/dev/a", "/dev/b")},
			"WARN " + WeakSpecialMsg},
		{"raidz2 with a 3-way mirror", []zfs.TopVdev{raidz2, top("mirror-1", "mirror", "special", 3, "/dev/a", "/dev/b", "/dev/c")}, ""},
		{"mirror data, mirror special", []zfs.TopVdev{top("mirror-0", "mirror", "normal", 2), top("mirror-1", "mirror", "special", 2)}, ""},
		{"raidz1 with a 2-way mirror", []zfs.TopVdev{top("raidz1-0", "raidz", "normal", 3), top("mirror-1", "mirror", "special", 2)}, ""},
		// The weakest data vdev counts: raidz2 plus a single disk.
		{"weakest data vdev", []zfs.TopVdev{raidz2, top("/dev/sdx", "disk", "normal", 0), top("mirror-1", "mirror", "special", 2)}, ""},
		{"draid2", []zfs.TopVdev{top("draid2:4d:7c:1s-0", "draid", "normal", 7), top("mirror-1", "mirror", "special", 2, "/dev/a")},
			"WARN " + WeakSpecialMsg},
	} {
		r := &Report{}
		redundancy("tank", c.vs, r)
		got := ""
		for _, f := range r.Findings {
			got += f.Level.String() + " " + f.Msg
		}
		if c.want == "" && got != "" || c.want != "" && !strings.HasPrefix(got, strings.SplitN(c.want, " ", 2)[0]) ||
			c.want != "" && !strings.Contains(got, strings.SplitN(c.want, " ", 2)[1]) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	r := &Report{}
	redundancy("tank", []zfs.TopVdev{raidz2, top("mirror-1", "mirror", "special", 2, "/dev/disk/by-id/nvme-a")}, r)
	if f := r.Findings[0]; !strings.HasPrefix(f.Fix[0], "zpool attach tank /dev/disk/by-id/nvme-a <new-ssd>") {
		t.Errorf("fix %q", f.Fix)
	}
}

// fakeDisks is a Disks with fixed answers.
type fakeDisks struct {
	disks map[string][]string // vdev path → disks
	wear  map[string]ssd.Wear
	tool  bool
}

func (f fakeDisks) WholeDisks(p string) []string { return f.disks[p] }
func (f fakeDisks) HaveTool() bool               { return f.tool }
func (f fakeDisks) Read(_ context.Context, dev string) (ssd.Wear, error) {
	w, ok := f.wear[dev]
	if !ok {
		return w, errors.New("cannot open " + dev)
	}
	return w, nil
}

func TestSpecialWear(t *testing.T) {
	vs := []zfs.TopVdev{top("/dev/sda", "disk", "normal", 0),
		top("mirror-1", "mirror", "special", 2, "/dev/disk/by-id/nvme-a-part1", "/dev/disk/by-id/nvme-b-part1")}
	yes, no := true, false
	disks := map[string][]string{"/dev/disk/by-id/nvme-a-part1": {"/dev/nvme0n1"}, "/dev/disk/by-id/nvme-b-part1": {"/dev/nvme1n1"}}
	f := zfstest.New(t)
	// 1 TB/day to a, 100 GB/day to b (bytes per second since the import).
	f.On("zpool iostat -Hpv -P tank", "tank\t0\t0\t0\t0\t0\t0\n/dev/sda\t0\t0\t0\t0\t0\t0\n\n"+
		"mirror-1\t0\t0\t0\t0\t0\t0\n/dev/disk/by-id/nvme-a-part1\t0\t0\t0\t0\t0\t11574074\n"+
		"/dev/disk/by-id/nvme-b-part1\t0\t0\t0\t0\t0\t1157407\n")
	c := &zfs.Client{R: f}
	env := Env{Uptime: func() time.Duration { return 30 * 24 * time.Hour },
		Disks: fakeDisks{tool: true, disks: disks, wear: map[string]ssd.Wear{
			"/dev/nvme0n1": {Model: "A", PercentUsed: 4, Written: 40e12, VolatileCache: &yes},
			"/dev/nvme1n1": {Model: "B", PercentUsed: 4, Written: 40e12, VolatileCache: &no},
		}}}
	r := &Report{Findings: SpecialAdvice(context.Background(), c, "tank", vs, env, nil)}
	soon, ok := find(r, WearSoonMsg), find(r, WearMsg)
	if soon == nil || soon.Level != slog.LevelWarn || attr(soon, "disk") != "/dev/nvme0n1" || attr(soon, "years_left") != "2.6" {
		t.Errorf("1 TB/day:\n%s", dumpAttrs(r))
	}
	if ok == nil || ok.Level != slog.LevelInfo || attr(ok, "disk") != "/dev/nvme1n1" || attr(ok, "years_left") != "26" {
		t.Errorf("100 GB/day:\n%s", dumpAttrs(r))
	}
	if p := find(r, PLPMsg); p == nil || p.Level != slog.LevelInfo || attr(p, "volatile_write_cache") != "/dev/nvme0n1: yes, /dev/nvme1n1: no" {
		t.Errorf("PLP:\n%s", dumpAttrs(r))
	}
	if r.Errors() != 0 {
		t.Errorf("errors:\n%s", dumpAttrs(r))
	}

	// Freshly booted: no iostat rate, the projection by power-on hours.
	env.Uptime = func() time.Duration { return time.Hour }
	env.Disks = fakeDisks{tool: true, disks: disks, wear: map[string]ssd.Wear{
		"/dev/nvme0n1": {PercentUsed: 101},
		"/dev/nvme1n1": {PercentUsed: 0, PowerOnHours: 100},
	}}
	f.Calls = nil
	r = &Report{Findings: SpecialAdvice(context.Background(), c, "tank", vs, env, nil)}
	if len(f.Calls) != 0 {
		t.Errorf("iostat read with 1 h uptime: %v", f.Calls)
	}
	if w := find(r, WornOutMsg); w == nil || w.Level != slog.LevelWarn || !strings.Contains(w.Fix[0], "zpool replace tank /dev/disk/by-id/nvme-a-part1") {
		t.Errorf("worn out:\n%s", dumpAttrs(r))
	}
	if find(r, WearEarlyMsg) == nil {
		t.Errorf("too early:\n%s", dumpAttrs(r))
	}
	if p := find(r, PLPMsg); p == nil || attr(p, "volatile_write_cache") != "/dev/nvme0n1: unknown, /dev/nvme1n1: unknown" {
		t.Errorf("PLP unknown:\n%s", dumpAttrs(r))
	}

	// No tool: one note how to install it, nothing else.
	env.Disks = fakeDisks{disks: disks}
	r = &Report{Findings: SpecialAdvice(context.Background(), c, "tank", vs, env, nil)}
	if len(r.Findings) != 1 || r.Findings[0].Msg != NoWearToolMsg || r.Findings[0].Fix[0] != ssd.InstallHint {
		t.Errorf("no tool:\n%s", dumpAttrs(r))
	}
	// File vdevs (test pools): nothing at all, not even the hint.
	env.Disks = fakeDisks{}
	if fs := SpecialAdvice(context.Background(), c, "tank", vs, env, nil); len(fs) != 0 {
		t.Errorf("file vdevs: %v", fs)
	}
	// An unreadable disk: a note, never a warning.
	env.Disks = fakeDisks{tool: true, disks: disks, wear: map[string]ssd.Wear{"/dev/nvme1n1": {PercentUsed: -1}}}
	r = &Report{Findings: SpecialAdvice(context.Background(), c, "tank", vs, env, nil)}
	if r.Warnings() != 0 || find(r, WearUnreadableMsg) == nil {
		t.Errorf("unreadable:\n%s", dumpAttrs(r))
	}
}

// The emergency history and the fill trend from the state directory
// are findings of check as well.
func TestSpecialEmergencyNotes(t *testing.T) {
	c := cfg(t, "datasets:\n  - name: tank/data\n")
	c.StateDir = t.TempDir()
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	err := emergency.Update(emergency.Path(c.StateDir), now, func(s *emergency.State) {
		for i := 1; i <= 3; i++ {
			s.Runs = append(s.Runs, emergency.Run{Pool: "tank", Started: now.Add(-time.Duration(i) * 24 * time.Hour), Outcome: emergency.OutcomeDone})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	vs := []zfs.TopVdev{top("mirror-0", "mirror", "normal", 2), top("mirror-1", "mirror", "special", 2)}
	r := &Report{Findings: SpecialAdvice(context.Background(), nil, "tank", vs, Env{Now: func() time.Time { return now }}, c)}
	if f := find(r, emergency.FrequentMsg); f == nil || f.Level != slog.LevelWarn || f.Scope != "tank" || attr(f, "runs") != "3" {
		t.Errorf("frequent:\n%s", dumpAttrs(r))
	}
}

func attr(f *Finding, key string) string {
	for i := 0; i+1 < len(f.Attrs); i += 2 {
		if f.Attrs[i] == key {
			return strings.TrimSpace(strings.Trim(fmtAny(f.Attrs[i+1]), "\""))
		}
	}
	return ""
}

func fmtAny(v any) string {
	return slog.AnyValue(v).String()
}

func dumpAttrs(r *Report) string {
	var b strings.Builder
	for _, f := range r.Findings {
		b.WriteString(f.Level.String() + " " + f.Msg + " " + slog.GroupValue(attrsOf(f.Attrs)...).String() + "\n")
	}
	return b.String()
}

func attrsOf(a []any) []slog.Attr {
	var out []slog.Attr
	for i := 0; i+1 < len(a); i += 2 {
		out = append(out, slog.Any(a[i].(string), a[i+1]))
	}
	return out
}
