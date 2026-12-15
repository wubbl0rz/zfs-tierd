package zfs

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ObjectMap is the placement of one file read on its own
// (Client.ObjectPlacement).
type ObjectMap struct {
	FileMap
	// Embedded: no placement, the data lies in block pointers.
	Embedded bool
	// Unparseable: a block line was not understood; never moved.
	Unparseable bool
}

// ObjectPlacement reads the block placement of object obj of filesystem
// fs with `zdb -ddddd <pool GUID>/<dataset> <obj>`: it walks the block
// tree of that one object, so it is fast for one file. It lists the
// blocks of the filesystem itself, shared with a snapshot or a clone
// origin or not; no chain merge is needed. The pool must be synced
// before. fi and lay are those of the inventory (Want).
func (c *Client) ObjectPlacement(ctx context.Context, fs string, obj uint64, pl Placement, fi FileInfo, lay Layout) (ObjectMap, error) {
	pool, rest, _ := strings.Cut(fs, "/")
	var out []byte
	err := c.zdbOpen(ctx, pool, func(z zdbPool, _ []byte) (bool, error) {
		a := z.args([]string{"-ddddd"})
		// The GUID names the pool; "<GUID>/" is its root filesystem
		// (the GUID alone would be the MOS).
		a[len(a)-1] += "/" + rest
		a = append(a, strconv.FormatUint(obj, 10))
		var err error
		out, err = c.R.Run(ctx, "zdb", a...)
		return false, err
	})
	if err != nil {
		return ObjectMap{}, err
	}
	return parseObject(string(out), obj, pl, fi, lay)
}

// errNoObject: zdb did not list the object as a plain file.
var errNoObject = errors.New("not a plain file in the zdb output")

// parseObject parses the output of `zdb -ddddd <fs> <obj>`:
//
//	    Object  lvl   iblk   dblk  dsize  dnsize  lsize   %full  type
//	         2    2   128K   128K  3.01M     512     3M  100.00  ZFS plain file
//	<znode attributes: path, times, ...>
//	Indirect blocks:
//	               0 L1  1:8323000:1000 20000L/1000P F=24 B=10/10 cksum=…
//	               0  L0 1:8020000:20000 20000L/20000P F=1 B=10/10 cksum=…
//	               0 L0 EMBEDDED et=0 200L/13P B=10
//
//			segment [0000000000000000, 0000000000300000) size    3M
//
// The attributes hold the file's path, which a user chooses: only the
// lines after the last "Indirect blocks:" are read, everything a user
// controls comes before it. A block line not understood makes the
// object unparseable (never moved), like the inventory.
func parseObject(out string, obj uint64, pl Placement, fi FileInfo, lay Layout) (ObjectMap, error) {
	m := ObjectMap{FileMap: FileMap{Obj: obj}}
	head, blocks, ok := cutLast(out, "\nIndirect blocks:\n")
	if !ok || !hasObjectRow(head, obj) {
		return m, fmt.Errorf("object %d: %w", obj, errNoObject)
	}
	var runs []run
	emb := false
	for line := range strings.SplitSeq(blocks, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if f[0] == "segment" {
			break
		}
		r, err := parseIndirectLine(f, pl)
		if err != nil {
			m.Unparseable = true
			return m, nil
		}
		switch {
		case r.level > 0, r.kind == kindNone:
		case r.kind == kindEmbedded:
			emb = emb || r.off < fi.Size
		default:
			runs = append(runs, r)
		}
	}
	st := &blockStore{bad: map[uint64]map[uint64]bool{}}
	ext, _, bad := st.mergeFile([]Link{{}}, [][]run{runs}, obj, fi)
	if bad {
		m.Unparseable = true
		return m, nil
	}
	if len(ext) == 0 {
		m.Embedded = emb
		return m, nil
	}
	m.Extents = mergeExtents(ext, lay)
	return m, nil
}

// cutLast splits s around the last sep.
func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

// hasObjectRow reports whether the object table lists obj as a plain
// file.
func hasObjectRow(head string, obj uint64) bool {
	id := strconv.FormatUint(obj, 10)
	for line := range strings.SplitSeq(head, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[0] == id && strings.HasSuffix(line, " ZFS plain file") {
			return true
		}
	}
	return false
}

// parseIndirectLine parses the fields of one block line of zdb -ddddd
// (print_indirect, snprintf_blkptr_compact): offset (hex), level
// ("L<hex>"), then the DVAs "<vdev>:<offset>:<asize>", the sizes
// "<lsize>L/<psize>P", "F=<fill>", "B=<logical>/<physical>" and the
// checksum; or "EMBEDDED et=<n> <lsize>L/<psize>P B=<birth>"; or a hole
// "<lsize>L B=<birth>".
func parseIndirectLine(f []string, pl Placement) (run, error) {
	var r run
	if len(f) < 3 || !strings.HasPrefix(f[1], "L") {
		return r, fmt.Errorf("unknown block line")
	}
	off, err := strconv.ParseUint(f[0], 16, 64)
	if err != nil {
		return r, fmt.Errorf("bad offset")
	}
	lvl, err := strconv.ParseUint(f[1][1:], 16, 8)
	if err != nil || lvl > 10 {
		return r, fmt.Errorf("bad level")
	}
	r.off, r.level = off, uint8(lvl)
	rest := f[2:]
	if rest[0] == "EMBEDDED" {
		if len(rest) != 4 || !strings.HasPrefix(rest[1], "et=") || lvl > 0 {
			return r, fmt.Errorf("bad embedded block")
		}
		lsize, psize, err := compactSize(rest[2])
		birth, _, err2 := compactBirth(rest[3])
		if err != nil || err2 != nil || !psize || birth == 0 {
			return r, fmt.Errorf("bad embedded block")
		}
		r.kind, r.birth, r.lsize, r.n = kindEmbedded, birth, uint32(lsize), lsize
		return r, nil
	}
	onSSD, indirect, ndva := false, false, 0
	var lsize, logical, physical uint64
	var psize, both, sized, born bool
	for _, tok := range rest {
		switch {
		case strings.Count(tok, ":") == 2 && !sized:
			vdev, offset, err := parseDVA("DVA[0]=<" + tok + ">")
			if err != nil {
				return r, err
			}
			if ndva == 0 && pl.Cloned.Has(DVA{vdev, offset}) {
				r.cloned = true
			}
			ndva++
			onSSD = onSSD || pl.Special[vdev]
			indirect = indirect || pl.Indirect[vdev]
		case strings.HasPrefix(tok, "F=") || strings.HasPrefix(tok, "cksum="):
		case strings.HasPrefix(tok, "B="):
			if logical, physical, err = compactBirth(tok); err != nil {
				return r, err
			}
			both, born = strings.Contains(tok, "/"), true
		case !sized:
			if lsize, psize, err = compactSize(tok); err != nil {
				return r, err
			}
			sized = true
		default:
			return r, fmt.Errorf("unknown field %q", tok)
		}
	}
	if !sized || !born || lsize == 0 || lsize > 1<<32-1 {
		return r, fmt.Errorf("block without size or birth")
	}
	r.lsize = uint32(lsize)
	if ndva == 0 {
		if psize || both {
			return r, fmt.Errorf("block without DVA")
		}
		r.kind, r.birth = kindNone, logical
		return r, nil
	}
	if !psize || !both || physical == 0 {
		return r, fmt.Errorf("block without size or birth")
	}
	r.kind, r.birth = kindHDD, physical
	switch {
	case onSSD:
		r.kind = kindSSD
	case indirect:
		r.kind = kindUnknown
	}
	if lvl == 0 {
		r.n = lsize
	}
	return r, nil
}

// compactSize parses "<hex>L/<hex>P" or "<hex>L".
func compactSize(tok string) (lsize uint64, psize bool, err error) {
	l, p, slash := strings.Cut(tok, "/")
	ls, ok := strings.CutSuffix(l, "L")
	if !ok || slash && !strings.HasSuffix(p, "P") {
		return 0, false, fmt.Errorf("bad size %q", tok)
	}
	n, err := strconv.ParseUint(ls, 16, 64)
	if err != nil {
		return 0, false, fmt.Errorf("bad size %q", tok)
	}
	return n, slash, nil
}

// compactBirth parses "B=<logical>/<physical>" or "B=<birth>".
func compactBirth(tok string) (logical, physical uint64, err error) {
	v, ok := strings.CutPrefix(tok, "B=")
	if !ok {
		return 0, 0, fmt.Errorf("bad birth %q", tok)
	}
	l, p, slash := strings.Cut(v, "/")
	if logical, err = strconv.ParseUint(l, 10, 64); err != nil {
		return 0, 0, fmt.Errorf("bad birth %q", tok)
	}
	physical = logical
	if slash {
		if physical, err = strconv.ParseUint(p, 10, 64); err != nil {
			return 0, 0, fmt.Errorf("bad birth %q", tok)
		}
	}
	return logical, physical, nil
}
