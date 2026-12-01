package history

import (
	"fmt"
	"hash"
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func addFileIdentity(digest hash.Hash, path string, info fs.FileInfo) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return ErrCatalogueVerificationPending
	}
	file := windows.Handle(f.Fd())
	var id windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(file, &id); err != nil {
		return err
	}
	// FILE_BASIC_INFO contains creation, access, write and change timestamps.
	// Access time is deliberately excluded from the checkpoint.
	var basic struct {
		Created, Accessed, Written, Changed int64
		Attributes                          uint32
		_                                   uint32
	}
	if err = windows.GetFileInformationByHandleEx(file, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return err
	}
	fmt.Fprintf(digest, "%d %d %d %d\n", id.VolumeSerialNumber, id.FileIndexHigh, id.FileIndexLow, basic.Changed)
	return nil
}
