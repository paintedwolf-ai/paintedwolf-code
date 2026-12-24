package confine_test

import "golang.org/x/sys/unix"

func init() {
	exchangeNames = func(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }
}
