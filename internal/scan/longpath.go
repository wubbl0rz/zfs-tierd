package scan

import (
	"strings"

	"golang.org/x/sys/unix"
)

// pathMax is PATH_MAX: the kernel refuses longer path arguments.
const pathMax = 4096

// resolveBeneath are the resolve flags of the rewrite (rewrite.Root):
// no "..", no symlinks, no mount crossing, no /proc magic links.
const resolveBeneath = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_MAGICLINKS

// openBeneath opens rel (relative, slash-separated) beneath the directory
// dir with openat2 and resolveBeneath; a rel of PATH_MAX bytes or more is
// resolved in steps below PATH_MAX.
func openBeneath(dir int, rel string, flags int) (int, error) {
	if rel == "" {
		rel = "."
	}
	cur := dir
	defer func() {
		if cur != dir {
			unix.Close(cur)
		}
	}()
	for len(rel) >= pathMax {
		cut := strings.LastIndexByte(rel[:pathMax-1], '/')
		if cut <= 0 {
			return -1, unix.ENAMETOOLONG
		}
		fd, err := openat2(cur, rel[:cut], unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW)
		if err != nil {
			return -1, err
		}
		if cur != dir {
			unix.Close(cur)
		}
		cur, rel = fd, rel[cut+1:]
	}
	return openat2(cur, rel, flags)
}

func openat2(dir int, path string, flags int) (int, error) {
	for {
		fd, err := unix.Openat2(dir, path, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: resolveBeneath})
		if err != unix.EINTR {
			return fd, err
		}
	}
}
