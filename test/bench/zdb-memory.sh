#!/bin/bash
# Measures the memory and time of the inventory (`zdb -bbbbb -L <pool>`) and
# of `zfs-tierd run-once --dry-run` on throwaway pools: the numbers behind the
# MemoryMax sizing in deploy/zfs-tierd.service. Rerunnable; every raw
# number goes into $OUT.
#
#   sudo GO=$(command -v go) test/bench/zdb-memory.sh files 1000000 2000000 3000000
#       pool tiertest-zmem-f: 4 KiB files (one block each, compression off),
#       1000 per directory, 90 % written to the HDDs and 10 % to the special
#       vdev (SSD_PCT); grown to each count in turn, measured at each
#   sudo ... blocks <recordsize> <files> <filesize>...
#       pool tiertest-zmem-b<recordsize>: <files> files rewritten to each
#       size in turn (lz4-compressible pattern, so many blocks take little
#       disk space), measured at each size
#   sudo ... snaps <files> <snapshots> <changed per snapshot>
#       pool tiertest-zmem-s: <files> 4 KiB files, then per snapshot one
#       "zfs snapshot" and <changed> files rewritten; measured after each
#   sudo ... clones <recordsize> <filesize> <files>...
#       pool tiertest-zmem-c: <files> source files (random data, HDDs), then
#       per count a copy of them with "cp --reflink=never" (point <n>-plain)
#       and, after deleting it, with "cp --reflink=always" (<n>-clone): the
#       same block lines, once without and once with block-cloned blocks;
#       also measures `zdb -TTTT` (the block reference table, read by the
#       mover when bcloneused > 0)
#   sudo ... dedup <recordsize> <filesize> <files>...
#       pool tiertest-zmem-d: a small tiered dataset (10,000 files) plus an
#       untiered dataset with <files> files, written once with dedup=off
#       (point <n>-plain) and rewritten with dedup=on (<n>-dedup)
#   sudo ... cleanup
#       destroy every tiertest-zmem* pool and delete the images
#
# Environment:
#   OUT=<dir>          raw results (default /var/tmp/tiertest-zmem/results);
#                      results.tsv gets one row per run
#   REPS=3             repetitions per measurement (the summary is the median)
#   GO=<go binary>     builds the helper (file generator, /proc watcher)
#   TIERD=<binary>     zfs-tierd; with it, dry run is measured too, at the
#                      counts in TIERD_AT, with TIERD_VARIANTS
#   TIERD_AT="1000000" counts (files scenario) / "last" (other scenarios)
#   TIERD_VARIANTS="default gogc50 memlimit70 memlimit70-gogcoff"
#                      memlimit70 = GOMEMLIMIT at 70 % of the default run's
#                      median peak RSS of zfs-tierd itself
#   ZDB_VARIANTS_AT="1000000" counts at which zdb also runs with the
#                      tunable/environment variants (zdb_variants below)
#   FILL=pattern       blocks scenario: "pattern" (lz4-compressible) or
#                      "random" (needed for recordsize 4K and below: a
#                      compressible 4K record would become an embedded block)
#   SSD_PCT=10         files scenario: percentage of new files written to the
#                      special vdev (100 = the first night: nothing moved yet)
#   KEEP=1             keep the pool afterwards (a later run continues the
#                      files scenario from the files already there)
#
# Safety: only pools named tiertest-zmem* are created or destroyed, images are
# sparse files under /var/tmp/tiertest-zmem. Needs /usr/bin/time (package
# "time").
set -euo pipefail

BASE=/var/tmp/tiertest-zmem
OUT=${OUT:-$BASE/results}
REPS=${REPS:-3}
TIERD=${TIERD:-}
TIERD_AT=${TIERD_AT:-1000000}
TIERD_VARIANTS=${TIERD_VARIANTS:-default gogc50 memlimit70 memlimit70-gogcoff}
ZDB_VARIANTS_AT=${ZDB_VARIANTS_AT:-1000000}
KEEP=${KEEP:-0}
SSD_PCT=${SSD_PCT:-10}
FILL=${FILL:-pattern}
WORKERS=${WORKERS:-$(nproc)}
IMG_SIZE=${IMG_SIZE:-100G} # sparse; only what is written takes space

die() { echo "zdb-memory: $*" >&2; exit 1; }
log() { echo "[$(date +%T)] $*" >&2; }

[ "$(id -u)" -eq 0 ] || die "run as root (sudo)"
[ -x /usr/bin/time ] || die "needs /usr/bin/time (apt install time)"
HELPER=$OUT/.zmem-helper

# --- helper: file generator and process-tree watcher -------------------------
build_helper() {
	[ -x "$HELPER" ] && return
	local go=${GO:-go} dir
	command -v "$go" >/dev/null || die "Go not found: set GO=<path to go>"
	dir=$(mktemp -d)
	cat >"$dir/go.mod" <<'EOF'
module zmemhelper
go 1.22
EOF
	cat >"$dir/main.go" <<'EOF'
// gen <root> <from> <to> <size> <perdir> <workers> <random|pattern>
//     create <root>/d%05d/f%07d for the indexes [from,to); "random" is
//     incompressible, "pattern" shrinks to a few hundred bytes per record
//     with lz4 (still a real block, not embedded)
// watch <pid> <interval-ms>
//     poll <pid> and its descendants until <pid> exits; print the highest
//     VmHWM per command name and the highest sum of VmRSS of the tree (KiB)
package main

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	return n
}

func main() {
	switch os.Args[1] {
	case "gen":
		gen(os.Args[2:])
	case "watch":
		watch(os.Args[2:])
	default:
		os.Exit(2)
	}
}

func gen(a []string) {
	root := a[0]
	from, to, size, perdir, workers := atoi(a[1]), atoi(a[2]), atoi(a[3]), atoi(a[4]), atoi(a[5])
	fill := a[6]
	for d := from / perdir; d <= (to-1)/perdir; d++ {
		if err := os.MkdirAll(filepath.Join(root, fmt.Sprintf("d%05d", d)), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	var wg sync.WaitGroup
	var fail sync.Once
	next := make(chan int, 1024)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			chunk := size
			if chunk > 1<<20 {
				chunk = 1 << 20
			}
			buf := make([]byte, chunk)
			r := rand.New(rand.NewSource(int64(w) + 1))
			if fill == "pattern" {
				for i := range buf {
					buf[i] = "zmem-pattern-00\n"[i%16]
				}
			}
			for i := range next {
				p := filepath.Join(root, fmt.Sprintf("d%05d/f%07d", i/perdir, i))
				f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
				if err == nil {
					for left := size; left > 0 && err == nil; left -= chunk {
						// random: every chunk new, so no two blocks are equal
						// (matters for dedup)
						if fill == "random" {
							r.Read(buf)
						}
						copy(buf, fmt.Sprintf("%012d", i))
						n := min(chunk, left)
						_, err = f.Write(buf[:n])
					}
					if cerr := f.Close(); err == nil {
						err = cerr
					}
				}
				if err != nil {
					fail.Do(func() { fmt.Fprintln(os.Stderr, err); os.Exit(1) })
				}
			}
		}(w)
	}
	start := time.Now()
	for i := from; i < to; i++ {
		next <- i
		if (i-from)%1000000 == 999999 {
			fmt.Fprintf(os.Stderr, "gen: %d files, %.0f/s\n", i-from+1,
				float64(i-from+1)/time.Since(start).Seconds())
		}
	}
	close(next)
	wg.Wait()
}

func status(pid int) (name string, hwm, rss int) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "Name:":
			name = f[1]
		case "VmHWM:":
			hwm, _ = strconv.Atoi(f[1])
		case "VmRSS:":
			rss, _ = strconv.Atoi(f[1])
		}
	}
	return
}

func children(pid int) []int {
	var out []int
	tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", pid))
	for _, t := range tasks {
		b, _ := os.ReadFile(t)
		for _, s := range strings.Fields(string(b)) {
			if c, err := strconv.Atoi(s); err == nil {
				out = append(out, c)
				out = append(out, children(c)...)
			}
		}
	}
	return out
}

func watch(a []string) {
	root, iv := atoi(a[0]), time.Duration(atoi(a[1]))*time.Millisecond
	peak := map[string]int{}
	maxSum := 0
	for {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", root))
		if err != nil || strings.Contains(string(b), ") Z ") {
			break
		}
		sum := 0
		for _, p := range append([]int{root}, children(root)...) {
			name, hwm, rss := status(p)
			if hwm > peak[name] {
				peak[name] = hwm
			}
			sum += rss
		}
		maxSum = max(maxSum, sum)
		time.Sleep(iv)
	}
	for n, v := range peak {
		if n != "" {
			fmt.Printf("hwm_kib %s %d\n", n, v)
		}
	}
	fmt.Printf("tree_rss_sum_kib %d\n", maxSum)
}
EOF
	(cd "$dir" && "$go" build -o "$HELPER" .) || die "building the helper failed"
	rm -rf "$dir"
}

# --- pools -------------------------------------------------------------------
check_name() {
	case "$1" in tiertest-zmem*) ;; *) die "refusing pool name $1" ;; esac
}

# mkpool <pool>: special vdev + two HDD-class vdevs, all sparse image files
mkpool() {
	local pool=$1 dir=$BASE/$1
	check_name "$pool"
	if zpool list -H "$pool" >/dev/null 2>&1; then
		log "pool $pool exists, reusing it"
		return
	fi
	mkdir -p "$dir"
	truncate -s "$IMG_SIZE" "$dir/hdd1.img" "$dir/hdd2.img" "$dir/ssd1.img"
	zpool create -o ashift=12 -O atime=off -O mountpoint="$BASE/mnt/$pool" \
		"$pool" "$dir/hdd1.img" "$dir/hdd2.img" special "$dir/ssd1.img"
}

rmpool() {
	local pool=$1
	check_name "$pool"
	if [ "$KEEP" = 1 ]; then
		log "KEEP=1: keeping $pool"
		return
	fi
	zpool list -H "$pool" >/dev/null 2>&1 && zpool destroy "$pool"
	rm -rf "${BASE:?}/$pool" "$BASE/mnt/$pool"
}

cleanup() {
	local p
	for p in $(zpool list -H -o name); do
		case "$p" in tiertest-zmem*) log "destroying $p"; zpool destroy "$p" ;; esac
	done
	find "$BASE" -maxdepth 2 -name '*.img' -delete 2>/dev/null || true
	find "$BASE" -mindepth 1 -maxdepth 1 -type d -name 'tiertest-zmem*' -empty -delete 2>/dev/null || true
	rm -rf "$BASE/mnt"
	rmdir "$BASE" 2>/dev/null || true # kept if it holds the results
}

# --- measuring -----------------------------------------------------------------
# tv <file> <field>: a field of /usr/bin/time -v
tv() {
	case "$2" in
	rss) awk -F': ' '/Maximum resident set size/{print $2}' "$1" ;;
	user) awk -F': ' '/User time/{print $2}' "$1" ;;
	sys) awk -F': ' '/System time/{print $2}' "$1" ;;
	wall) awk -F': ' '/Elapsed \(wall clock\)/{n=split($2,a,":"); s=0; for(i=1;i<=n;i++) s=s*60+a[i]; print s}' "$1" ;;
	esac
}

ROW_HDR="scenario\tpoint\tfiles\tblock_lines\tbp_count\tprog\tvariant\trep\tpeak_rss_kib\tzdb_hwm_kib\ttree_rss_kib\twall_s\tuser_s\tsys_s"
row() { printf '%s\n' "$*" | tr ' ' '\t' >>"$OUT/results.tsv"; }

# zdb_run <scenario> <point> <files> <variant> <rep> [env...] -- [zdb options...]
zdb_run() {
	local scen=$1 point=$2 files=$3 variant=$4 rep=$5 tag
	shift 5
	local envs=() opts=()
	while [ $# -gt 0 ] && [ "$1" != -- ]; do envs+=("$1"); shift; done
	[ $# -gt 0 ] && shift
	opts=("$@")
	tag="$OUT/raw/$scen-$point-zdb-$variant-$rep"
	mkdir -p "$OUT/raw"
	/usr/bin/time -v -o "$tag.time" env "${envs[@]}" zdb "${opts[@]}" -bbbbb -L "$POOL" |
		LC_ALL=C awk '/^objset /{n++} /bp count:/{bp=$3} END{print n+0, bp+0}' >"$tag.count"
	local lines bp
	read -r lines bp <"$tag.count"
	row "$scen $point $files $lines $bp zdb $variant $rep $(tv "$tag.time" rss) - - $(tv "$tag.time" wall) $(tv "$tag.time" user) $(tv "$tag.time" sys)"
	log "zdb $scen $point $variant #$rep: lines=$lines rss=$(tv "$tag.time" rss) KiB wall=$(tv "$tag.time" wall) s"
}

# zdbT_measure <scenario> <point> <files>: `zdb -TTTT <pool>` (cloned blocks)
zdbT_measure() {
	local r tag lines
	for r in $(seq "$REPS"); do
		tag="$OUT/raw/$1-$2-zdbT-$r"
		mkdir -p "$OUT/raw"
		/usr/bin/time -v -o "$tag.time" zdb -TTTT "$POOL" | wc -l >"$tag.count"
		lines=$(cat "$tag.count")
		row "$1 $2 $3 $lines - zdb-TTTT default $r $(tv "$tag.time" rss) - - $(tv "$tag.time" wall) $(tv "$tag.time" user) $(tv "$tag.time" sys)"
		log "zdb -TTTT $1 $2 #$r: lines=$lines rss=$(tv "$tag.time" rss) KiB wall=$(tv "$tag.time" wall) s"
	done
}

# zdb_measure <scenario> <point> <files>
zdb_measure() {
	local r
	zpool sync "$POOL"
	for r in $(seq "$REPS"); do zdb_run "$1" "$2" "$3" default "$r" --; done
	case " $ZDB_VARIANTS_AT " in *" $2 "*) zdb_variants "$@" ;; esac
}

# The variants: glibc malloc arenas (zdb runs ~100 threads), the traversal
# prefetch budget, the dbuf caches, the hash table sizing. zdb's ARC is fixed
# at 256 MiB by zdb itself after option parsing (zdb.c), "zfs_arc_max" is no
# tunable in userland.
zdb_variants() {
	local r
	for r in $(seq "$REPS"); do
		zdb_run "$1" "$2" "$3" arena2 "$r" MALLOC_ARENA_MAX=2 --
		zdb_run "$1" "$2" "$3" arena1 "$r" MALLOC_ARENA_MAX=1 --
		zdb_run "$1" "$2" "$3" pd8m "$r" -- -o zfs_pd_bytes_max=8388608
		zdb_run "$1" "$2" "$3" dbuf8 "$r" -- -o dbuf_cache_shift=8 -o dbuf_metadata_cache_shift=8
		zdb_run "$1" "$2" "$3" avgblk64k "$r" -- -o zfs_arc_average_blocksize=65536
		zdb_run "$1" "$2" "$3" nopf "$r" -- -o zfs_traverse_indirect_prefetch_limit=0 -o zfs_pd_bytes_max=0
		zdb_run "$1" "$2" "$3" all "$r" MALLOC_ARENA_MAX=2 -- -o zfs_pd_bytes_max=8388608 \
			-o dbuf_cache_shift=8 -o dbuf_metadata_cache_shift=8 -o zfs_arc_average_blocksize=65536
	done
}

# tierd_run <scenario> <point> <files> <variant> <rep> [env...]
tierd_run() {
	local scen=$1 point=$2 files=$3 variant=$4 rep=$5 tag pid
	shift 5
	tag="$OUT/raw/$scen-$point-tierd-$variant-$rep"
	mkdir -p "$OUT/raw" "$OUT/state-$POOL"
	/usr/bin/time -v -o "$tag.time" env "$@" "$TIERD" --config "$OUT/$POOL.yaml" \
		--state-dir "$OUT/state-$POOL" --log-format text run-once --dry-run >"$tag.log" 2>&1 &
	pid=$!
	"$HELPER" watch "$pid" 20 >"$tag.watch"
	wait "$pid" || die "dry run failed, see $tag.log"
	local own zdbh tree
	own=$(awk '$1=="hwm_kib" && $2=="zfs-tierd"{print $3}' "$tag.watch")
	zdbh=$(awk '$1=="hwm_kib" && $2=="zdb"{print $3}' "$tag.watch")
	tree=$(awk '$1=="tree_rss_sum_kib"{print $2}' "$tag.watch")
	row "$scen $point $files - - zfs-tierd $variant $rep ${own:-0} ${zdbh:-0} ${tree:-0} $(tv "$tag.time" wall) $(tv "$tag.time" user) $(tv "$tag.time" sys)"
	log "tierd $scen $point $variant #$rep: own=${own} KiB zdb=${zdbh} KiB tree=${tree} KiB wall=$(tv "$tag.time" wall) s cpu=$(tv "$tag.time" user)+$(tv "$tag.time" sys) s (incl. zdb)"
}

median_own() { # median zfs-tierd peak of the default runs at a point
	awk -F'\t' -v s="$1" -v p="$2" '$1==s && $2==p && $6=="zfs-tierd" && $7=="default"{print $9}' \
		"$OUT/results.tsv" | sort -n | awk '{a[NR]=$1} END{print a[int((NR+1)/2)]}'
}

# tierd_measure <scenario> <point> <files> <datasets...>
tierd_measure() {
	[ -n "$TIERD" ] || return 0
	local scen=$1 point=$2 files=$3 v r lim
	shift 3
	{
		echo 'schedule: "02:00-06:00"'
		echo 'datasets:'
		for d in "$@"; do
			printf '  - name: %s\n    enabled: true\n    ssd_value: 16M\n    rules:\n      min_age: 0\n' "$d"
		done
	} >"$OUT/$POOL.yaml"
	zpool sync "$POOL"
	for v in $TIERD_VARIANTS; do
		for r in $(seq "$REPS"); do
			case $v in
			default) tierd_run "$scen" "$point" "$files" "$v" "$r" ;;
			gogc50) tierd_run "$scen" "$point" "$files" "$v" "$r" GOGC=50 ;;
			memlimit70 | memlimit70-gogcoff)
				lim=$(($(median_own "$scen" "$point") * 70 / 100 / 1024))MiB
				if [ "$v" = memlimit70 ]; then
					tierd_run "$scen" "$point" "$files" "$v:$lim" "$r" GOMEMLIMIT="$lim"
				else
					tierd_run "$scen" "$point" "$files" "$v:$lim" "$r" GOMEMLIMIT="$lim" GOGC=off
				fi
				;;
			*) die "unknown variant $v" ;;
			esac
		done
	done
}

gen() { # gen <dir> <from> <to> <size> <fill>
	log "generating files $2..$3 of $4 bytes in $1"
	"$HELPER" gen "$1" "$2" "$3" "$4" 1000 "$WORKERS" "$5"
}

# --- scenarios -----------------------------------------------------------------
scen_files() {
	POOL=tiertest-zmem-f
	local scen=files
	[ "$SSD_PCT" = 10 ] || scen=files-ssd$SSD_PCT
	mkpool "$POOL"
	local ds=$POOL/data mnt=$BASE/mnt/$POOL/data have=0 n hdd
	zfs list -H "$ds" >/dev/null 2>&1 ||
		zfs create -o recordsize=1M -o compression=off -o special_small_blocks=16M "$ds"
	have=$(find "$mnt" -mindepth 2 -maxdepth 2 -type f 2>/dev/null | wc -l)
	for n in "$@"; do
		if [ "$n" -gt "$have" ]; then
			hdd=$((have + (n - have) * (100 - SSD_PCT) / 100))
			zfs set special_small_blocks=0 "$ds"
			gen "$mnt" "$have" "$hdd" 4096 random
			zfs set special_small_blocks=16M "$ds"
			gen "$mnt" "$hdd" "$n" 4096 random
			have=$n
		fi
		zpool list -Hp -o name,alloc "$POOL" >>"$OUT/pool-alloc.txt"
		zdb_measure "$scen" "$n" "$n"
		case " $TIERD_AT " in *" $n "*) tierd_measure "$scen" "$n" "$n" "$ds" ;; esac
	done
	rmpool "$POOL"
}

scen_blocks() {
	local rs=$1 files=$2 size
	shift 2
	POOL=tiertest-zmem-b$(echo "$rs" | tr 'A-Z' 'a-z')
	mkpool "$POOL"
	local ds=$POOL/data mnt=$BASE/mnt/$POOL/data
	zfs list -H "$ds" >/dev/null 2>&1 ||
		zfs create -o recordsize="$rs" -o compression=lz4 -o special_small_blocks=0 "$ds"
	for size in "$@"; do
		gen "$mnt" 0 "$files" "$(numfmt --from=iec "$size")" "$FILL"
		zpool list -Hp -o name,alloc "$POOL" >>"$OUT/pool-alloc.txt"
		zdb_measure "blocks-$rs" "$size" "$files"
		[ "$TIERD_AT" = last ] && [ "$size" = "${!#}" ] && tierd_measure "blocks-$rs" "$size" "$files" "$ds"
	done
	rmpool "$POOL"
}

scen_snaps() {
	local files=$1 snaps=$2 changed=$3 s from
	POOL=tiertest-zmem-s
	mkpool "$POOL"
	local ds=$POOL/data mnt=$BASE/mnt/$POOL/data
	zfs create -o recordsize=1M -o compression=off -o special_small_blocks=0 "$ds"
	gen "$mnt" 0 "$files" 4096 random
	zdb_measure snaps 0 "$files"
	for s in $(seq "$snaps"); do
		zfs snapshot "$ds@s$s"
		from=$(((s - 1) * changed % files))
		gen "$mnt" "$from" "$((from + changed))" 4096 random
		zpool list -Hp -o name,alloc "$POOL" >>"$OUT/pool-alloc.txt"
		zdb_measure snaps "$s" "$files"
		[ "$TIERD_AT" = last ] && [ "$s" = "$snaps" ] && tierd_measure snaps "$s" "$files" "$ds"
	done
	rmpool "$POOL"
}

scen_clones() {
	local rs=$1 size=$2 have=0 n
	shift 2
	POOL=tiertest-zmem-c
	mkpool "$POOL"
	local ds=$POOL/data mnt=$BASE/mnt/$POOL/data
	zfs create -o recordsize="$rs" -o compression=off -o special_small_blocks=0 "$ds"
	mkdir -p "$mnt/src"
	for n in "$@"; do
		gen "$mnt/src" "$have" "$n" "$(numfmt --from=iec "$size")" random
		have=$n
		rm -rf "$mnt/copy"
		zpool sync "$POOL"
		cp -r --reflink=never "$mnt/src" "$mnt/copy"
		zpool sync "$POOL"
		zpool get -Hp -o property,value bcloneused,bclonesaved "$POOL" | tr '\n' ' ' >>"$OUT/pool-alloc.txt"
		zpool list -Hp -o name,alloc "$POOL" >>"$OUT/pool-alloc.txt"
		zdb_measure clones "$n-plain" "$((2 * n))"
		tierd_measure clones "$n-plain" "$((2 * n))" "$ds"
		rm -rf "$mnt/copy"
		zpool sync "$POOL"
		cp -r --reflink=always "$mnt/src" "$mnt/copy"
		zpool sync "$POOL"
		zpool get -Hp -o property,value bcloneused,bclonesaved "$POOL" | tr '\n' ' ' >>"$OUT/pool-alloc.txt"
		zpool list -Hp -o name,alloc "$POOL" >>"$OUT/pool-alloc.txt"
		zdb_measure clones "$n-clone" "$((2 * n))"
		zdbT_measure clones "$n-clone" "$((2 * n))"
		tierd_measure clones "$n-clone" "$((2 * n))" "$ds"
	done
	rmpool "$POOL"
}

scen_dedup() {
	local rs=$1 size=$2 n
	shift 2
	POOL=tiertest-zmem-d
	mkpool "$POOL"
	local ds=$POOL/data dd=$POOL/dd mnt=$BASE/mnt/$POOL
	zfs create -o recordsize=1M -o compression=off -o special_small_blocks=16M "$ds"
	gen "$mnt/data" 0 10000 4096 random
	zfs create -o recordsize="$rs" -o compression=off -o special_small_blocks=0 "$dd"
	for n in "$@"; do
		zfs set dedup=off "$dd"
		gen "$mnt/dd" 0 "$n" "$(numfmt --from=iec "$size")" random
		zpool sync "$POOL"
		zpool list -Hp -o name,alloc,dedupratio "$POOL" >>"$OUT/pool-alloc.txt"
		zdb_measure dedup "$n-plain" "$n"
		tierd_measure dedup "$n-plain" "$n" "$ds"
		zfs set dedup=on "$dd"
		gen "$mnt/dd" 0 "$n" "$(numfmt --from=iec "$size")" random
		zpool sync "$POOL"
		zpool list -Hp -o name,alloc,dedupratio "$POOL" >>"$OUT/pool-alloc.txt"
		zdb_measure dedup "$n-dedup" "$n"
		tierd_measure dedup "$n-dedup" "$n" "$ds"
	done
	rmpool "$POOL"
}

# --- main ------------------------------------------------------------------------
[ $# -ge 1 ] || die "usage: $0 files <n>... | blocks <recordsize> <files> <size>... | snaps <files> <snapshots> <changed> | clones <recordsize> <filesize> <files>... | dedup <recordsize> <filesize> <files>... | cleanup"
[ -z "$TIERD" ] || [ -x "$TIERD" ] || die "TIERD=$TIERD is not executable"
cmd=$1
shift
case $cmd in
cleanup) cleanup; exit 0 ;;
files | blocks | snaps | clones | dedup)
	mkdir -p "$OUT"
	[ -f "$OUT/results.tsv" ] || printf "$ROW_HDR\n" >"$OUT/results.tsv"
	build_helper
	;;
*) die "unknown scenario $cmd" ;;
esac
{
	echo "# $(date -Is) $cmd $*"
	zfs version | tr '\n' ' '
	echo
	echo "RAM $(awk '/MemTotal/{print $2}' /proc/meminfo) KiB, $(nproc) CPUs, REPS=$REPS"
} >>"$OUT/runs.txt"
trap 'log "failed; pools are left for inspection (cleanup: $0 cleanup)"' ERR
"scen_$cmd" "$@"
log "done; results in $OUT/results.tsv"
