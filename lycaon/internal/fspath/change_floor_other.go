//go:build !linux && !darwin

package fspath

import "os"

func FileChangeFloor(*os.File) ChangeFloor   { return ChangeFloor{} }
func FolderChangeFloor(*os.File) ChangeFloor { return ChangeFloor{} }
