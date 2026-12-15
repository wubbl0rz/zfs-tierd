package mover

import (
	"bytes"
	"log/slog"
	"strings"
	"syscall"
	"testing"

	"zfs-tierd/internal/config"
	"zfs-tierd/internal/rewrite"
)

// A file changed during zfs rewrite -P
// whose rewrite without -P failed (the child's zpool sync failed) keeps
// its old birth time, so an incremental send misses the change: it
// counts as failed with an ERROR, not as moved. A successful redo is a
// moved file.
func TestRedoFailedCountsAsFailed(t *testing.T) {
	var buf bytes.Buffer
	e := &Env{Log: slog.New(slog.NewTextHandler(&buf, nil))}
	p := &Plan{Dataset: config.Dataset{Name: "tank/d"}}
	c := &Candidate{}
	res := &Result{}
	if v, _ := e.judge(p, c, rewrite.Outcome{Raced: true, AgainErrno: syscall.EAGAIN, Done: true}, res); v != verdictFailed {
		t.Errorf("failed redo: verdict %v", v)
	}
	if !strings.Contains(buf.String(), `level=ERROR msg="`+RedoFailedMsg+`" dataset=tank/d`) {
		t.Errorf("log:\n%s", buf.String())
	}
	if o := (rewrite.Outcome{Raced: true, AgainErrno: syscall.EAGAIN}); !o.Failed() || o.Err() == nil {
		t.Errorf("outcome: failed %v err %v", o.Failed(), o.Err())
	}
	buf.Reset()
	if v, _ := e.judge(p, c, rewrite.Outcome{Raced: true, Done: true}, res); v != verdictOK || strings.Contains(buf.String(), "ERROR") {
		t.Errorf("redo done: verdict %v\n%s", v, buf.String())
	}
}
