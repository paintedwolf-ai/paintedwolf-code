//go:build !linux

package confine

import "os"

type socketGrantPlatform struct{}

func prepareCredentialSocket(c Confinement) (Confinement, func(), error) {
	return c, func() {}, nil
}

func socketCommandFiles(Confinement) ([]*os.File, func(), error) { return nil, func() {}, nil }

func appendSocketCommandFiles(extra, _ []*os.File) ([]*os.File, error) { return extra, nil }
