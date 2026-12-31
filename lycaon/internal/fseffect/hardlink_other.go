//go:build !darwin && !linux

package fseffect

import "os"

func LinkRegularChild(*os.Root, string, *os.Root, string) error { return ErrUnsupported }
