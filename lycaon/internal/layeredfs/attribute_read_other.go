//go:build !darwin && !linux

package layeredfs

import "os"

func FileXattrs(_ *os.File) (map[string][]byte, error) { return nil, nil }
