package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/scan"
	"zfs-tierd/internal/zfs"
	"zfs-tierd/internal/zfs/zfstest"
)

// decode decodes one JSON document that must end in a newline and be
// one line (compact).
func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	if !bytes.HasSuffix(b, []byte("\n")) || bytes.Count(b, []byte("\n")) != 1 {
		t.Fatalf("not one line with a trailing newline: %q", b)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return m
}

// jsonAt returns the value at a dotted path of m ("pools.0.pool").
func jsonAt(t *testing.T, m any, path string) any {
	t.Helper()
	v := m
	for _, k := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			var ok bool
			if v, ok = x[k]; !ok {
				t.Fatalf("%s: no field %q in %v", path, k, x)
			}
		case []any:
			i := 0
			for _, c := range k {
				i = i*10 + int(c-'0')
			}
			if i >= len(x) {
				t.Fatalf("%s: index %d of %d", path, i, len(x))
			}
			v = x[i]
		default:
			t.Fatalf("%s: %v is no object or list", path, v)
		}
	}
	return v
}

func wantAt(t *testing.T, m any, want map[string]any) {
	t.Helper()
	for path, w := range want {
		if got := jsonAt(t, m, path); !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %#v, want %#v", path, got, w)
		}
	}
}

// A fresh installation: numbers in bytes and percent, times in RFC 3339,
// the forecast null with the nights it still needs, empty lists [].
func TestStatusJSONFresh(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.FixedZone("CET", 3600))
	var out, logs bytes.Buffer
	code := statusJSONWith(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), &out, statusCfg(t), fakeSources(), 0, now)
	if code != 0 {
		t.Fatalf("code %d: %s", code, &logs)
	}
	m := decode(t, out.Bytes())
	wantAt(t, m, map[string]any{
		"version":                      1.0,
		"time":                         "2026-12-15T12:00:00+01:00",
		"pools.0.pool":                 "tank",
		"pools.0.error":                nil,
		"pools.0.has_ssd":              true,
		"pools.0.ssd_size_bytes":       100.0 * gib,
		"pools.0.ssd_used_bytes":       30.0 * gib,
		"pools.0.data_limit_bytes":     100.0 * gib,
		"pools.0.fill_percent":         30.0,
		"pools.0.writes_per_day_bytes": nil,
		"pools.0.writes_nights_needed": 2.0,
		"pools.0.room_bytes":           nil,
		"pools.0.room_days":            nil,
		"pools.0.full":                 false,
		"pools.0.full_in_days":         nil,
		"pools.0.full_nights_needed":   3.0,
		"pools.0.emergency_runs":       []any{},
		"emergency_days":               7.0,
		"last_run":                     nil,
		"daemon.unit":                  false,
		"daemon.unit_state":            nil,
		"daemon.running":               false,
		"daemon.pid":                   nil,
		"daemon.fix":                   nil,
		"daemon.config_invalid_since":  nil,
		"run_active":                   false,
		"run_pid":                      nil,
		"schedule":                     "02:00-06:00",
		"in_schedule":                  false,
		"schedule_end":                 nil,
		"next_schedule":                "2026-12-16T02:00:00+01:00",
		"datasets":                     2.0,
		"disabled_datasets":            1.0,
		"open_windows":                 []any{},
		"correction_markers":           []any{},
		"unfinished_nights":            []any{},
		"kept_on_ssd":                  []any{},
		"pinned_on_ssd":                []any{},
		"days":                         0.0,
		"runs":                         []any{},
	})
	if logs.Len() > 0 {
		t.Errorf("logged:\n%s", &logs)
	}
}

// After a few nights: the forecast in numbers, the runs with --days, a
// run in progress, the daemon's unit.
func TestStatusJSONRuns(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := statusCfg(t)
	day := 24 * time.Hour
	err := emergency.Update(emergency.Path(cfg.StateDir), now, func(s *emergency.State) {
		for i, a := range []uint64{40, 45, 50} {
			night := now.Add(time.Duration(i-3) * day)
			s.AddSample("tank", emergency.Sample{Time: night.Add(-time.Minute), When: emergency.SampleBefore, Alloc: (a + 10) * gib, Limit: 100 * gib})
			s.AddSample("tank", emergency.Sample{Time: night, When: emergency.SampleAfter, Alloc: a * gib, Limit: 100 * gib})
		}
		s.Runs = append(s.Runs, emergency.Run{Pool: "tank", Started: now.Add(-2 * time.Hour), Ended: now.Add(-time.Hour),
			FillBefore: 92.04, FillAfter: 74.96, Moved: 12 * gib, Outcome: emergency.OutcomeDone})
	})
	if err != nil {
		t.Fatal(err)
	}
	r := runlog.Run{Kind: runlog.KindEmergency, Pools: []string{"tank"}, Started: now.Add(-2 * time.Hour), Ended: now.Add(-2*time.Hour + 90*time.Second),
		Result: runlog.ResultPartial, ExitCode: 1, Files: 1234, Bytes: 40 * gib, Skipped: 12, Errors: 1}
	if err := runlog.Append(cfg.StateDir, r, now); err != nil {
		t.Fatal(err)
	}
	src := fakeSources()
	src.systemd = func(context.Context) (map[string]string, error) {
		return parseShow([]byte("LoadState=loaded\nActiveState=inactive\nStatusText=\n")), nil
	}
	src.holder = func(p string) (int, bool) { return 42, p == src.lockPath }
	src.windows = func(context.Context) ([]zfs.OpenWindow, error) { return []zfs.OpenWindow{{Dataset: "tank/data"}}, nil }
	var out bytes.Buffer
	if code := statusJSONWith(context.Background(), slog.New(slog.DiscardHandler), &out, cfg, src, 7, now); code != 0 {
		t.Fatalf("code %d", code)
	}
	m := decode(t, out.Bytes())
	wantAt(t, m, map[string]any{
		"pools.0.writes_per_day_bytes":                 16117319943.0, // 15.0 GiB on the screen
		"pools.0.writes_nights_needed":                 0.0,
		"pools.0.room_bytes":                           50.0 * gib,
		"pools.0.room_days":                            3.3,
		"pools.0.full_in_days":                         10.0,
		"pools.0.full_nights_needed":                   0.0,
		"pools.0.emergency_runs.0.started":             "2026-12-15T10:00:00Z",
		"pools.0.emergency_runs.0.fill_before_percent": 92.0,
		"pools.0.emergency_runs.0.fill_after_percent":  75.0,
		"pools.0.emergency_runs.0.moved_bytes":         12.0 * gib,
		"pools.0.emergency_runs.0.outcome":             "done",
		"last_run.kind":                                "emergency",
		"last_run.pools":                               []any{"tank"},
		"last_run.duration_seconds":                    90.0,
		"last_run.result":                              "partial",
		"last_run.exit_code":                           1.0,
		"last_run.moved_files":                         1234.0,
		"last_run.moved_bytes":                         40.0 * gib,
		"daemon.unit":                                  true,
		"daemon.unit_state":                            "inactive",
		"daemon.status_text":                           nil,
		"daemon.fix":                                   startFix,
		"run_active":                                   true,
		"run_pid":                                      42.0,
		"in_schedule":                                  false,
		"open_windows":                                 []any{"tank/data"},
		"days":                                         7.0,
		"runs.0.started":                               "2026-12-15T10:00:00Z",
		"runs.0.ended":                                 "2026-12-15T10:01:30Z",
	})
}

// A pool whose SSD cannot be read: an error and no numbers.
func TestPoolDocError(t *testing.T) {
	d := poolStatus{pool: "tank", err: errFake("zpool failed"), sp: mover.Special{Size: 1}}.doc()
	if d.Error == nil || *d.Error != "zpool failed" || d.HasSSD || d.FillPercent != nil || d.SSDSizeBytes != 0 {
		t.Errorf("%+v", d)
	}
	d = poolStatus{pool: "tank"}.doc()
	if d.HasSSD || d.FillPercent != nil {
		t.Errorf("no SSD: %+v", d)
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }

// The rows of a dry run: the first word of the status as status, the
// rest or the skip reason as detail, skips by their stable reason with
// bytes, files with the reason key instead of the table word.
func TestDryDocRows(t *testing.T) {
	d := newDryDoc(time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC), true, nil)
	sel := &mover.Selection{Skipped: map[mover.Reason]*mover.Tally{
		mover.SkipYoung: {Files: 101, Bytes: 5 << 20}, mover.SkipInMetadata: {Files: 2}, mover.SkipPinned: {},
	}}
	d.add(dsRow{Name: "tank/data", Status: "ready", Numbers: true, Files: 3, Bytes: 3 << 20, ToSSD: 1, Skipped: 103,
		Filesystems: 2, SkippedMembers: []mover.SkippedMember{{Name: "tank/data/x", Status: "unmounted", Reason: "not mounted", Fix: "zfs mount tank/data/x"}},
		Outcomes: []mover.FileOutcome{
			{Rel: "b", Size: 10, SSD: 10, Action: mover.ActSkip, Reason: mover.SkipYoung.Word()},
			{Rel: "a", Size: 1 << 20, SSD: 1 << 20, Action: mover.ActMove, Reason: mover.WhyPartial},
			{Rel: "c", Size: 1, SSD: 1, Action: mover.ActMove},
			{Rel: "d", Size: 1, Action: mover.ActToSSD, Reason: "pinned"},
		}}, sel, "")
	d.add(dsRow{Name: "tank/vm", Status: "skipped: pool DEGRADED"}, nil, "")
	d.add(dsRow{Name: "tank/enc", Status: "locked"}, nil, "locked")
	d.add(dsRow{Name: "tank/old", Status: "disabled"}, nil, "")
	var out bytes.Buffer
	if err := writeJSON(&out, d); err != nil {
		t.Fatal(err)
	}
	m := decode(t, out.Bytes())
	wantAt(t, m, map[string]any{
		"version":                             1.0,
		"time":                                "2026-12-15T03:00:00Z",
		"min_age_override_seconds":            nil,
		"datasets.0.dataset":                  "tank/data",
		"datasets.0.status":                   "ready",
		"datasets.0.detail":                   nil,
		"datasets.0.move_files":               3.0,
		"datasets.0.move_bytes":               3.0 * (1 << 20),
		"datasets.0.to_ssd_files":             1.0,
		"datasets.0.skipped_files":            103.0,
		"datasets.0.skipped.0.reason":         "younger_than_min_age",
		"datasets.0.skipped.0.files":          101.0,
		"datasets.0.skipped.0.ssd_bytes":      5.0 * (1 << 20),
		"datasets.0.skipped.1.reason":         "in_metadata",
		"datasets.0.filesystems":              2.0,
		"datasets.0.skipped_members.0.name":   "tank/data/x",
		"datasets.0.skipped_members.0.status": "unmounted",
		"datasets.0.skipped_members.0.detail": "not mounted",
		"datasets.0.skipped_members.0.fix":    "zfs mount tank/data/x",
		"datasets.0.files.0.path":             "a",
		"datasets.0.files.0.action":           "move",
		"datasets.0.files.0.reason":           "partial",
		"datasets.0.files.1.path":             "c",
		"datasets.0.files.1.reason":           nil,
		"datasets.0.files.2.path":             "d",
		"datasets.0.files.2.action":           "to_ssd",
		"datasets.0.files.2.reason":           "pinned",
		"datasets.0.files.3.path":             "b",
		"datasets.0.files.3.action":           "skip",
		"datasets.0.files.3.reason":           "younger_than_min_age",
		"datasets.0.files.3.size_bytes":       10.0,
		"datasets.1.status":                   "skipped",
		"datasets.1.detail":                   "pool DEGRADED",
		"datasets.1.move_files":               0.0,
		"datasets.1.skipped":                  []any{},
		"datasets.1.skipped_members":          []any{},
		"datasets.1.files":                    []any{},
		"datasets.2.status":                   "locked",
		"datasets.2.detail":                   "locked",
		"datasets.3.status":                   "disabled",
		"total.move_files":                    3.0,
		"total.move_bytes":                    3.0 * (1 << 20),
		"total.to_ssd_files":                  1.0,
		"total.skipped_files":                 103.0,
	})
	if n := len(jsonAt(t, m, "datasets.0.skipped").([]any)); n != 2 {
		t.Errorf("%d skip reasons, want 2 (none without files)", n)
	}
	age := config.Duration(2 * time.Hour)
	if d := newDryDoc(time.Now(), false, &age); d.MinAge == nil || *d.MinAge != 7200 {
		t.Errorf("min_age_override_seconds: %v", d.MinAge)
	}
}

// explain: a file, a directory with -v and a path outside the trees,
// one entry per path in one document.
func TestExplainJSON(t *testing.T) {
	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC)
	s, _ := config.ParseSchedule("02:00-06:00")
	x := &explainer{cfg: &config.Config{Schedule: s}, now: now, js: newExplainDoc(now), verbose: true}
	d := config.Dataset{Name: "tank/data", Rules: config.Rules{MinAge: config.Duration(24 * time.Hour)}}
	m := &mover.Member{Name: "tank/data", Mountpoint: "/tank/data"}
	ctime := time.Date(2026, 12, 15, 17, 20, 0, 0, time.UTC)
	f := func(p string) *scan.File {
		return &scan.File{Paths: []string{p}, Size: 1 << 20, Btime: ctime.Add(-time.Hour), Mtime: ctime.Add(-2 * time.Hour),
			Ctime: ctime, Blksize: 128 << 10}
	}
	nw := newWrites{ssb: 64 << 10, recordsize: 128 << 10, known: true}
	x.showFile("/tank/data/a", d, mover.Explained{Member: m, File: f("a"), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung}, nw)
	sum := &dirSum{verbose: true}
	for _, e := range []mover.Explained{
		{Member: m, File: f("x/b"), SSD: 1 << 20, Action: mover.ActSkip, Reason: mover.SkipYoung},
		{Member: m, File: f("x/a"), SSD: 1 << 20, Action: mover.ActMove, Move: 1 << 20},
	} {
		sum.add(x.verdict(d, e))
	}
	x.showDir("/tank/data/x", mover.TargetItem{IsDir: true, Member: "tank/data"}, d, sum, newWrites{ssb: 1 << 20, recordsize: 128 << 10, full: true, known: true})
	x.outside("/etc/passwd", outsideReason{key: outsideNotOnZFS, why: "not on ZFS (ext4 at /)"})
	var out bytes.Buffer
	if err := writeJSON(&out, x.js); err != nil {
		t.Fatal(err)
	}
	doc := decode(t, out.Bytes())
	wantAt(t, doc, map[string]any{
		"version":                        1.0,
		"paths.0.path":                   "/tank/data/a",
		"paths.0.kind":                   "file",
		"paths.0.dataset":                "tank/data",
		"paths.0.ssd_bytes":              1.0 * (1 << 20),
		"paths.0.hdd_bytes":              0.0,
		"paths.0.changed":                "2026-12-15T17:20:00Z",
		"paths.0.age":                    "2026-12-15T16:20:00Z",
		"paths.0.age_from":               "created",
		"paths.0.action":                 "skip",
		"paths.0.reason":                 "younger_than_min_age",
		"paths.0.next_run":               false,
		"paths.0.moves_at":               "2026-12-17T02:00:00Z",
		"paths.0.pinned":                 nil,
		"paths.0.new_writes":             "hdd",
		"paths.0.new_writes_reason":      "above_special_small_blocks",
		"paths.1.kind":                   "directory",
		"paths.1.files":                  2.0,
		"paths.1.move_files":             1.0,
		"paths.1.move_bytes":             1.0 * (1 << 20),
		"paths.1.next_run":               "2026-12-16T02:00:00Z",
		"paths.1.stays.0.reason":         "younger_than_min_age",
		"paths.1.stays.0.files":          1.0,
		"paths.1.stays.0.first_moves_at": "2026-12-17T02:00:00Z",
		"paths.1.new_writes":             "hdd",
		"paths.1.new_writes_reason":      "ssd_full",
		"paths.1.file_list.0.path":       "/tank/data/x/a",
		"paths.1.file_list.0.action":     "move",
		"paths.1.file_list.0.reason":     nil,
		"paths.1.file_list.1.reason":     "younger_than_min_age",
		"paths.2.kind":                   "never_moved",
		"paths.2.reason":                 "not_on_zfs",
		"paths.2.detail":                 "not on ZFS (ext4 at /)",
		"paths.2.dataset":                nil,
		"paths.2.fix":                    nil,
	})
}

// jsonFields lists the JSON field names of t, nested ones as
// "parent.child".
func jsonFields(t reflect.Type, prefix string) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == reflect.TypeFor[jsonTime]() {
		return nil
	}
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || tag == "-" || tag == "" {
			continue
		}
		out = append(out, prefix+tag)
		out = append(out, jsonFields(f.Type, prefix+tag+".")...)
	}
	return out
}

// The field names of the --json documents are an interface: a rename
// or a removal must bump jsonVersion and change the guide pages. This
// list is the guide's field list in one place.
func TestJSONFieldNames(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want string
	}{
		{statusDoc{}, `version time pools pools.pool pools.error pools.state pools.problem pools.fixes pools.has_ssd pools.ssd_size_bytes pools.ssd_used_bytes
			pools.data_limit_bytes pools.fill_percent pools.hdd_size_bytes pools.hdd_used_bytes pools.hdd_fill_percent
			pools.writes_per_day_bytes pools.writes_nights_needed pools.room_bytes
			pools.room_days pools.full pools.full_in_days pools.full_nights_needed pools.emergency_runs
			pools.emergency_runs.started pools.emergency_runs.ended pools.emergency_runs.fill_before_percent
			pools.emergency_runs.fill_after_percent pools.emergency_runs.moved_bytes pools.emergency_runs.outcome
			emergency_days last_run last_run.kind last_run.pools last_run.started last_run.ended last_run.duration_seconds
			last_run.result last_run.exit_code last_run.moved_files last_run.moved_bytes last_run.to_ssd_files
			last_run.skipped last_run.warnings last_run.errors daemon daemon.unit daemon.unit_state daemon.status_text
			daemon.running daemon.pid daemon.fix daemon.config_invalid_since daemon.config_changed metrics metrics.listen metrics.url metrics.served metrics.error metrics.not_served_since run_active run_pid schedule in_schedule schedule_end next_schedule datasets
			disabled_datasets placement placement.dataset placement.enabled placement.ssd_bytes placement.hdd_bytes placement.run_started
			problems problems.kind problems.started problems.warnings problems.errors problems.messages
			problems.messages.level problems.messages.message problems.messages.error problems.messages.fixes open_windows correction_markers unfinished_nights kept_on_ssd kept_on_ssd.path
			kept_on_ssd.until pinned_on_ssd pinned_on_ssd.path days runs runs.kind runs.pools runs.started runs.ended runs.duration_seconds runs.result
			runs.exit_code runs.moved_files runs.moved_bytes runs.to_ssd_files runs.skipped runs.warnings runs.errors`},
		{dryDoc{}, `version time min_age_override_seconds datasets datasets.dataset datasets.status datasets.detail
			datasets.move_files datasets.move_bytes datasets.to_ssd_files datasets.skipped_files datasets.skipped
			datasets.skipped.reason datasets.skipped.files datasets.skipped.ssd_bytes datasets.filesystems
			datasets.skipped_members datasets.skipped_members.name datasets.skipped_members.status
			datasets.skipped_members.detail datasets.skipped_members.fix datasets.files datasets.files.path
			datasets.files.action datasets.files.reason datasets.files.size_bytes datasets.files.ssd_bytes
			total total.move_files total.move_bytes total.to_ssd_files total.skipped_files`},
		{datasetDoc{}, `version time config_path config_exists datasets datasets.dataset datasets.enabled
			datasets.ssd_value_bytes datasets.min_age_seconds datasets.min_size_bytes datasets.max_size_bytes
			datasets.pinned datasets.snapshot_shared datasets.filesystems datasets.reason datasets.fixes pool_findings
			pool_findings.level pool_findings.scope pool_findings.message pool_findings.note pool_findings.fixes
			can_be_added can_be_added.dataset can_be_added.status can_be_added.filesystems can_be_added.reason
			can_be_added.fixes`},
		{configDoc{}, `version time path exists schedule batch batch.max_bytes batch.max_seconds batch.max_open_ratio
			emergency emergency.enabled emergency.start_at_percent emergency.stop_at_percent emergency.min_age_seconds
			emergency.cooldown_seconds rewrite_flags rewrite_flags.physical rewrite_flags.skip_cloned hooks hooks.before
			hooks.after hooks.timeout_seconds metrics metrics.listen datasets`},
		{checkDoc{}, `version time zfs_version kmod_version rewrite_physical rewrite_skip_cloned files_scanned rows
			rows.name rows.type rows.special rows.fill_percent rows.ssd_used_bytes rows.data_limit_bytes rows.special_small_blocks_bytes rows.filesystems
			rows.status findings findings.level findings.scope findings.message findings.note findings.fixes errors
			warnings`},
		{explainDoc{}, `version time paths`},
		{explainErrorDoc{}, `path kind`},
		{explainOutsideDoc{}, `path kind reason detail dataset fix`},
		{explainFileDoc{}, `path kind dataset member size_bytes ssd_bytes hdd_bytes removed_vdev_bytes changed age age_from age_future
			action reason move_bytes partial next_run moves_at pinned kept_path kept_until shared_bytes shared_reason
			shared_with to_ssd_bytes new_writes new_writes_reason`},
		{explainDirDoc{}, `path kind dataset member filesystems files size_bytes ssd_bytes hdd_bytes removed_vdev_bytes
			move_files move_bytes next_run to_ssd_files to_ssd_bytes stays stays.reason stays.files
			stays.ssd_bytes stays.first_moves_at stays.last_moves_at new_writes new_writes_reason file_list
			file_list.path file_list.ssd_bytes file_list.hdd_bytes file_list.action file_list.reason file_list.moves_at`},
		{pinsDoc{}, `version time entries entries.path entries.dataset entries.member entries.kind entries.is_dir
			entries.whole entries.until entries.moves_at entries.status entries.checked entries.files entries.ssd_bytes
			entries.hdd_bytes patterns patterns.dataset patterns.pinned`},
	} {
		got := jsonFields(reflect.TypeOf(tc.v), "")
		if want := strings.Fields(tc.want); !slices.Equal(got, want) {
			t.Errorf("%T fields:\n got %v\nwant %v", tc.v, got, want)
		}
	}
}

// selfTestsPass makes the self tests of the runs pass for the test.
func selfTestsPass(t *testing.T) {
	t.Helper()
	l, o, c := leaseAccess, openat2Access, capsAccess
	t.Cleanup(func() { leaseAccess, openat2Access, capsAccess = l, o, c })
	ok := func() error { return nil }
	leaseAccess, openat2Access, capsAccess = ok, ok, ok
}

// run-once --dry-run --json writes the document once the plan ran, also
// without datasets; a run stopped by a signal or before the plan (self
// test) writes none.
func TestDryRunJSON(t *testing.T) {
	selfTestsPass(t)
	dir := t.TempDir()
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/old\n    enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = dir
	f := zfstest.New(t)
	f.On("zfs version", testdata(t, "zfs-version.txt"))
	f.On(allStatusCmd+" tank", statusJSON(map[string]string{"tank": "ONLINE"}))
	f.OnWindows("")
	f.OnReceived("")
	f.OnMarkers("tank", "")
	var out, logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if code := cmdDryRunJSON(context.Background(), log, &out, &zfs.Client{R: f}, cfg, "", false, nil); code != 0 {
		t.Fatalf("exit %d\n%s", code, &logs)
	}
	m := decode(t, out.Bytes())
	wantAt(t, m, map[string]any{"datasets.0.dataset": "tank/old", "datasets.0.status": "disabled", "total.move_files": 0.0})

	out.Reset()
	if code := cmdDryRunJSON(context.Background(), log, &out, nil, &config.Config{StateDir: dir}, "", false, nil); code != 0 {
		t.Fatalf("tiering off: exit %d", code)
	}
	wantAt(t, decode(t, out.Bytes()), map[string]any{"datasets": []any{}})

	out.Reset()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if cmdDryRunJSON(stopped, log, &out, nil, &config.Config{StateDir: dir}, "", false, nil); out.Len() > 0 {
		t.Errorf("stopped: stdout %q", &out)
	}

	out.Reset()
	leaseAccess = func() error { return &scan.BlindError{Cause: "CAP_LEASE is missing"} }
	if code := cmdDryRunJSON(context.Background(), log, &out, nil, cfg, "", false, nil); code != 1 || out.Len() > 0 {
		t.Errorf("self test failed: exit %d, stdout %q", code, &out)
	}
}

// explain --json with several paths: one document, one entry per path
// in their order, an error entry for a path that cannot be explained
// (exit 1).
func TestExplainJSONPaths(t *testing.T) {
	dir := t.TempDir()
	f := zfstest.New(t)
	f.On("zfs get -j -p mountpoint tiertest/data", zfstest.GetJSON("tiertest/data\tmountpoint\t"+dir+"\t-\n"))
	off := false
	cfg := &config.Config{Datasets: []config.Dataset{{Name: "tiertest/data", Enabled: &off}}}
	c := &zfs.Client{R: f}
	var out, logs bytes.Buffer
	x := &explainer{log: slog.New(slog.NewTextHandler(&logs, nil)), c: c, cfg: cfg, now: time.Now(),
		res: &mover.Resolver{ZFS: c, Datasets: cfg.Datasets, Mountpoints: true}}
	missing := dir + "/nope"
	if code := x.all(context.Background(), []string{dir, missing}, &out); code != 1 {
		t.Errorf("exit %d\n%s", code, &logs)
	}
	m := decode(t, out.Bytes())
	wantAt(t, m, map[string]any{
		"paths.0.path":    dir,
		"paths.0.kind":    "never_moved",
		"paths.0.reason":  "disabled",
		"paths.0.dataset": "tiertest/data",
		"paths.0.fix":     "zfs-tierd config set tiertest/data enabled yes",
		"paths.1":         map[string]any{"path": missing, "kind": "error"},
	})
	if !strings.Contains(logs.String(), "no such file or directory") {
		t.Errorf("error not logged:\n%s", &logs)
	}
}
