package mover

import (
	"errors"
	"fmt"
	"maps"
	"runtime"
	"sync"

	"zfs-tierd/internal/rewrite"
	"zfs-tierd/internal/scan"
)

// OpenProbe returns the files of p's members among want that someone has
// open for writing: the plan skips them as open, every batch
// checks its files again, the correction run rewrites them without -P.
// An error that is a *scan.BlindError means open files cannot be probed
// at all (file leases unavailable): nothing may be moved.
type OpenProbe func(p *Plan, want map[key]bool) (map[key]bool, error)

// defaultOpenProbe is NewEnv's OpenProbe; unit tests replace it (TestMain:
// their trees are not on ZFS).
var defaultOpenProbe OpenProbe = leaseProbe

// probeWorkers is how many files are probed at once.
var probeWorkers = min(runtime.NumCPU(), 8)

// probeChunk bounds the paths built at once (no string
// per file of the tree).
const probeChunk = 4096

// leaseProbe probes every file of want with a read lease
// (rewrite.Root.Probe), member by member, probeWorkers at a time. A file
// another process holds a lease on (rewrite.Leased) counts as open
// without a probe: the rewrite's write open would start the lease's
// break and fail. So does a running program (rewrite.Running): the
// rewrite fails with ETXTBSY. A member whose root cannot be opened (unmounted since
// the plan) is left to the batch's mount check. Files gone or replaced since the scan count as
// not open (the batch's ctime check skips them).
func leaseProbe(p *Plan, want map[key]bool) (map[key]bool, error) {
	byMember := map[int][]uint64{}
	for k := range want {
		byMember[k.m] = append(byMember[k.m], k.ino)
	}
	open := map[key]bool{}
	for mi, inos := range byMember {
		m := p.Members[mi]
		root, err := rewrite.OpenRoot(m.Mountpoint, m.Tree.Dev)
		if err != nil {
			continue
		}
		// /proc/locks unreadable: the probe and the rewrite's open
		// (EAGAIN: skipped as open) still find leased files.
		leased, _ := rewrite.Leased(root.Dev)
		// /proc unreadable: the rewrite still skips them (ETXTBSY).
		running, _ := rewrite.Running(root.Dev)
		if len(running) > 0 && leased == nil {
			leased = map[uint64]bool{}
		}
		maps.Copy(leased, running)
		err = probeMember(root, m.Tree, inos, leased, func(ino uint64) { open[key{mi, ino}] = true })
		root.Close()
		if err != nil {
			return nil, err
		}
	}
	return open, nil
}

// probeMember probes the files inos of tree beneath root and calls found
// (serialized) for each that is open for writing or leased (not probed).
func probeMember(root *rewrite.Root, tree *scan.Tree, inos []uint64, leased map[uint64]bool, found func(uint64)) error {
	type job struct {
		rel string
		ino uint64
	}
	var (
		mu       sync.Mutex
		firstErr error
	)
	for start := 0; start < len(inos); start += probeChunk {
		var jobs []job
		for _, ino := range inos[start:min(start+probeChunk, len(inos))] {
			if leased[ino] {
				found(ino)
				continue
			}
			if i, ok := tree.Index(ino); ok {
				jobs = append(jobs, job{tree.Path(i), ino})
			}
		}
		next := make(chan job)
		var wg sync.WaitGroup
		for range probeWorkers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range next {
					isOpen, err := root.Probe(j.rel, j.ino)
					mu.Lock()
					switch {
					case errors.Is(err, rewrite.ErrNoLease) && firstErr == nil:
						firstErr = &scan.BlindError{Cause: fmt.Sprintf("%v (%s)", err, j.rel)}
					case isOpen:
						found(j.ino)
					}
					mu.Unlock()
				}
			}()
		}
		for _, j := range jobs {
			next <- j
		}
		close(next)
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
	}
	return nil
}
