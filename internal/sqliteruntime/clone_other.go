//go:build !darwin

package sqliteruntime

import "errors"

func cloneFile(from, to string) error {
	return errors.ErrUnsupported
}
