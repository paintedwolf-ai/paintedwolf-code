//go:build !linux && !darwin

package declindex

import "os"

func defaultChangeFloor(*os.File) (int64, bool) { return 0, false }
