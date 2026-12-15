// Package zfstest provides a fake zfs.Runner for tests.
package zfstest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"strings"
	"sync"
	"testing"

	"zfs-tierd/internal/zfs"
)

// Fake answers commands from a table and records every call. Unknown
// commands fail the test.
type Fake struct {
	t     testing.TB
	resp  map[string]resp
	Calls []string
	// ZdbRaw turns off the zdb name translation (Run).
	ZdbRaw bool
}

type resp struct {
	out    string
	stderr string
	err    bool
}

// New returns an empty Fake.
func New(t testing.TB) *Fake { return &Fake{t: t, resp: map[string]resp{}} }

// On makes cmd (name and args joined by spaces) succeed with out.
func (f *Fake) On(cmd, out string) { f.resp[cmd] = resp{out: out} }

// Responses reports the commands with an answer (true).
func (f *Fake) Responses() map[string]bool {
	m := map[string]bool{}
	for c := range f.resp {
		m[c] = true
	}
	return m
}

// Fail makes cmd fail with stderr.
func (f *Fake) Fail(cmd, stderr string) { f.resp[cmd] = resp{stderr: stderr, err: true} }

// FailOut makes cmd fail with stdout out and no stderr.
func (f *Fake) FailOut(cmd, out string) { f.resp[cmd] = resp{out: out, err: true} }

// Run answers a command. zdb opens a pool as `zdb -e -p <leaf>… <opts>
// <guid> [<object>]`; unless ZdbRaw it is recorded and answered as
// `zdb <opts> <pool> [<object>]`, pool being the one whose answered
// `zpool status -j --json-int <pool>` has that pool_guid.
func (f *Fake) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if name == "zdb" && !f.ZdbRaw {
		args = f.zdbByName(args)
	}
	cmd := strings.Join(append([]string{name}, args...), " ")
	f.Calls = append(f.Calls, cmd)
	r, ok := f.resp[cmd]
	if !ok {
		f.t.Fatalf("unexpected command: %s", cmd)
	}
	if r.err {
		return []byte(r.out), &zfs.CmdError{Cmd: cmd, Err: fmt.Errorf("exit status 1"), Stderr: r.stderr}
	}
	return []byte(r.out), nil
}

func (f *Fake) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	out, err := f.Run(ctx, name, args...)
	if err != nil {
		return err
	}
	return fn(bytes.NewReader(out))
}

// zdbByName is byName with the GUIDs of the answered zpool status -j
// calls.
func (f *Fake) zdbByName(args []string) []string {
	return byName(args, func(guid string) (string, bool) {
		for cmd, r := range f.resp {
			pool, ok := strings.CutPrefix(cmd, statusCmd+" ")
			if !ok || r.err {
				continue
			}
			if g, ok := poolGUID([]byte(r.out), pool); ok && fmt.Sprint(g) == guid {
				return pool, true
			}
		}
		return "", false
	})
}

// GetJSON turns `zfs get -H -p -o name,property,value,source` lines into
// the output of `zfs get -j -p` (zfs.Client.RecursiveProps), keeping the
// order of the datasets.
func GetJSON(tab string) string {
	type prop struct{ name, value, source string }
	var names []string
	props := map[string][]prop{}
	for _, line := range strings.Split(tab, "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 4)
		if len(f) != 4 {
			panic("zfstest.GetJSON: bad line " + line)
		}
		if _, ok := props[f[0]]; !ok {
			names = append(names, f[0])
		}
		props[f[0]] = append(props[f[0]], prop{f[1], f[2], f[3]})
	}
	var b strings.Builder
	b.WriteString(`{"output_version":{"command":"zfs get","vers_major":0,"vers_minor":1},"datasets":{`)
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		pool, _, _ := strings.Cut(n, "/")
		fmt.Fprintf(&b, `%s:{"name":%s,"type":"FILESYSTEM","pool":%s,"createtxg":"1","properties":{`, jsonString(n), jsonString(n), jsonString(pool))
		for j, p := range props[n] {
			if j > 0 {
				b.WriteByte(',')
			}
			typ, data := "", "-"
			switch {
			case p.source == "-":
				typ = "NONE"
			case strings.HasPrefix(p.source, "inherited from "):
				typ, data = "INHERITED", strings.TrimPrefix(p.source, "inherited from ")
			default:
				typ = strings.ToUpper(p.source)
			}
			fmt.Fprintf(&b, `%s:{"value":%s,"source":{"type":%s,"data":%s}}`, jsonString(p.name), jsonString(p.value), jsonString(typ), jsonString(data))
		}
		b.WriteString("}}")
	}
	b.WriteString("}}\n")
	return b.String()
}

// DatasetJSON turns `zfs get -H -p -o property,value,source` lines of one
// dataset into the output of `zfs get -j -p` (zfs.Client.DatasetProps).
func DatasetJSON(dataset, tab string) string {
	var b strings.Builder
	for _, line := range strings.Split(tab, "\n") {
		if line != "" {
			b.WriteString(dataset + "\t" + line + "\n")
		}
	}
	return GetJSON(b.String())
}

func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// OnWindows answers zfs.Client.OpenWindows: lines are "<dataset>\t<journal>"
// (journals without tab or newline).
func (f *Fake) OnWindows(lines string) {
	var names strings.Builder
	for _, line := range strings.Split(lines, "\n") {
		if line == "" {
			continue
		}
		ds, j, _ := strings.Cut(line, "\t")
		names.WriteString(ds + "\n")
		f.On("zfs get -H -p -o value,source zfs-tierd:window "+ds, j+"\tlocal\n")
	}
	f.On(WindowsCmd, names.String())
}

// OnReceived answers zfs.Client.ReceivedWindows: lines are
// "<dataset>\t<property>\t<value>" of the received properties.
func (f *Fake) OnReceived(lines string) {
	var names strings.Builder
	for _, line := range strings.Split(lines, "\n") {
		if line == "" {
			continue
		}
		fs := strings.SplitN(line, "\t", 3)
		names.WriteString(fs[0] + "\t" + fs[1] + "\n")
		f.On("zfs get -H -p -o value,source "+fs[1]+" "+fs[0], fs[2]+"\treceived\n")
	}
	f.On(ReceivedCmd, names.String())
}

// OnMarkers answers zfs.Client.Markers of pool: lines are
// "<dataset>\t<value>\t<source>".
func (f *Fake) OnMarkers(pool, lines string) {
	var b strings.Builder
	for _, line := range strings.Split(lines, "\n") {
		if line == "" {
			continue
		}
		fs := strings.SplitN(line, "\t", 3)
		b.WriteString(fs[0] + "\t" + fs[2] + "\n")
		f.On("zfs get -H -p -o value,source "+zfs.PropPending+" "+fs[0], fs[1]+"\t"+fs[2]+"\n")
	}
	f.On(zfs.MarkersCmd+pool, b.String())
}

// OnGUIDs answers zfs.Client.DatasetGUIDs of pool: lines are
// "<dataset>\t<guid>".
func (f *Fake) OnGUIDs(pool, lines string) {
	f.On(zfs.GUIDsCmd+pool, lines)
}

// The listings of OpenWindows and ReceivedWindows.
const (
	WindowsCmd  = "zfs get -H -s local -t filesystem -o name zfs-tierd:window"
	ReceivedCmd = "zfs get -H -s received -t filesystem -o name,property zfs-tierd:window,special_small_blocks"
)

// Plain wraps the runner of a test written against `zdb <opts> <pool>`:
// zdb -e calls (zfs.Client opens every pool so) reach r by pool name.
// The GUIDs come from the `zpool status -j --json-int <pool>` answers
// of r; a pool r does not answer gets a status of its own, with no
// special vdev, from Plain.
func Plain(r zfs.Runner) zfs.Runner { return &plain{r: r, guids: map[string]string{}} }

type plain struct {
	r     zfs.Runner
	mu    sync.Mutex
	guids map[string]string // pool GUID → name
}

const statusCmd = "zpool status -j --json-int"

func (p *plain) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if pool, ok := p.status(name, args); ok {
		out, err := p.r.Run(ctx, name, args...)
		if g, ok := poolGUID(out, pool); err == nil && ok {
			p.note(g, pool)
			return out, nil
		}
		return p.own(pool), nil
	}
	return p.r.Run(ctx, name, p.args(name, args)...)
}

func (p *plain) Stream(ctx context.Context, fn func(io.Reader) error, name string, args ...string) error {
	return p.r.Stream(ctx, fn, name, p.args(name, args)...)
}

// status returns the pool of a zpool status -j call.
func (p *plain) status(name string, args []string) (string, bool) {
	pool, ok := strings.CutPrefix(strings.Join(append([]string{name}, args...), " "), statusCmd+" ")
	return pool, ok && !strings.Contains(pool, " ")
}

func (p *plain) note(guid uint64, pool string) {
	p.mu.Lock()
	p.guids[fmt.Sprint(guid)] = pool
	p.mu.Unlock()
}

// own is the status of a pool r does not answer: one file vdev.
func (p *plain) own(pool string) []byte {
	h := fnv.New64a()
	h.Write([]byte(pool))
	g := h.Sum64() | 1
	p.note(g, pool)
	return fmt.Appendf(nil, `{"pools":{%[1]q:{"name":%[1]q,"pool_guid":%[2]d,"vdevs":{%[1]q:{"name":%[1]q,"vdev_type":"root","guid":%[2]d,`+
		`"vdevs":{"/dev/zfstest/%[1]s":{"name":"/dev/zfstest/%[1]s","vdev_type":"file","guid":%[3]d,"class":"normal","state":"ONLINE","path":"/dev/zfstest/%[1]s"}}}}}}}`,
		pool, g, g+2)
}

// args turns zdb -e args into the by-name form (Fake.Run).
func (p *plain) args(name string, args []string) []string {
	if name != "zdb" || len(args) == 0 || args[0] != "-e" {
		return args
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return byName(args, func(guid string) (string, bool) { pool, ok := p.guids[guid]; return pool, ok })
}

// poolGUID returns the pool_guid of pool in a zpool status -j output.
func poolGUID(out []byte, pool string) (uint64, bool) {
	var st struct {
		Pools map[string]struct {
			PoolGUID uint64 `json:"pool_guid"`
		} `json:"pools"`
	}
	if json.Unmarshal(out, &st) != nil {
		return 0, false
	}
	p, ok := st.Pools[pool]
	return p.PoolGUID, ok && p.PoolGUID != 0
}

// byName returns zdb -e args with -e, the -p pairs and the pool GUID
// replaced by the pool name pool(guid); args as they are if unknown.
func byName(args []string, pool func(guid string) (string, bool)) []string {
	if len(args) == 0 || args[0] != "-e" {
		return args
	}
	i := 1
	for i+1 < len(args) && args[i] == "-p" {
		i += 2
	}
	var opts []string
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		opts = append(opts, args[i])
		i++
	}
	if i == len(args) {
		return args
	}
	// "<GUID>/<dataset>" names a dataset (zdb -ddddd).
	guid, rest, ds := strings.Cut(args[i], "/")
	name, ok := pool(guid)
	if !ok {
		return args
	}
	if ds {
		name += "/" + rest
	}
	return append(append(opts, name), args[i+1:]...)
}

// GUIDOf is the dataset GUID the test trees give name.
func GUIDOf(name string) string {
	h := fnv.New64a()
	h.Write([]byte(name))
	return fmt.Sprint(h.Sum64() | 1)
}
