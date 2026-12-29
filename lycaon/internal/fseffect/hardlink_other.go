//go:build !darwin && !linux

package fseffect

import "os"

// LinkIntoStaging is unavailable here; callers fall back to copying.
func LinkIntoStaging(_, _ Location) error { return ErrUnsupported }

func LinkRegularChild(*os.Root, string, *os.Root, string) error { return ErrUnsupported }
