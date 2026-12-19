package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"zfs-tierd/internal/check"
	"zfs-tierd/internal/config"
	"zfs-tierd/internal/emergency"
	"zfs-tierd/internal/fsx"
	"zfs-tierd/internal/metrics"
	"zfs-tierd/internal/mover"
	"zfs-tierd/internal/runlog"
	"zfs-tierd/internal/ui"
	"zfs-tierd/internal/zfs"
)

const (
	// metricsCacheTTL: a scrape within this time of the last one gets
	// its answer again, so a burst of scrapes runs zpool and zfs once.
	metricsCacheTTL = 10 * time.Second
	// metricsGatherTimeout bounds the zpool and zfs commands of a scrape.
	metricsGatherTimeout = 20 * time.Second
	// metricsRetry: how often the daemon tries again to listen after
	// it failed (an address that is not up yet at boot).
	metricsRetry = 30 * time.Second
	// metricsMarkName is the file next to the daemon lock that tells
	// status and check where the daemon serves the metrics.
	metricsMarkName = "zfs-tierd-metrics.json"
	// metricsMaxConns bounds the connections served at once; the rest
	// wait in the kernel's backlog, so a flood takes no file descriptors
	// or memory from the runs.
	metricsMaxConns = 8
	// metricsHeaderTimeout frees the slot of a client that sends no
	// request: a few of them must not delay a scrape past Prometheus'
	// 10 s timeout.
	metricsHeaderTimeout = time.Second
)

// Messages about the metrics endpoint, the same in the daemon, check
// and the runs.
const (
	metricsNotServedMsg = "metrics not served"
	metricsListenFix    = "zfs-tierd config set metrics.listen HOST:PORT"
)

// gatherMetrics reads what a scrape shows. Like status it runs only
// `zpool status -j` per pool and one `zfs get` of the open windows,
// and reads the state files: no zdb, no file of the pools.
func gatherMetrics(ctx context.Context, log *slog.Logger, c *zfs.Client, cfg *config.Config, now time.Time) metrics.Data {
	d := metrics.Data{Version: version}
	st, err := emergency.Load(emergency.Path(cfg.StateDir))
	if err != nil {
		log.Debug("metrics: cannot read the emergency state", "err", err)
	}
	windows := map[string]int{}
	ws, err := c.OpenWindows(ctx)
	if err != nil {
		log.Debug("metrics: cannot list open windows", "err", err)
	}
	for _, w := range ws {
		pool, _, _ := strings.Cut(w.Dataset, "/")
		windows[pool]++
	}
	pools := statusPools(cfg)
	for _, pool := range pools {
		p := metrics.Pool{Name: pool, OpenWindows: windows[pool]}
		ps := poolStatus{pool: pool}
		ps.trend, ps.hasTrend = st.Trend(pool)
		sp, err := readSpace(ctx, c, pool)
		if err != nil {
			log.Debug("metrics: cannot read the pool", "pool", pool, "err", err)
		} else {
			ps.sp = sp.ssd
			p.HasSpace, p.HDDUsed, p.HDDSize = true, sp.hddUsed, sp.hddSize
			if !ps.noSSD() {
				p.HasSSD, p.SSDUsed, p.SSDLimit = true, sp.ssd.Alloc, sp.ssd.DataLimit()
			}
		}
		p.FullDays, p.HasFullDays = fullDays(ps, p.HasSpace && !p.HasSSD)
		d.Pools = append(d.Pools, p)
	}
	// A window on a pool without a configured dataset is still open.
	for _, pool := range sortedPools(windows) {
		if !slices.Contains(pools, pool) {
			d.Pools = append(d.Pools, metrics.Pool{Name: pool, OpenWindows: windows[pool], WindowsOnly: true})
		}
	}

	runs, err := runlog.Load(cfg.StateDir)
	if err != nil {
		log.Debug("metrics: cannot read the run history", "err", err)
	}
	for _, ds := range cfg.Datasets {
		if !ds.IsEnabled() {
			continue
		}
		if p, r := runlog.PlacedOf(runs, ds.Name); p != nil {
			d.Datasets = append(d.Datasets, metrics.Dataset{Pool: ds.Pool(), Name: ds.Name, SSD: p.SSD, HDD: p.HDD,
				At: r.Started.Unix()})
		}
	}
	t, err := metrics.LoadTotals(cfg.StateDir)
	if err != nil {
		log.Debug("metrics: cannot read the totals", "err", err)
	}
	d.Totals = t
	d.Runs = lastRuns(runs, t)
	if p, err := runlog.LoadProblems(cfg.StateDir); err != nil {
		log.Debug("metrics: cannot read the problems", "err", err)
	} else if p != nil {
		d.Problems = &metrics.Problems{Warnings: p.Warnings, Errors: p.Errors}
	}
	d.Pinned = pinnedEntries(log, cfg.StateDir, now)
	return d
}

// fullDays is the SSD FULL forecast of status as a number: 0 when full,
// +Inf when not growing; ok false while unknown or without an SSD.
func fullDays(ps poolStatus, noSSD bool) (float64, bool) {
	switch {
	case noSSD:
		return 0, false
	case ps.full():
		return 0, true
	case ps.fullNights() > 0:
		return 0, false
	case ps.trend.NightPerDay <= 0:
		return math.Inf(1), true
	}
	return ps.trend.FullDays, true
}

// metricsKinds are the kinds of runs the metrics show, in order.
var metricsKinds = []string{runlog.KindNight, runlog.KindEmergency, runlog.KindManual, runlog.KindMove}

// lastRuns is the last run of each kind: from the totals, or from the
// history where it has a newer one (runs before the totals existed).
func lastRuns(runs []runlog.Run, t *metrics.Totals) []metrics.Run {
	last := map[string]metrics.Last{}
	for k, l := range t.Last {
		last[k] = l
	}
	for _, r := range runs {
		if l, ok := last[r.Kind]; !ok || r.Started.After(l.Started) {
			last[r.Kind] = metrics.Last{Started: r.Started, Ended: r.Ended, Result: r.Result}
		}
	}
	var out []metrics.Run
	for _, k := range metricsKinds {
		if l, ok := last[k]; ok {
			out = append(out, metrics.Run{Kind: k, Ended: l.Ended.Unix(), Duration: l.Ended.Sub(l.Started).Seconds(),
				OK: l.Result == runlog.ResultOK})
		}
	}
	return out
}

// pinnedEntries counts the entries of the keep list that have not
// expired at now.
func pinnedEntries(log *slog.Logger, stateDir string, now time.Time) int {
	keep, err := mover.LoadKeep(stateDir)
	if err != nil {
		log.Debug("metrics: cannot read the keep list", "err", err)
	}
	n := 0
	for _, e := range keep {
		if !e.Expired(now) {
			n++
		}
	}
	return n
}

func sortedPools(m map[string]int) []string {
	var ps []string
	for p := range m {
		ps = append(ps, p)
	}
	slices.Sort(ps)
	return ps
}

// metricsURL is the address of the metrics at listen.
func metricsURL(listen string) string { return "http://" + listen + "/metrics" }

// metricsMark is what the daemon tells status and check about its
// metrics endpoint.
type metricsMark struct {
	// Listen is metrics.listen; Addr where it listens ("": it does not).
	Listen string `json:"listen"`
	Addr   string `json:"addr,omitempty"`
	// Err is why it does not listen, since Since.
	Err   string    `json:"err,omitempty"`
	Since time.Time `json:"since"`
}

// metricsMarkPath is the marker next to the daemon lock of lockPath.
func metricsMarkPath(lockPath string) string {
	return filepath.Join(filepath.Dir(lockPath), metricsMarkName)
}

// readMetricsMark reads the marker at path; ok is false without one.
func readMetricsMark(path string) (m metricsMark, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &m) != nil || m.Listen == "" {
		return metricsMark{}, false
	}
	return m, true
}

// daemonMetricsMark is the running daemon's marker for listen (ok
// false: no daemon, metrics off, or another address).
func daemonMetricsMark(log *slog.Logger, lockPath, listen string) (metricsMark, bool) {
	if lockPath == "" || listen == "" {
		return metricsMark{}, false
	}
	if _, running := runActive(log, filepath.Join(filepath.Dir(lockPath), daemonLockName)); !running {
		return metricsMark{}, false
	}
	m, ok := readMetricsMark(metricsMarkPath(lockPath))
	if !ok || m.Listen != listen {
		return metricsMark{}, false
	}
	return m, true
}

// metricsFindings are the findings about the metrics of cfg at level:
// the running daemon that cannot listen (mark, ok from
// daemonMetricsMark). Only the daemon's own log has it as an error:
// check and the other runs report a fault of the daemon, not their own.
func metricsFindings(cfg *config.Config, mark metricsMark, ok bool, level slog.Level) []check.Finding {
	l := cfg.Metrics.Listen
	if l == "" || !ok || mark.Err == "" {
		return nil
	}
	return []check.Finding{{Level: level, Msg: metricsNotServedMsg,
		Attrs: []any{"listen", l, "err", mark.Err}, Fix: []string{metricsListenFix}}}
}

// logMetricsFindings logs what check reports about the metrics (the
// runs at their start) at level.
func logMetricsFindings(ctx context.Context, log *slog.Logger, cfg *config.Config, lockPath string, level slog.Level) {
	m, ok := daemonMetricsMark(log, lockPath, cfg.Metrics.Listen)
	r := &check.Report{Findings: metricsFindings(cfg, m, ok, level)}
	r.Log(ctx, log)
}

// metricsText is the metrics line of status ("": metrics off).
func metricsText(listen string, mark metricsMark, ok bool, now time.Time) string {
	switch {
	case listen == "":
		return ""
	case ok && mark.Err != "":
		return listen + ", not served since " + ui.WhenAt(mark.Since.In(now.Location()), now)
	}
	return metricsURL(listen)
}

// metricsServer serves /metrics for the daemon on metrics.listen of
// the config it was given last.
type metricsServer struct {
	log *slog.Logger
	// gather renders a scrape of cfg.
	gather   func(ctx context.Context, cfg *config.Config) []byte
	markPath string // "": no marker
	retry    time.Duration
	ttl      time.Duration
	maxConns int

	mu      sync.Mutex
	cfg     *config.Config
	listen  string // metrics.listen in effect
	srv     *http.Server
	addr    string // where srv listens
	timer   *time.Timer
	gen     int // a retry of an older generation does nothing
	lastErr string

	// scrapeMu serializes the scrapes: one gathers, the others reuse it.
	scrapeMu sync.Mutex
	cachedAt time.Time
	cacheCfg *config.Config
	body     []byte
}

func newMetricsServer(log *slog.Logger, markPath string, gather func(ctx context.Context, cfg *config.Config) []byte) *metricsServer {
	return &metricsServer{log: log, gather: gather, markPath: markPath, retry: metricsRetry, ttl: metricsCacheTTL,
		maxConns: metricsMaxConns}
}

// apply serves the metrics of cfg (nil: off): a new metrics.listen
// closes the old listener and opens the new one.
func (m *metricsServer) apply(cfg *config.Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = cfg
	want := ""
	if cfg != nil {
		want = cfg.Metrics.Listen
	}
	if want == m.listen {
		return
	}
	old := m.listen
	m.stopLocked()
	m.listen, m.lastErr = want, ""
	if want == "" {
		m.writeMark(nil)
		if old != "" {
			m.log.Info("metrics off")
		}
		return
	}
	m.listenLocked(m.gen)
}

// addrNow is where the metrics are served ("": not).
func (m *metricsServer) addrNow() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addr
}

// close stops serving and removes the marker.
func (m *metricsServer) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	m.listen = ""
	m.writeMark(nil)
}

func (m *metricsServer) stopLocked() {
	m.gen++
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	if m.srv != nil {
		// Close, not Shutdown: the port must be free for a rebind now.
		m.srv.Close()
		m.srv, m.addr = nil, ""
	}
}

// listenLocked opens the listener of m.listen; a failure is logged
// once per error and tried again every m.retry.
func (m *metricsServer) listenLocked(gen int) {
	ln, err := net.Listen(listenNetwork(m.listen), m.listen)
	if err != nil {
		if err.Error() != m.lastErr {
			m.lastErr = err.Error()
			m.log.Error(metricsNotServedMsg+": retrying every "+ui.Duration(m.retry), "listen", m.listen, "err", err,
				"fix", metricsListenFix)
			m.writeMark(&metricsMark{Listen: m.listen, Err: err.Error(), Since: time.Now()})
		} else {
			m.log.Debug(metricsNotServedMsg, "listen", m.listen, "err", err)
		}
		m.timer = time.AfterFunc(m.retry, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.gen == gen {
				m.listenLocked(gen)
			}
		})
		return
	}
	m.lastErr = ""
	m.srv = &http.Server{
		Handler:           m,
		ReadHeaderTimeout: metricsHeaderTimeout,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      metricsGatherTimeout + 10*time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          slog.NewLogLogger(m.log.Handler(), slog.LevelDebug),
	}
	// One request per connection: an idle keep-alive would hold a slot.
	m.srv.SetKeepAlivesEnabled(false)
	m.addr = ln.Addr().String()
	m.log.Info("metrics served", "url", metricsURL(m.addr))
	m.writeMark(&metricsMark{Listen: m.listen, Addr: m.addr, Since: time.Now()})
	go m.srv.Serve(newLimitListener(ln, m.maxConns))
}

// listenNetwork is the network to listen on at listen: tcp4 for an
// IPv4 address, as Go serves 0.0.0.0 on IPv6 too, past a firewall
// that filters only IPv4.
func listenNetwork(listen string) string {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return "tcp"
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is4() {
		return "tcp4"
	}
	return "tcp"
}

// limitListener accepts at most cap(sem) connections at once.
type limitListener struct {
	net.Listener
	sem  chan struct{}
	done chan struct{}
	once sync.Once
}

func newLimitListener(ln net.Listener, n int) *limitListener {
	return &limitListener{Listener: ln, sem: make(chan struct{}, n), done: make(chan struct{})}
}

// Accept waits for a free slot before it takes a connection.
func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.sem <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &limitConn{Conn: c, release: func() { <-l.sem }}, nil
}

func (l *limitListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// limitConn frees its slot when it is closed.
type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// writeMark writes mk to the marker file, or removes it for nil.
func (m *metricsServer) writeMark(mk *metricsMark) {
	if m.markPath == "" {
		return
	}
	var err error
	if mk == nil {
		err = os.Remove(m.markPath)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		var b []byte
		if b, err = json.Marshal(mk); err == nil {
			err = fsx.WriteAtomic(m.markPath, append(b, '\n'), 0o600)
		}
	}
	if err != nil {
		m.log.Warn("cannot update the metrics state for status", "path", m.markPath, "err", err)
	}
}

// ServeHTTP answers GET /metrics; every other path is 404.
func (m *metricsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body := m.scrape()
	if body == nil {
		http.Error(w, "no config", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", metrics.ContentType)
	w.Write(body)
}

// scrape returns the metrics, from the cache while it is fresh. The
// gather is not tied to the request: a scraper that hangs up does not
// waste it.
func (m *metricsServer) scrape() []byte {
	m.mu.Lock()
	cfg := m.cfg
	m.mu.Unlock()
	if cfg == nil {
		return nil
	}
	m.scrapeMu.Lock()
	defer m.scrapeMu.Unlock()
	if m.body != nil && m.cacheCfg == cfg && time.Since(m.cachedAt) < m.ttl {
		return m.body
	}
	ctx, cancel := context.WithTimeout(context.Background(), metricsGatherTimeout)
	defer cancel()
	m.body, m.cacheCfg, m.cachedAt = m.gather(ctx, cfg), cfg, time.Now()
	return m.body
}
