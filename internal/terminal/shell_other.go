//go:build !unix

package terminal

import "errors"

func StartShell(string) (Backend, error) {
	return nil, errors.New("shell services are not supported on this operating system")
}
