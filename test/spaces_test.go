//go:build integration

package test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestSpacesInDatasetNames: configured datasets whose names contain a
// space or ": " (valid in ZFS). dataset add writes and edits
// the config (YAML quotes where needed), says "already configured" for
// a name it has, and run-once moves the files.
func TestSpacesInDatasetNames(t *testing.T) {
	pool := testPool(t, "spaces", 12, "h1", "special", "mirror", "s1", "s2")
	sp := mkds(t, pool+"/sp ace")
	co := mkds(t, pool+"/co: lon")
	cfg := filepath.Join(t.TempDir(), "config.yaml")

	h := human(t, "--config", cfg, "dataset", "add", sp)
	if h.code != 0 || !strings.Contains(h.stdout, "wrote "+cfg+" (1 dataset)\n") {
		t.Fatalf("dataset add: %s", h)
	}
	if got := configDatasets(t, cfg); !slices.Equal(got, []string{sp}) {
		t.Fatalf("config datasets: %q", got)
	}
	// Edit the existing config: add the second one, the first one is
	// already there.
	h = human(t, "--config", cfg, "dataset", "add", sp, co)
	if h.code != 0 || !strings.Contains(h.stdout, "'"+sp+"': already configured\n") ||
		!strings.Contains(h.stdout, "added '"+co+"' to "+cfg+" (2 datasets)") {
		t.Fatalf("dataset add to the config: %s", h)
	}
	if got := configDatasets(t, cfg); !slices.Equal(got, []string{sp, co}) {
		text, _ := os.ReadFile(cfg)
		t.Fatalf("config datasets: %q\n%s", got, text)
	}
	if h = human(t, "--config", cfg, "check"); h.code != 0 {
		t.Errorf("check: %s", h)
	}

	// dataset add writes the default min_age (24h); these files are new.
	text, _ := os.ReadFile(cfg)
	if strings.Count(string(text), "      min_age: 24h\n") != 2 {
		t.Fatalf("config without min_age 24h:\n%s", text)
	}
	if err := os.WriteFile(cfg, []byte(strings.ReplaceAll(string(text), "min_age: 24h", "min_age: 0")), 0o600); err != nil {
		t.Fatal(err)
	}
	mnt := "/var/tmp/" + pool + "/mnt/"
	writeRandom(t, mnt+"sp ace/a b.bin", 2*MiB)
	writeRandom(t, mnt+"co: lon/c.bin", 3*MiB)
	run(t, "zpool", "sync", pool)
	// Older than the correction run's ctime tolerance (shortened to 1 s),
	// so the files count as written before the window.
	time.Sleep(1100 * time.Millisecond)
	h = humanWith(t, []string{shortCtimeTolerance}, "--config", cfg, "--now", "run-once")
	if h.code != 0 || !strings.Contains(h.stdout, "moved 2 files, 5.0 MiB") {
		t.Fatalf("run-once: %s", h)
	}
	expectPlaces(t, placementPool(t, pool, sp, mnt+"sp ace"), map[string]place{"a b.bin": onHDD})
	expectPlaces(t, placementPool(t, pool, co, mnt+"co: lon"), map[string]place{"c.bin": onHDD})
}
