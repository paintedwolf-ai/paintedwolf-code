//go:build !darwin && !linux

package sessions

import "os"

func listingHandle(dir *os.File) *os.File { return dir }
