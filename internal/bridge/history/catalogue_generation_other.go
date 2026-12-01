//go:build !darwin && !linux && !windows

package history

import (
	"fmt"
	"hash"
	"io/fs"
	"reflect"
)

func addFileIdentity(digest hash.Hash, _ string, info fs.FileInfo) error {
	// Other Unix variants expose the same metadata under different field
	// names. Do not include access time, which changes during Git reads.
	stat := reflect.Indirect(reflect.ValueOf(info.Sys()))
	if stat.IsValid() && stat.Kind() == reflect.Struct {
		for _, key := range []string{"Dev", "Ino", "Ctim", "Ctimespec", "Ctimspec", "Ctime", "Ctimensec"} {
			if field := stat.FieldByName(key); field.IsValid() && field.CanInterface() {
				fmt.Fprintf(digest, "%v ", field.Interface())
			}
		}
	}
	fmt.Fprintln(digest)
	return nil
}
