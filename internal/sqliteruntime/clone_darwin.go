//go:build darwin

package sqliteruntime

import "golang.org/x/sys/unix"

func cloneFile(from, to string) error {
	return unix.Clonefile(from, to, unix.CLONE_NOFOLLOW)
}
