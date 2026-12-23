//go:build !darwin && !linux

package sessions

import (
	"os"

	"github.com/lycaon/lycaon/internal/descriptors"
)

func listingHandle(dir *os.File) *os.File { return dir }

func leaseWalkParent() *descriptors.Lease                 { return nil }
func openChildListing(*os.File, string) (*os.File, error) { return nil, os.ErrInvalid }
