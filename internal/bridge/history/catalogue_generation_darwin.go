package history

import (
	"fmt"
	"hash"
	"io/fs"
	"syscall"
)

func addFileIdentity(digest hash.Hash, _ string, info fs.FileInfo) error {
	stat := info.Sys().(*syscall.Stat_t)
	fmt.Fprintf(digest, "%d %d %d %d\n", stat.Dev, stat.Ino, stat.Ctimespec.Sec, stat.Ctimespec.Nsec)
	return nil
}
