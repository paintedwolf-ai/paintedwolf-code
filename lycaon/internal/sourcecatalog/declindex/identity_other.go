//go:build !unix

package declindex

import "os"

func fileIdentityKey(os.FileInfo) string {
	return ""
}
