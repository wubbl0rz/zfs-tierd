package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/runlog"
)

// series is one parsed sample: name and labels in the form
// name{a="x",b="y"} (labels in file order, values unescaped).
type series map[string]float64

var (
	nameRe   = `[a-zA-Z_:][a-zA-Z0-9_:]*`
	helpRe   = regexp.MustCompile(`^# HELP (` + nameRe + `) \S.*$`)
	typeRe   = regexp.MustCompile(`^# TYPE (` + nameRe + `) (gauge|counter)$`)
	sampleRe = regexp.MustCompile(`^(` + nameRe + `)(\{(.*)\})? (\S+)$`)
	labelRe  = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\[\\"n])*)"(,|$)`)
)

// parse parses the Prometheus text format strictly as node_exporter's
// textfile collector needs it: HELP and TYPE once per metric before its
// samples, the samples of a metric together, valid names, labels and
// numbers, no duplicate series.
func parse(t *testing.T, b []byte) series {
	t.Helper()
	out := series{}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		t.Fatalf("no final newline:\n%s", b)
	}
	help, typ := map[string]bool{}, map[string]bool{}
	done := map[string]bool{} // metrics whose samples ended
	cur := ""
	for i, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		fail := func(why string) { t.Fatalf("line %d %q: %s\n%s", i+1, line, why, b) }
		if m := helpRe.FindStringSubmatch(line); m != nil {
			if help[m[1]] || done[m[1]] {
				fail("second HELP")
			}
			help[m[1]] = true
			continue
		}
		if m := typeRe.FindStringSubmatch(line); m != nil {
			if typ[m[1]] || !help[m[1]] {
				fail("TYPE twice or before HELP")
			}
			typ[m[1]] = true
			continue
		}
		m := sampleRe.FindStringSubmatch(line)
		if m == nil {
			fail("not a sample")
		}
		name := m[1]
		if !typ[name] {
			fail("sample without TYPE")
		}
		if name != cur {
			if done[name] {
				fail("samples of a metric apart")
			}
			if cur != "" {
				done[cur] = true
			}
			cur = name
		}
		key := name
		if m[2] != "" {
			var ls []string
			rest := m[3]
			for rest != "" {
				lm := labelRe.FindStringSubmatch(rest)
				if lm == nil {
					fail("bad labels")
				}
				v := strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\n`, "\n").Replace(lm[2])
				ls = append(ls, fmt.Sprintf("%s=%q", lm[1], v))
				rest = rest[len(lm[0]):]
			}
			key += "{" + strings.Join(ls, ",") + "}"
		}
		v, err := strconv.ParseFloat(m[4], 64)
		if err != nil {
			fail("bad value")
		}
		if _, dup := out[key]; dup {
			fail("duplicate series")
		}
		out[key] = v
	}
	for n := range help {
		if !typ[n] {
			t.Errorf("%s: HELP without TYPE", n)
		}
	}
	return out
}

func testData() Data {
	start := time.Unix(1765760400, 0)
	return Data{
		Version: `v1.2.3 "x"\y`,
		Runs: []runlog.Run{
			{Kind: runlog.KindNight, Started: start, Ended: start.Add(90*time.Minute + 1500*time.Millisecond),
				Result: runlog.ResultPartial, ExitCode: 1, Files: 12, Bytes: 3 << 30, Corrected: 2, Skipped: 5,
				Warnings: 3, Errors: 1},
			{Kind: runlog.KindEmergency, Started: start.Add(10 * time.Hour), Ended: start.Add(11 * time.Hour),
				Result: runlog.ResultOK, Files: 1, Bytes: 4096},
		},
		Pools: []Pool{
			{Name: "tank", HasFill: true, Used: 800 << 30, Limit: 1500 << 30, HasFullDays: true, FullDays: 12.3456,
				EmergencyRuns: 2},
			{Name: "slow"},
		},
	}
}

// The file parses back, with the values of the runs and the pools.
func TestFormat(t *testing.T) {
	got := parse(t, Format(testData()))
	want := series{
		`zfs_tierd_build_info{version="v1.2.3 \"x\"\\y"}`:              1,
		`zfs_tierd_last_run_timestamp_seconds{kind="night"}`:           1765760400 + 5401,
		`zfs_tierd_last_run_duration_seconds{kind="night"}`:            5401.5,
		`zfs_tierd_last_run_result{kind="night",result="ok"}`:          0,
		`zfs_tierd_last_run_result{kind="night",result="partial"}`:     1,
		`zfs_tierd_last_run_result{kind="night",result="failed"}`:      0,
		`zfs_tierd_last_run_result{kind="night",result="stopped"}`:     0,
		`zfs_tierd_last_run_moved_files{kind="night"}`:                 12,
		`zfs_tierd_last_run_moved_bytes{kind="night"}`:                 3 << 30,
		`zfs_tierd_last_run_corrected_files{kind="night"}`:             2,
		`zfs_tierd_last_run_skipped_files{kind="night"}`:               5,
		`zfs_tierd_last_run_warnings{kind="night"}`:                    3,
		`zfs_tierd_last_run_errors{kind="night"}`:                      1,
		`zfs_tierd_last_run_timestamp_seconds{kind="emergency"}`:       1765760400 + 11*3600,
		`zfs_tierd_last_run_duration_seconds{kind="emergency"}`:        3600,
		`zfs_tierd_last_run_result{kind="emergency",result="ok"}`:      1,
		`zfs_tierd_last_run_result{kind="emergency",result="partial"}`: 0,
		`zfs_tierd_last_run_result{kind="emergency",result="failed"}`:  0,
		`zfs_tierd_last_run_result{kind="emergency",result="stopped"}`: 0,
		`zfs_tierd_last_run_moved_files{kind="emergency"}`:             1,
		`zfs_tierd_last_run_moved_bytes{kind="emergency"}`:             4096,
		`zfs_tierd_last_run_corrected_files{kind="emergency"}`:         0,
		`zfs_tierd_last_run_skipped_files{kind="emergency"}`:           0,
		`zfs_tierd_last_run_warnings{kind="emergency"}`:                0,
		`zfs_tierd_last_run_errors{kind="emergency"}`:                  0,
		`zfs_tierd_ssd_used_bytes{pool="tank"}`:                        800 << 30,
		`zfs_tierd_ssd_data_limit_bytes{pool="tank"}`:                  1500 << 30,
		`zfs_tierd_ssd_full_days{pool="tank"}`:                         12.35,
		`zfs_tierd_emergency_runs_7d{pool="tank"}`:                     2,
		`zfs_tierd_emergency_runs_7d{pool="slow"}`:                     0,
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %v (present %v), want %v", k, g, ok, v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected series %s", k)
		}
	}
}

// Without runs and fills only the build info and the emergency counts
// are there: no HELP or TYPE of an empty metric.
func TestFormatEmpty(t *testing.T) {
	b := Format(Data{Version: "unknown", Pools: []Pool{{Name: "tank"}}})
	got := parse(t, b)
	if len(got) != 2 || got[`zfs_tierd_build_info{version="unknown"}`] != 1 || got[`zfs_tierd_emergency_runs_7d{pool="tank"}`] != 0 {
		t.Errorf("got %v\n%s", got, b)
	}
	if strings.Contains(string(b), "last_run") || strings.Contains(string(b), "ssd_used") {
		t.Errorf("empty metrics:\n%s", b)
	}
}

// Write replaces the file atomically with mode 0644 and leaves no
// temporary file; the collector only reads *.prom.
func TestWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := Format(testData())
	if err := Write(dir, b); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(b) {
		t.Fatalf("content %q, err %v", got, err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, err %v", st.Mode(), err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("files %v", ents)
	}
	if err := Write(filepath.Join(dir, "missing"), b); err == nil {
		t.Error("write into a missing dir succeeded")
	}
}
