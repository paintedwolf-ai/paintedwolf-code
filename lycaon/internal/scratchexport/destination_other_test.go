//go:build !(darwin || linux)

package scratchexport

import "errors"

func makeFIFO(string) error { return errors.ErrUnsupported }
