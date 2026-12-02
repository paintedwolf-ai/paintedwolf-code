//go:build !darwin

package confine_test

func runPlatformSysVForeignProbe() error {
	return errSysVForeignUnsupported
}
