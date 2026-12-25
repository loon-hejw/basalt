package filetree

import (
	"errors"

	"golang.org/x/sys/unix"
)

func ExchangeDirs(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }

func cloneFile(src, dst string) (bool, error) {
	err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTSUP) {
		return false, nil
	}
	return err == nil, err
}
