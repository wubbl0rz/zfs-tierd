package main

import (
	"testing"
	"time"

	"zfs-tierd/internal/config"
)

// The emergency run's config: only the pool's datasets, emergency
// min_age, the daemon's config untouched.
func TestEmergencyConfig(t *testing.T) {
	cfg, err := config.Parse([]byte("schedule: \"02:00-06:00\"\ndatasets:\n  - name: tank/a\n    rules:\n      pinned: [\"*.tmp\"]\n" +
		"  - name: other/b\n  - name: tank/c\n    enabled: false\n  - name: tank/d\n    rules:\n      min_age: 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := emergencyPools(cfg); len(got) != 2 || got[0] != "tank" || got[1] != "other" {
		t.Errorf("pools %v", got)
	}
	ec := emergencyConfig(cfg, "tank", config.Duration(time.Hour), false)
	if len(ec.Datasets) != 3 || ec.Datasets[0].Name != "tank/a" || ec.Datasets[1].Name != "tank/c" || ec.Datasets[1].IsEnabled() ||
		ec.Datasets[0].Rules.MinAge != config.Duration(time.Hour) || ec.Datasets[2].Rules.MinAge != 0 {
		t.Errorf("emergency config %+v", ec.Datasets)
	}
	// A shorter dataset min_age wins, --min-age (force) sets every one.
	if f := emergencyConfig(cfg, "tank", config.Duration(2*time.Hour), true); f.Datasets[2].Rules.MinAge != config.Duration(2*time.Hour) {
		t.Errorf("forced min_age %+v", f.Datasets[2].Rules)
	}
	ec.Datasets[0].Rules.Pinned[0] = "changed"
	if cfg.Datasets[0].Rules.MinAge != config.DefaultMinAge || cfg.Datasets[0].Rules.Pinned[0] != "*.tmp" || len(cfg.Datasets) != 4 {
		t.Errorf("daemon config changed: %+v", cfg.Datasets)
	}
}

func TestEmergencyDeadline(t *testing.T) {
	s := sched(t, "02:00-06:00")
	if d := emergencyDeadline(s, at(0, 12, 0)); !d.Equal(at(1, 2, 0)) {
		t.Errorf("outside: %v", d)
	}
	if d := emergencyDeadline(s, at(0, 3, 0)); !d.Equal(at(0, 6, 0)) {
		t.Errorf("inside: %v", d)
	}
}

// The terminal lines of an emergency run: the fill from → to, in
// percent of the data limit.
func TestEmergencyLines(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{emergencyStartLine("tank", 92.4, 75), "emergency run on tank: SSD 92% → 75%"},
		{emergencyEndLine("tank", "done", 12<<30, 92.4, 74.2), "emergency run on tank: done, moved 12.0 GiB, SSD 92% → 74%"},
		{emergencyDryLine("tank", 92.4, 75, config.Duration(time.Hour), 12<<30),
			"emergency run on tank: SSD 92% → 75%, files older than 1h, up to 12.0 GiB"},
	} {
		if tc.got != tc.want {
			t.Errorf("%q, want %q", tc.got, tc.want)
		}
	}
}
