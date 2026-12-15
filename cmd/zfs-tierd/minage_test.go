package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/ui"
)

func TestMinAgeFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want time.Duration
	}{
		{[]string{"run-once", "--now", "--min-age", "2h"}, 2 * time.Hour},
		{[]string{"--min-age", "7d", "run-once"}, 7 * 24 * time.Hour},
		{[]string{"run-once", "--min-age=1d12h"}, 36 * time.Hour},
		{[]string{"run-once", "--min-age", "0"}, 0},
		{[]string{"dry-run", "--min-age", "1m", "-v"}, time.Minute},
	} {
		o, code, done, _, errs := parse(tc.args...)
		if done || code != 0 || o.minAge == nil || time.Duration(*o.minAge) != tc.want {
			t.Errorf("%v: done %v code %d minAge %v stderr %q", tc.args, done, code, o.minAge, errs)
		}
	}
	if o, _, done, _, _ := parse("run-once", "--now"); done || o.minAge != nil {
		t.Errorf("run-once without --min-age: minAge %v", o.minAge)
	}
	for _, tc := range []struct {
		args []string
		msg  string
	}{
		{[]string{"daemon", "--min-age", "2h"}, "flag --min-age is not valid for daemon"},
		{[]string{"--min-age", "2h", "daemon"}, "flag --min-age is not valid for daemon"},
		{[]string{"move", "--target", "hdd", "--min-age", "2h", "/x"}, "flag --min-age is not valid for move"},
		{[]string{"check", "--min-age", "2h"}, "flag --min-age is not valid for check"},
		{[]string{"recover", "--min-age", "2h"}, "flag --min-age is not valid for recover"},
		{[]string{"config", "add", "--min-age", "2h", "a/b"}, "flag --min-age is not valid for config add"},
		{[]string{"run-once", "--min-age", "2x"}, `--min-age: invalid duration "2x" (e.g. 24h, 7d, 0)`},
		{[]string{"run-once", "--min-age", "-1h"}, `--min-age: negative duration "-1h"`},
		{[]string{"dry-run", "--min-age", ""}, "--min-age: empty duration"},
		{[]string{"dry-run", "--min-age"}, "flag --min-age needs a value: --min-age DURATION"},
	} {
		_, code, done, _, errs := parse(tc.args...)
		if !done || code != 2 || !strings.HasPrefix(errs, "zfs-tierd: ") || !strings.Contains(strings.SplitN(errs, "\n", 2)[0], tc.msg) {
			t.Errorf("%v: code %d done %v stderr %q, want %q", tc.args, code, done, errs, tc.msg)
		}
	}
	for _, name := range []string{"run-once", "dry-run"} {
		if h := findCommand(name).helpText(); !strings.Contains(h, "--min-age DURATION") {
			t.Errorf("%s help lacks --min-age:\n%s", name, h)
		}
	}
}

func minAgeCfg(ages ...time.Duration) *config.Config {
	cfg := &config.Config{}
	for i, a := range ages {
		d := config.Dataset{Name: "tiertest/d" + string(rune('a'+i))}
		d.Rules.MinAge = config.Duration(a)
		d.Rules.Pinned = []string{"*.db"}
		d.Rules.MinSize = 4096
		cfg.Datasets = append(cfg.Datasets, d)
	}
	return cfg
}

func TestOverrideMinAge(t *testing.T) {
	cfg := minAgeCfg(24*time.Hour, 24*time.Hour)
	var logBuf, outBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	o := config.Duration(2 * time.Hour)
	overrideMinAge(log, ui.New(&outBuf, &outBuf, false, false, false), cfg, &o)
	for _, d := range cfg.Datasets {
		if time.Duration(d.Rules.MinAge) != 2*time.Hour || len(d.Rules.Pinned) != 1 || d.Rules.MinSize != 4096 {
			t.Errorf("%s: rules %+v", d.Name, d.Rules)
		}
	}
	if got := outBuf.String(); got != "min_age overridden: 2h (config: 24h)\n" {
		t.Errorf("human output %q", got)
	}
	for _, want := range []string{
		`msg="min_age overridden for this run" dataset=tiertest/da min_age=2h config_min_age=24h`,
		`msg="min_age overridden for this run" dataset=tiertest/db min_age=2h config_min_age=24h`,
	} {
		if !strings.Contains(logBuf.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logBuf.String())
		}
	}

	// Different config values: one line per dataset; 0 overrides too.
	cfg = minAgeCfg(24*time.Hour, 7*24*time.Hour)
	outBuf.Reset()
	o = 0
	overrideMinAge(log, ui.New(&outBuf, &outBuf, false, false, false), cfg, &o)
	want := "min_age overridden for tiertest/da: 0 (config: 24h)\nmin_age overridden for tiertest/db: 0 (config: 7d)\n"
	if outBuf.String() != want {
		t.Errorf("human output %q, want %q", outBuf.String(), want)
	}
	for _, d := range cfg.Datasets {
		if d.Rules.MinAge != 0 {
			t.Errorf("%s: min_age %v", d.Name, d.Rules.MinAge)
		}
	}

	// No flag: nothing changes, nothing printed or logged.
	cfg = minAgeCfg(24 * time.Hour)
	outBuf.Reset()
	logBuf.Reset()
	overrideMinAge(log, ui.New(&outBuf, &outBuf, false, false, false), cfg, nil)
	if cfg.Datasets[0].Rules.MinAge != config.Duration(24*time.Hour) || outBuf.Len() != 0 || logBuf.Len() != 0 {
		t.Errorf("without override: min_age %v, out %q, log %q", cfg.Datasets[0].Rules.MinAge, outBuf.String(), logBuf.String())
	}
}
