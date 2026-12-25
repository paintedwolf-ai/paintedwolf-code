//go:build !linux

package confine

import (
	"os"

	"github.com/lycaon/lycaon/internal/socketref"
)

// SocketGrant is one host-approved exact AF_UNIX connect literal.
type SocketGrant struct {
	ApprovedPath string
	ResolvedPath string
	Binding      socketref.Binding `json:"socket_binding,omitempty,omitzero"`
}

func prepareCredentialSocket(c Confinement) (Confinement, func(), error) {
	return c, func() {}, nil
}

func socketCommandFiles(Confinement) ([]*os.File, func(), error) { return nil, func() {}, nil }

func appendSocketCommandFiles(extra, _ []*os.File) ([]*os.File, error) { return extra, nil }
