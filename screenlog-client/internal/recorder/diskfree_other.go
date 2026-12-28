//go:build !darwin && !linux && !freebsd

package recorder

import "errors"

// FreeDiskBytes is unsupported on this platform stub.
func FreeDiskBytes(_ string) (int64, error) {
	return 0, errors.New("disk free query unsupported on this OS")
}
