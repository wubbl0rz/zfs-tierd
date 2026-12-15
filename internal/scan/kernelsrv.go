package scan

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Kernel file servers write files without a process fd. The read-lease
// probe sees what they hold open, with gaps:
//   - knfsd: NFSv4 opens are seen; NFSv3 has no open state, its file
//     cache keeps a written file open for about 2 s only.
//   - ksmbd: probed like any opener, nothing to report: its opens do
//     not wait for a lease but fail, so an SMB write open within the
//     ~2 µs of a probe fails once, as any non-blocking writer's would.

// Kernel servers (KernelShare.Server).
const ServerNFSv3 = "nfsv3"

// KernelShare is a path a running kernel file server exports whose
// writers are invisible.
type KernelShare struct {
	Server string // ServerNFSv3
	Path   string
}

// KernelPaths says where KernelShares looks.
type KernelPaths struct {
	NFSD string // /proc/fs/nfsd (threads, versions)
	Etab string // /var/lib/nfs/etab (the active exports)
}

// SystemKernelPaths are the real locations.
var SystemKernelPaths = KernelPaths{
	NFSD: "/proc/fs/nfsd",
	Etab: "/var/lib/nfs/etab",
}

// KernelShares returns the paths exported by running kernel file
// servers whose writers stay invisible: the kernel NFS server with
// NFSv3 enabled (threads > 0, "+3" in versions) and its exports from
// etab.
// Nothing is returned for an NFS server without NFSv3: its NFSv4 opens
// are seen by the probe.
func KernelShares(p KernelPaths) []KernelShare {
	var out []KernelShare
	if nfsV3Running(p.NFSD) {
		for _, path := range etabPaths(p.Etab) {
			out = append(out, KernelShare{Server: ServerNFSv3, Path: path})
		}
	}
	return out
}

// nfsV3Running tells whether nfsd runs threads with NFSv3 enabled.
func nfsV3Running(nfsd string) bool {
	b, err := os.ReadFile(filepath.Join(nfsd, "threads"))
	if err != nil {
		return false
	}
	if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err != nil || n == 0 {
		return false
	}
	v, err := os.ReadFile(filepath.Join(nfsd, "versions"))
	if err != nil {
		return true // unknown: assume the default (NFSv3 on)
	}
	return strings.Contains(" "+string(v)+" ", " +3 ")
}

// etabPaths returns the exported paths of an etab file ("<path>\t<client>(<options>)",
// octal escapes as in mountinfo).
func etabPaths(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] != '/' {
			continue
		}
		p, _, _ := strings.Cut(line, "\t")
		p = filepath.Clean(unescapeMount(strings.TrimSpace(p)))
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// SharesUnder returns the shares that overlap one of the directories
// (the mountpoints of a tree): the share is a directory, or above or
// below one.
func SharesUnder(shares []KernelShare, dirs []string) []KernelShare {
	var out []KernelShare
	for _, s := range shares {
		for _, d := range dirs {
			if within(s.Path, d) || within(d, s.Path) {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

// within tells whether p is dir or below it.
func within(p, dir string) bool {
	if dir == "/" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}
