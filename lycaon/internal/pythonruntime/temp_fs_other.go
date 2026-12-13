//go:build !unix

package pythonruntime

import "io/fs"

func fileNlink(fs.FileInfo) uint64 { return 1 }
