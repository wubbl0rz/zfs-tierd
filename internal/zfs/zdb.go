package zfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Class says where a block lives.
type Class uint8

const (
	ClassHDD Class = iota + 1 // only on normal vdevs
	ClassSSD                  // at least one copy on a special vdev
	// ClassUnknown: no copy on a special vdev, but one on an indirect
	// (removed) vdev: zpool remove copied it to another vdev, which one
	// only the remap table knows. Never moved or corrected.
	ClassUnknown
)

func (c Class) String() string {
	switch c {
	case ClassHDD:
		return "hdd"
	case ClassSSD:
		return "ssd"
	case ClassUnknown:
		return "unknown"
	}
	return "?"
}

// Extent is a contiguous byte range of a file whose blocks share a class
// and lie on the same side of every cut of the Layout (Layout.Cuts).
type Extent struct {
	Offset, Length uint64
	// Birth is the highest physical birth txg of its blocks (zdb
	// "birth=<logical>L/<physical>P": where and when the block was
	// written; zfs rewrite -P keeps the logical one, measured
	// 2026-12-05). Compare it only with a txg that was a cut of the
	// inventory: then every block of the extent is on the same side.
	Birth uint64
	Class Class
	// Cloned: the blocks are block-cloned (cp --reflink, copy_file_range):
	// their DVA is in the pool's block reference table (Placement.Cloned),
	// so another file or dataset references the same copy.
	Cloned bool
}

// String is "{offset length class birth}", with " cloned" for cloned
// blocks.
func (e Extent) String() string {
	c := ""
	if e.Cloned {
		c = " cloned"
	}
	return fmt.Sprintf("{%d %d %s %d%s}", e.Offset, e.Length, e.Class, e.Birth, c)
}

// DVA is the location of a block: top-level vdev and offset (the first
// DVA of a block pointer; the BRT is keyed by it).
type DVA struct {
	Vdev, Offset uint64
}

// Placement is what the inventory needs to know about the pool's vdevs to
// classify a block.
type Placement struct {
	// Special are the IDs of the special top-level vdevs.
	Special map[uint64]bool
	// Indirect are the IDs of removed (indirect) top-level vdevs
	// (IndirectIDs): a block whose DVAs name one and no special vdev is
	// ClassUnknown.
	Indirect map[uint64]bool
	// Cloned are the DVAs in the block reference table (ClonedBlocks);
	// nil: none.
	Cloned BRT
}

// Layout tells the inventory how to merge blocks: the cuts – txgs that
// split extents. Two neighbouring blocks merge only if, for every cut,
// both were born at or before it or both after it (night start txg,
// createtxg of a clone origin or of the newest snapshot).
type Layout struct {
	Cuts []uint64
}

// side returns the number of cuts below birth: blocks with the same
// side are on the same side of every cut.
func (l Layout) side(birth uint64) int {
	n := 0
	for _, c := range l.Cuts {
		if birth > c {
			n++
		}
	}
	return n
}

// FileMap is the block placement of one file (ZFS object). Embedded
// blocks (data inside the block pointer) and holes have no placement and
// are not listed; a file whose data is all embedded is reported by
// Want.Embedded instead.
type FileMap struct {
	Obj     uint64
	Extents []Extent
}

// SSDBytes returns the bytes of the file that still live on the SSD.
func (f FileMap) SSDBytes() uint64 {
	var n uint64
	for _, e := range f.Extents {
		if e.Class == ClassSSD {
			n += e.Length
		}
	}
	return n
}

// FormatError reports zdb output the parser does not understand. zdb is a
// debugging tool without a stable format, so the parser never guesses.
type FormatError struct {
	Line int
	Text string
	Msg  string
	// Ended: the output ended too early. ExecRunner.Stream then waits
	// for zdb to exit and, if it exited 0, sets Exited and its Stderr (a
	// failed zdb is a *CmdError instead).
	Ended, Exited bool
	Stderr        string
}

func (e *FormatError) Error() string {
	s := fmt.Sprintf("zdb output line %d: %s: %q", e.Line, e.Msg, e.Text)
	if e.Line == 0 {
		s = fmt.Sprintf("zdb output: %s: %q", e.Msg, e.Text)
	}
	if e.Exited {
		stderr := "nothing"
		if e.Stderr != "" {
			stderr = strconv.Quote(e.Stderr)
		}
		s += fmt.Sprintf(" (zdb exited 0, stderr: %s)", stderr)
	}
	return s
}

// BadLineLimit is the number of block lines of interest (plain-file
// blocks of the objsets asked for) an inventory tolerates without
// understanding them; their objects are reported as unparseable. More
// means zdb's format changed: the inventory fails.
const BadLineLimit = 100

// FileInfo is what the inventory needs to know about a file from the
// directory scan.
type FileInfo struct {
	Size uint64
	// Btime is when the file was created (statx btime, ZFS crtime; kept
	// by zfs send/receive, like a snapshot's creation). A snapshot taken
	// before it cannot hold the file: blocks a snapshot lists under the
	// same object number belong to an earlier file. Zero: unknown.
	Btime time.Time
	// Blksize is the data block size (st_blksize = dn_datablksz); it
	// gives the range a hole in an indirect block covers.
	Blksize uint64
}

// Want asks the inventory for the files of one filesystem.
type Want struct {
	Name string
	// File returns what the scan knows about object obj; ok is false
	// for objects the caller does not care about.
	File func(obj uint64) (FileInfo, bool)
	Lay  Layout
	// Placed, if set, gets the placement of every object zdb listed
	// blocks for, in ascending object order, instead of Inventory.Files:
	// the caller keeps only what it needs. The Extents are the caller's.
	Placed func(f FileMap)
	// Embedded, if set, gets every object without placement whose data
	// lies in block pointers (embedded blocks), instead of
	// Inventory.Embedded. Such data is stored with the metadata: no
	// rewrite can move it to the HDDs.
	Embedded func(obj uint64)
}

// Inventory is the block placement of the files of the filesystems
// asked for (Client.Inventory).
type Inventory struct {
	// Files holds, per Want (same index), the placement of the objects
	// zdb listed blocks for (nil for a Want with Placed). An object File
	// knows that is missing has no blocks (empty, or holes and embedded
	// data only).
	Files []map[uint64]FileMap
	// Embedded holds, per Want (nil for a Want with Embedded), the
	// objects missing from Files with data in embedded blocks.
	Embedded []map[uint64]bool
	// Unparseable holds, per Want, the objects with a block line the
	// parser did not understand (below BadLineLimit): never moved.
	Unparseable []map[uint64]bool
	// Err is, per Want, why its result cannot be used (the filesystem
	// is gone, its snapshots changed in a way the merge cannot follow);
	// nil if it can.
	Err []error
	// MaxBirth is the highest physical birth txg of the blocks read.
	MaxBirth uint64
	// Lines is the number of block lines zdb printed.
	Lines int
}

// Inventory reads the block placement of the files of the given
// filesystems of pool with one `zdb -bbbbb -L <pool>` run. zdb prints
// every block pointer of the pool as one line of numbers and keywords,
// never a name, so nothing a user can create can fake a line. The lines
// are read as a stream; only the plain-file blocks of the objsets of the
// wanted filesystems, their snapshots and clone origins (the chain) are
// kept, merged per run of equal blocks. The pool must be synced before.
//
// Per file the chain is merged (mergeFile): the head first, then the
// snapshots from newest to oldest; per offset the first entry wins,
// holes and embedded blocks (no placement) included, holes of indirect
// blocks covering their whole range; snapshots taken before the file
// was created are left out; blocks at or beyond the end of the file are
// dropped.
//
// The snapshot list is read before and after the run (chain.union):
// snapshots created or destroyed meanwhile are handled, other changes
// to the chain of a filesystem set its Err.
func (c *Client) Inventory(ctx context.Context, pool string, pl Placement, wants []Want) (*Inventory, error) {
	before, err := c.Objsets(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("cannot list objsets: %w", err)
	}
	bx := newObjsetIndex(before)
	inv := &Inventory{
		Files:       make([]map[uint64]FileMap, len(wants)),
		Embedded:    make([]map[uint64]bool, len(wants)),
		Unparseable: make([]map[uint64]bool, len(wants)),
		Err:         make([]error, len(wants)),
	}
	chains := make([]chain, len(wants))
	users := map[uint64][]int{} // objset → wants whose chain holds it
	for i, w := range wants {
		ch, err := bx.chainOf(w.Name)
		if err != nil {
			inv.Err[i] = err
			continue
		}
		chains[i] = ch
		for _, id := range ch.ids() {
			users[id] = append(users[id], i)
		}
	}
	known := map[uint64]bool{}
	for _, o := range before {
		known[o.ID] = true
	}
	// Objsets not in the list (created during the run) are kept for
	// any wanted object: the list after the run may add them to a chain.
	keep := func(objset, obj uint64) bool {
		us, ok := users[objset]
		if !ok && !known[objset] {
			for i := range wants {
				if chains[i] != nil {
					us = append(us, i)
				}
			}
		}
		for _, i := range us {
			if _, ok := wants[i].File(obj); ok {
				return true
			}
		}
		return false
	}
	// Objsets in the list that no chain holds: nothing of them is kept,
	// their lines are skipped unparsed.
	skip := func(objset uint64) bool {
		_, used := users[objset]
		return !used && known[objset]
	}
	var st *blockStore
	err = c.zdbStream(ctx, pool, func(r io.Reader) error {
		var err error
		st, err = readBlocks(r, pl, keep, skip, 0)
		return err
	}, "-bbbbb", "-L")
	if err != nil {
		return nil, err
	}
	inv.MaxBirth, inv.Lines = st.maxBirth, st.lines

	after, err := c.Objsets(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("cannot list objsets: %w", err)
	}
	ax := newObjsetIndex(after)
	links := make([][]Link, len(wants))
	for i, w := range wants {
		if chains[i] == nil {
			continue
		}
		ach, err := ax.chainOf(w.Name)
		if err == nil {
			chains[i], err = chains[i].union(ach)
		}
		if err != nil {
			inv.Err[i] = fmt.Errorf("%s: %w", w.Name, err)
			continue
		}
		links[i] = chains[i].links(w.Name)
	}
	// The runs of an objset are freed after the last filesystem whose
	// chain holds it (one zdb run feeds every dataset of the pool).
	last := map[uint64]int{}
	for i, ls := range links {
		for _, l := range ls {
			last[l.ID] = i
		}
	}
	for id := range st.runs {
		if _, ok := last[id]; !ok {
			delete(st.runs, id)
		}
	}
	for i, w := range wants {
		if links[i] == nil {
			continue
		}
		emit := w.Placed
		if emit == nil {
			files := map[uint64]FileMap{}
			inv.Files[i] = files
			emit = func(f FileMap) { files[f.Obj] = f }
		}
		embedded := w.Embedded
		if embedded == nil {
			objs := map[uint64]bool{}
			inv.Embedded[i] = objs
			embedded = func(obj uint64) { objs[obj] = true }
		}
		inv.Unparseable[i] = st.merge(links[i], w, emit, embedded)
		for _, l := range links[i] {
			if last[l.ID] == i {
				delete(st.runs, l.ID)
			}
		}
	}
	return inv, nil
}

// ProbeResult is what check's probe saw (Client.InventoryProbe).
type ProbeResult struct {
	Lines      int // block lines read
	FileBlocks int // plain-file data blocks among them
	SSDBlocks  int // of those on a special vdev
}

// probeBlocks is how many plain-file data blocks the probe reads.
const probeBlocks = 50

// InventoryProbe starts `zdb -bbbbb -L <pool>` and parses its first
// plain-file data blocks (check): zdb works on the pool and its format
// is understood. Every plain-file line read must parse.
func (c *Client) InventoryProbe(ctx context.Context, pool string, special map[uint64]bool) (ProbeResult, error) {
	var st *blockStore
	err := c.zdbStream(ctx, pool, func(r io.Reader) error {
		var err error
		st, err = readBlocks(r, Placement{Special: special}, nil, nil, probeBlocks)
		if err == nil && st.fileBlocks >= probeBlocks {
			return errProbeDone
		}
		return err
	}, "-bbbbb", "-L")
	if errors.Is(err, errProbeDone) {
		err = nil
	}
	if err != nil {
		return ProbeResult{}, err
	}
	return ProbeResult{Lines: st.lines, FileBlocks: st.fileBlocks, SSDBlocks: st.ssdBlocks}, nil
}

// errProbeDone stops zdb once the probe has its blocks.
var errProbeDone = errors.New("probe done")

// Kinds of a run of blocks.
const (
	kindHDD      uint8 = iota + 1 // placed, every copy on normal vdevs
	kindSSD                       // placed, a copy on a special vdev
	kindNone                      // hole or redacted: no placement
	kindUnknown                   // placed, no copy on a special vdev, one on an indirect vdev
	kindEmbedded                  // data inside the block pointer: no placement
)

// run is a range of equal blocks of one object in one objset: same
// kind, block size and birth. A hole of an indirect block (level > 0)
// covers lsize/128 block pointers of the level below each; its length
// is known only with the data block size (merge).
type run struct {
	off    uint64
	n      uint64 // bytes (level 0)
	birth  uint64 // physical birth; logical for holes and embedded blocks
	lsize  uint32 // level 0: block size; level > 0: indirect block size
	level  uint8
	kind   uint8
	cloned bool // in the block reference table (Placement.Cloned)
}

// maxObject: ZFS object numbers are below 2^48 (DN_MAX_OBJECT).
const maxObject = 1<<48 - 1

// packedRun is a run of an object as stored (32 bytes).
type packedRun struct {
	key   uint64 // object << 16 | level << 8 | kind << 1 | cloned
	off   uint64
	birth uint64
	lsize uint32
	nblk  uint32 // level 0: blocks in the run (n = nblk × lsize)
}

func pack(obj uint64, r run) packedRun {
	p := packedRun{key: obj<<16 | uint64(r.level)<<8 | uint64(r.kind)<<1, off: r.off, birth: r.birth, lsize: r.lsize}
	if r.cloned {
		p.key |= 1
	}
	if r.level == 0 {
		p.nblk = uint32(r.n / uint64(r.lsize))
	}
	return p
}

func (p *packedRun) obj() uint64 { return p.key >> 16 }

func (p *packedRun) unpack() run {
	return run{off: p.off, n: uint64(p.nblk) * uint64(p.lsize), birth: p.birth, lsize: p.lsize,
		level: uint8(p.key >> 8), kind: uint8(p.key>>1) & 0x7f, cloned: p.key&1 != 0}
}

// chunkRuns is the size of a chunk of a runList.
const chunkRuns = 4096

// runList holds the runs of one objset in the order zdb printed them, in
// chunks: growing never copies what is there.
type runList struct {
	chunks [][]packedRun
	n      int
	flat   []packedRun // all runs, once sorted (sort)
}

func (l *runList) add(r packedRun) {
	if l.n%chunkRuns == 0 {
		l.chunks = append(l.chunks, make([]packedRun, 0, chunkRuns))
	}
	c := &l.chunks[len(l.chunks)-1]
	*c = append(*c, r)
	l.n++
}

// last returns the last run, nil if none.
func (l *runList) last() *packedRun {
	if l.n == 0 {
		return nil
	}
	c := l.chunks[len(l.chunks)-1]
	return &c[len(c)-1]
}

// at returns run i.
func (l *runList) at(i int) *packedRun {
	if l.flat != nil {
		return &l.flat[i]
	}
	return &l.chunks[i/chunkRuns][i%chunkRuns]
}

// sort orders the runs by object, offset and level (zdb prints them by
// object; checked first).
func (l *runList) sort() {
	if l.flat != nil {
		return
	}
	sorted := true
	for i := 1; i < l.n && sorted; i++ {
		sorted = cmpRun(l.at(i-1), l.at(i)) <= 0
	}
	if sorted {
		return
	}
	l.flat = make([]packedRun, 0, l.n)
	for _, c := range l.chunks {
		l.flat = append(l.flat, c...)
	}
	l.chunks = nil
	slices.SortFunc(l.flat, func(a, b packedRun) int { return cmpRun(&a, &b) })
}

func cmpRun(a, b *packedRun) int {
	switch {
	case a.obj() != b.obj():
		return cmpU64(a.obj(), b.obj())
	case a.off != b.off:
		return cmpU64(a.off, b.off)
	}
	return int(uint8(a.key>>8)) - int(uint8(b.key>>8))
}

// blockStore holds the runs read from zdb, per objset (not a map per
// object: 32 bytes per run).
type blockStore struct {
	runs       map[uint64]*runList
	bad        map[uint64]map[uint64]bool // objset → objects with a bad line
	badLines   int
	lines      int
	fileBlocks int
	ssdBlocks  int
	maxBirth   uint64
}

// deferredFree starts the lines zdb -bbbbb prints for the blocks of the
// pool's free lists before the traversal (zdb.c count_block_cb, 2.4.4:
// "[deferred free] <blkptr>").
const deferredFree = "[deferred free] "

// readBlocks parses the output of `zdb -bbbbb -L <pool>`:
//
//	Traversing all blocks ...
//	<"[deferred free] <blkptr>" per block of the pool's free lists, if any>
//	<one line per block pointer:>
//	objset 274 object 128 level 0 offset 0x80000 DVA[0]=<1:28000:20000> [L0 ZFS plain file] fletcher4 uncompressed unencrypted LE contiguous unique single size=20000L/20000P birth=12L/12P fill=1 cksum=…
//	<a blank line, then the block statistics, starting with:>
//		bp count:                  5228
//
// keep says which plain-file blocks to store (nil: none). Lines of other
// types and levels > 0 other than holes are only counted. A block line
// of interest that does not parse is counted (BadLineLimit) and marks
// its object; any other line between the block lines (zdb's "Got error
// … -- skipping" for a block it could not read) and a missing trailer
// fail the inventory. stopAfter > 0 returns after that many plain-file
// data blocks (probe; every plain-file line is checked then).
//
// skip (nil: none) names objsets none of whose lines can be of interest
// (not in any wanted chain): their lines are only counted, without
// parsing beyond the objset number. On a pool with untiered zvols and
// datasets these are almost all lines (measured: 97 % of 37 million).
func readBlocks(r io.Reader, pl Placement, keep func(objset, obj uint64) bool, skip func(objset uint64) bool, stopAfter int) (*blockStore, error) {
	st := &blockStore{runs: map[uint64]*runList{}, bad: map[uint64]map[uint64]bool{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 256*1024), 1024*1024)
	// zdb prints the lines of an objset together: one lookup per run of
	// lines.
	lastID, lastSkip := uint64(math.MaxUint64), false
	const (
		stHead = iota
		stBlocks
		stTrailer
	)
	state := stHead
	lineNo := 0
	trailer := false
	for sc.Scan() {
		lineNo++
		b := sc.Bytes() // a string only for lines parsed further
		switch state {
		case stHead:
			switch {
			case len(b) == 0 || string(b) == "Traversing all blocks ...":
				continue
			case bytes.HasPrefix(b, []byte(deferredFree)):
				// Blocks of the pool's free lists (deferred frees,
				// async destroy, deleted livelists): freed, no file's.
				continue
			case bytes.HasPrefix(b, []byte(objsetPrefix)):
				state = stBlocks
			default:
				return nil, &FormatError{Line: lineNo, Text: string(b), Msg: "unexpected line before the block list"}
			}
		case stTrailer:
			if bytes.HasPrefix(b, []byte(objsetPrefix)) {
				return nil, &FormatError{Line: lineNo, Text: string(b), Msg: "block line after the statistics"}
			}
			if bytes.HasPrefix(bytes.TrimSpace(b), []byte("bp count:")) {
				trailer = true
			}
			continue
		}
		if len(b) == 0 {
			state = stTrailer
			continue
		}
		if !bytes.HasPrefix(b, []byte(objsetPrefix)) {
			return nil, &FormatError{Line: lineNo, Text: string(b), Msg: "zdb reported a problem"}
		}
		st.lines++
		if skip != nil {
			if id, ok := leadingObjset(b); ok {
				if id != lastID {
					lastID, lastSkip = id, skip(id)
				}
				if lastSkip {
					continue
				}
			}
		}
		line := string(b)
		if err := st.add(line, pl, keep, stopAfter > 0); err != nil {
			st.badLines++
			if st.badLines > BadLineLimit {
				return nil, &FormatError{Line: lineNo, Text: line,
					Msg: fmt.Sprintf("more than %d block lines not understood (zdb format changed?): %v", BadLineLimit, err)}
			}
			if stopAfter > 0 {
				return nil, &FormatError{Line: lineNo, Text: line, Msg: err.Error()}
			}
		}
		if stopAfter > 0 && st.fileBlocks >= stopAfter {
			return st, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !trailer {
		return nil, &FormatError{Msg: "output ended before the block statistics", Text: fmt.Sprintf("%d lines", lineNo), Ended: true}
	}
	return st, nil
}

// objsetPrefix starts every block line.
const objsetPrefix = "objset "

// leadingObjset returns N of a line "objset N …"; ok is false if the
// number does not end in a space (the line is then parsed in full).
func leadingObjset(b []byte) (id uint64, ok bool) {
	b = b[len(objsetPrefix):]
	for i, c := range b {
		switch {
		case c >= '0' && c <= '9' && i < 19:
			id = id*10 + uint64(c-'0')
		case c == ' ' && i > 0:
			return id, true
		default:
			return 0, false
		}
	}
	return 0, false
}

// errSkip: a line of no interest.
var errSkip = errors.New("skip")

// add parses one block line and stores it if keep wants it. check:
// parse every plain-file line (probe).
func (st *blockStore) add(line string, pl Placement, keep func(objset, obj uint64) bool, check bool) error {
	objset, obj, lvl, off, rest, err := parseBlockHeader(line)
	if err != nil {
		return err
	}
	open := strings.Index(rest, " [L")
	if open < 0 {
		return fmt.Errorf("no type")
	}
	body := rest[open+1:]
	closing := strings.IndexByte(body, ']')
	if closing < 0 {
		return fmt.Errorf("no type")
	}
	bl, typ, ok := strings.Cut(body[2:closing], " ")
	if !ok || typ != "ZFS plain file" {
		return nil // another type
	}
	if !check && (keep == nil || !keep(objset, obj)) {
		return nil
	}
	bad := func(msg string) error {
		m := st.bad[objset]
		if m == nil {
			m = map[uint64]bool{}
			st.bad[objset] = m
		}
		m[obj] = true
		return errors.New(msg)
	}
	if bl != strconv.FormatInt(lvl, 10) || lvl < 0 || lvl > 10 {
		return bad("level does not match the type")
	}
	pre := rest[:open]
	fields := strings.Fields(body[closing+1:])
	lsize, psizeOK, err := sizeField(fields)
	if err != nil {
		return bad(err.Error())
	}
	logical, physical, both, err := birthField(fields)
	if err != nil {
		return bad(err.Error())
	}
	r := run{off: off, level: uint8(lvl)}
	switch pre {
	case "HOLE", "REDACTED", "EMBEDDED":
		if (pre == "EMBEDDED") != psizeOK || both || logical == 0 {
			return bad("unexpected " + strings.ToLower(pre) + " block")
		}
		if lvl > 0 && pre == "EMBEDDED" {
			return bad("embedded indirect block")
		}
		r.kind, r.birth = kindNone, logical
		if pre == "EMBEDDED" {
			r.kind = kindEmbedded
		}
	default:
		if !psizeOK || !both || physical == 0 {
			return bad("block without size or birth")
		}
		onSSD, indirect, ndva := false, false, 0
		for _, tok := range strings.Fields(pre) {
			switch {
			case strings.HasPrefix(tok, "DVA["):
				vdev, offset, err := parseDVA(tok)
				if err != nil {
					return bad(err.Error())
				}
				if ndva == 0 && pl.Cloned.Has(DVA{vdev, offset}) {
					r.cloned = true
				}
				ndva++
				onSSD = onSSD || pl.Special[vdev]
				indirect = indirect || pl.Indirect[vdev]
			case strings.HasPrefix(tok, "salt=") || strings.HasPrefix(tok, "iv="):
				// encrypted block
			default:
				return bad("unknown field " + strconv.Quote(tok))
			}
		}
		if ndva == 0 {
			return bad("block without DVA")
		}
		if lvl > 0 {
			return nil // an indirect block: its children are listed
		}
		st.fileBlocks++
		r.kind, r.birth = kindHDD, physical
		switch {
		case onSSD:
			r.kind = kindSSD
			st.ssdBlocks++
		case indirect:
			r.kind = kindUnknown
		}
		st.maxBirth = max(st.maxBirth, physical)
	}
	if lsize == 0 || lsize > math.MaxUint32 || off+lsize < off || lvl > 0 && lsize%128 != 0 {
		return bad("bad block size")
	}
	r.lsize = uint32(lsize)
	if lvl == 0 {
		r.n = lsize
	}
	if keep == nil || !keep(objset, obj) {
		return nil
	}
	if obj > maxObject {
		return bad("object number out of range")
	}
	p := pack(obj, r)
	rs := st.runs[objset]
	if rs == nil {
		rs = &runList{}
		st.runs[objset] = rs
	}
	if last := rs.last(); last != nil && last.key == p.key && lvl == 0 && last.lsize == p.lsize && last.birth == p.birth &&
		last.nblk < math.MaxUint32 && last.off+uint64(last.nblk)*uint64(last.lsize) == off {
		last.nblk++
		return nil
	}
	rs.add(p)
	return nil
}

// parseBlockHeader splits "objset N object N level N offset 0xN rest".
func parseBlockHeader(line string) (objset, obj uint64, lvl int64, off uint64, rest string, err error) {
	f := strings.SplitN(line, " ", 9)
	if len(f) != 9 || f[0] != "objset" || f[2] != "object" || f[4] != "level" || f[6] != "offset" || !strings.HasPrefix(f[7], "0x") {
		return 0, 0, 0, 0, "", fmt.Errorf("unknown block line")
	}
	objset, err1 := strconv.ParseUint(f[1], 10, 64)
	obj, err2 := strconv.ParseUint(f[3], 10, 64)
	lvl, err3 := strconv.ParseInt(f[5], 10, 64)
	off, err4 := strconv.ParseUint(f[7][2:], 16, 64)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		// zdb prints the ZIL's object number signed: never a file.
		return 0, 0, 0, 0, "", fmt.Errorf("bad block line header")
	}
	return objset, obj, lvl, off, f[8], nil
}

// sizeField returns the logical size of "size=<hex>L" or
// "size=<hex>L/<hex>P"; psize tells which.
func sizeField(fields []string) (lsize uint64, psize bool, err error) {
	for _, f := range fields {
		v, ok := strings.CutPrefix(f, "size=")
		if !ok {
			continue
		}
		l, p, slash := strings.Cut(v, "/")
		ls, ok := strings.CutSuffix(l, "L")
		if !ok || slash && !strings.HasSuffix(p, "P") {
			return 0, false, fmt.Errorf("bad size field")
		}
		n, err := strconv.ParseUint(ls, 16, 64)
		if err != nil {
			return 0, false, fmt.Errorf("bad size field")
		}
		return n, slash, nil
	}
	return 0, false, fmt.Errorf("no size field")
}

// birthField parses "birth=<dec>L" or "birth=<dec>L/<dec>P".
func birthField(fields []string) (logical, physical uint64, both bool, err error) {
	for _, f := range fields {
		v, ok := strings.CutPrefix(f, "birth=")
		if !ok {
			continue
		}
		l, p, slash := strings.Cut(v, "/")
		ls, ok1 := strings.CutSuffix(l, "L")
		ps, ok2 := strings.CutSuffix(p, "P")
		if !ok1 || slash && !ok2 {
			return 0, 0, false, fmt.Errorf("bad birth field")
		}
		if logical, err = strconv.ParseUint(ls, 10, 64); err != nil {
			return 0, 0, false, fmt.Errorf("bad birth field")
		}
		physical = logical
		if slash {
			if physical, err = strconv.ParseUint(ps, 10, 64); err != nil {
				return 0, 0, false, fmt.Errorf("bad birth field")
			}
		}
		return logical, physical, slash, nil
	}
	return 0, 0, false, fmt.Errorf("no birth field")
}

// parseDVA returns vdev and offset of "DVA[n]=<vdev:offset:asize>". A
// gang block's DVA points at its gang header; zdb marks it with the word
// "gang" after the type, the pieces are allocated in the same class.
func parseDVA(tok string) (vdev, offset uint64, err error) {
	_, v, ok := strings.Cut(tok, "]=<")
	v, ok2 := strings.CutSuffix(v, ">")
	parts := strings.Split(v, ":")
	if !ok || !ok2 || len(parts) != 3 {
		return 0, 0, fmt.Errorf("bad DVA %q", tok)
	}
	vdev, err = strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("bad DVA %q", tok)
	}
	for i, p := range parts[1:] {
		n, err := strconv.ParseUint(p, 16, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("bad DVA %q", tok)
		}
		if i == 0 {
			offset = n
		}
	}
	return vdev, offset, nil
}

func cmpU64(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// merge hands the placement of every object of w that has runs in an
// objset of links (the chain in merge order) to emit, in ascending
// object order, the objects without placement whose data is embedded
// to embedded, and returns the unparseable objects.
func (st *blockStore) merge(links []Link, w Want, emit func(FileMap), embedded func(uint64)) (bad map[uint64]bool) {
	bad = map[uint64]bool{}
	lists := make([]*runList, len(links))
	pos := make([]int, len(links)) // next run per link
	var badObjs []uint64
	for k, l := range links {
		if rs := st.runs[l.ID]; rs != nil {
			rs.sort()
			lists[k] = rs
		}
		for o := range st.bad[l.ID] {
			badObjs = append(badObjs, o)
		}
	}
	slices.Sort(badObjs)
	badObjs = slices.Compact(badObjs)
	per := make([][]run, len(links)) // the runs of the current object, per link
	for {
		// The next object: the lowest of every link's next run and of
		// the objects with bad lines.
		obj, found := uint64(math.MaxUint64), false
		for k, rs := range lists {
			if rs != nil && pos[k] < rs.n && (!found || rs.at(pos[k]).obj() < obj) {
				obj, found = rs.at(pos[k]).obj(), true
			}
		}
		if len(badObjs) > 0 && (!found || badObjs[0] < obj) {
			obj, found = badObjs[0], true
		}
		if !found {
			return bad
		}
		if len(badObjs) > 0 && badObjs[0] == obj {
			badObjs = badObjs[1:]
		}
		for k, rs := range lists {
			per[k] = per[k][:0]
			for rs != nil && pos[k] < rs.n && rs.at(pos[k]).obj() == obj {
				per[k] = append(per[k], rs.at(pos[k]).unpack())
				pos[k]++
			}
		}
		fi, ok := w.File(obj)
		if !ok {
			continue
		}
		ext, emb, isBad := st.mergeFile(links, per, obj, fi)
		if isBad {
			bad[obj] = true
			continue
		}
		if len(ext) == 0 {
			if emb {
				embedded(obj)
			}
			continue
		}
		emit(FileMap{Obj: obj, Extents: mergeExtents(ext, w.Lay)})
	}
}

// interval is a byte range [lo, hi).
type interval struct{ lo, hi uint64 }

// mergeFile merges the runs of object obj (per: its runs in each link)
// over the chain: per offset the
// first objset with an entry wins (a hole, embedded block or hole of an
// indirect block means no placement); snapshots taken before the file
// was created are left out (an earlier object with the same number);
// blocks at or beyond the end of the file are dropped. emb tells
// whether an embedded block holds data of the file.
func (st *blockStore) mergeFile(links []Link, per [][]run, obj uint64, fi FileInfo) (ext []Extent, emb, bad bool) {
	var claimed []interval // sorted, disjoint
	for k, l := range links {
		if !l.Head() && !fi.Btime.IsZero() && fi.Btime.Unix() > l.Creation.Unix() {
			continue
		}
		if st.bad[l.ID][obj] {
			return nil, false, true
		}
		rs := per[k]
		if len(rs) == 0 {
			continue
		}
		cover := make([]interval, 0, len(rs))
		for _, r := range rs {
			iv, ok := r.span(fi.Blksize)
			if !ok {
				return nil, false, true
			}
			cover = append(cover, iv)
			if r.kind == kindEmbedded {
				for _, p := range subtract(iv, claimed) {
					emb = emb || p.lo < fi.Size
				}
			}
			if r.kind == kindNone || r.kind == kindEmbedded {
				continue
			}
			class := ClassHDD
			switch r.kind {
			case kindSSD:
				class = ClassSSD
			case kindUnknown:
				class = ClassUnknown
			}
			for _, p := range subtract(iv, claimed) {
				// Clamp to the file: whole blocks before its end.
				if p.lo >= fi.Size {
					continue
				}
				if end := p.lo + roundUp(fi.Size-p.lo, uint64(r.lsize)); end < p.hi {
					p.hi = end
				}
				ext = append(ext, Extent{Offset: p.lo, Length: p.hi - p.lo, Class: class, Birth: r.birth, Cloned: r.cloned})
			}
		}
		claimed = union(claimed, cover)
	}
	return ext, emb, false
}

// span returns the byte range a run covers; a hole of an indirect block
// covers (lsize/128)^level data blocks of blksize bytes. ok is false if
// blksize is unknown for such a hole.
func (r run) span(blksize uint64) (interval, bool) {
	if r.level == 0 {
		return interval{r.off, r.off + r.n}, true
	}
	if blksize == 0 {
		return interval{}, false
	}
	n := blksize
	for i := uint8(0); i < r.level; i++ {
		if n > math.MaxUint64/uint64(r.lsize/128) {
			return interval{r.off, math.MaxUint64}, true
		}
		n *= uint64(r.lsize / 128)
	}
	if r.off+n < r.off {
		return interval{r.off, math.MaxUint64}, true
	}
	return interval{r.off, r.off + n}, true
}

func roundUp(n, to uint64) uint64 {
	if to == 0 {
		return n
	}
	return (n + to - 1) / to * to
}

// subtract returns the parts of iv not in claimed (sorted, disjoint).
func subtract(iv interval, claimed []interval) []interval {
	i := sort.Search(len(claimed), func(i int) bool { return claimed[i].hi > iv.lo })
	var out []interval
	lo := iv.lo
	for ; i < len(claimed) && claimed[i].lo < iv.hi; i++ {
		if claimed[i].lo > lo {
			out = append(out, interval{lo, claimed[i].lo})
		}
		lo = max(lo, claimed[i].hi)
	}
	if lo < iv.hi {
		out = append(out, interval{lo, iv.hi})
	}
	return out
}

// union adds the intervals of add to the sorted, disjoint list a.
func union(a, add []interval) []interval {
	all := append(slices.Clone(a), add...)
	slices.SortFunc(all, func(x, y interval) int {
		switch {
		case x.lo < y.lo:
			return -1
		case x.lo > y.lo:
			return 1
		}
		return 0
	})
	out := all[:0]
	for _, iv := range all {
		if n := len(out); n > 0 && iv.lo <= out[n-1].hi {
			out[n-1].hi = max(out[n-1].hi, iv.hi)
			continue
		}
		out = append(out, iv)
	}
	return out
}

// mergeExtents sorts blocks and joins neighbours of the same class
// that lie on the same side of every cut of lay; an extent's Birth is
// the highest of its blocks.
func mergeExtents(bs []Extent, lay Layout) []Extent {
	if len(bs) == 0 {
		return nil
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].Offset < bs[j].Offset })
	out := []Extent{bs[0]}
	for _, b := range bs[1:] {
		last := &out[len(out)-1]
		if b.Class == last.Class && b.Cloned == last.Cloned && last.Offset+last.Length == b.Offset && lay.side(b.Birth) == lay.side(last.Birth) {
			last.Length += b.Length
			last.Birth = max(last.Birth, b.Birth)
			continue
		}
		out = append(out, b)
	}
	return out
}

// BRT is the set of DVAs in a pool's block reference table, sorted (16
// bytes per cloned block).
type BRT []DVA

// Has reports whether d is in the table.
func (b BRT) Has(d DVA) bool {
	_, ok := slices.BinarySearchFunc(b, d, cmpDVA)
	return ok
}

func cmpDVA(a, b DVA) int {
	if c := cmpU64(a.Vdev, b.Vdev); c != 0 {
		return c
	}
	return cmpU64(a.Offset, b.Offset)
}

// ClonedBlocks returns the DVAs of the block reference table of pool:
// blocks shared by block cloning (cp --reflink=auto, the default of
// coreutils >= 9, copy_file_range). nil if the pool has none (bcloneused
// 0, no zdb run). The table is read with `zdb -TTTT <pool>`, one line
// "<vdev>:<offset hex> <refcount>" per entry (zdb.c dump_brt, 2.4.4), as
// a stream; the pool must be synced before. It also returns the pool's
// bcloneused and bclonesaved.
func (c *Client) ClonedBlocks(ctx context.Context, pool string) (b BRT, used, saved uint64, err error) {
	used, saved, err = c.BcloneUsage(ctx, pool)
	if err != nil || used == 0 {
		return nil, used, saved, err
	}
	err = c.zdbStream(ctx, pool, func(r io.Reader) error {
		var err error
		b, err = ParseBRT(r)
		return err
	}, "-TTTT")
	if err != nil {
		return nil, used, saved, err
	}
	return b, used, saved, nil
}

// ClonedCount returns the number of entries (cloned blocks) of the block
// reference table of pool from `zdb -P -TT <pool>`: one "BRT: vdev <n>:
// refcnt <entries>; used …" line per vdev (zdb.c dump_brt, 2.4.4;
// bv_totalcount counts entries, not references). It opens the pool but
// reads no entry: for check, which does not read the table itself.
func (c *Client) ClonedCount(ctx context.Context, pool string) (uint64, error) {
	out, err := c.zdbRun(ctx, pool, []string{"-P", "-TT"})
	if err != nil {
		return 0, err
	}
	return ParseClonedCount(out)
}

// ParseClonedCount sums the per-vdev entry counts of `zdb -P -TT`.
func ParseClonedCount(out []byte) (uint64, error) {
	var n uint64
	for i, line := range strings.Split(string(out), "\n") {
		rest, ok := strings.CutPrefix(line, "BRT: vdev ")
		if !ok {
			continue
		}
		_, rest, _ = strings.Cut(rest, ": ")
		if rest == "empty" {
			continue
		}
		f := strings.Fields(strings.ReplaceAll(rest, ";", " "))
		if len(f) < 2 || f[0] != "refcnt" {
			return 0, &FormatError{Line: i + 1, Text: line, Msg: "zdb -P -TT: unexpected line"}
		}
		v, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			return 0, &FormatError{Line: i + 1, Text: line, Msg: "zdb -P -TT: unexpected line"}
		}
		n += v
	}
	return n, nil
}

// BcloneUsage returns the pool properties bcloneused (bytes stored once
// for block-cloned data) and bclonesaved (bytes the clones would take
// as copies).
func (c *Client) BcloneUsage(ctx context.Context, pool string) (used, saved uint64, err error) {
	out, err := c.R.Run(ctx, "zpool", "get", "-Hp", "-o", "value", "bcloneused,bclonesaved", pool)
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("zpool get bcloneused,bclonesaved: unexpected output %q", strings.TrimSpace(string(out)))
	}
	used, err1 := strconv.ParseUint(f[0], 10, 64)
	saved, err2 := strconv.ParseUint(f[1], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("zpool get bcloneused,bclonesaved: unexpected output %q", strings.TrimSpace(string(out)))
	}
	return used, saved, nil
}

// ParseBRT parses the output of `zdb -TTTT <pool>`: "BRT: ..." summary
// lines, a "DVA REFCNT" header, then one entry per line (in ZAP order).
// It keeps only the DVAs, sorted.
func ParseBRT(r io.Reader) (BRT, error) {
	var b BRT
	sc := bufio.NewScanner(r)
	header := false
	for i := 1; sc.Scan(); i++ {
		line := sc.Bytes()
		f := strings.Fields(string(line)) // short lines: two fields
		switch {
		case len(f) == 0 || f[0] == "BRT:":
			continue
		case len(f) == 2 && f[0] == "DVA" && f[1] == "REFCNT":
			header = true
			continue
		}
		v, o, ok := strings.Cut(f[0], ":")
		vdev, err1 := strconv.ParseUint(v, 10, 64)
		off, err2 := strconv.ParseUint(o, 16, 64)
		_, err3 := strconv.ParseUint(f[len(f)-1], 10, 64)
		if !header || len(f) != 2 || !ok || err1 != nil || err2 != nil || err3 != nil {
			return nil, &FormatError{Line: i, Text: string(line), Msg: "zdb -TTTT: unexpected line"}
		}
		b = append(b, DVA{vdev, off})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(b, cmpDVA)
	b = slices.Compact(b)
	return b, nil
}
