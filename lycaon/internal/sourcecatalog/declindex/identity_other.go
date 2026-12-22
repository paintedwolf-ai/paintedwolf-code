//go:build !unix

package declindex

import "os"

func fileDeviceID(os.FileInfo) (uint64, bool) {
	return 0, false
}

func fileIdentityKey(os.FileInfo) string {
	return ""
}
