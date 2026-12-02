//go:build !linux && !darwin

package confine_test

import "errors"

func sysvShmCreate(int) (int, error)       { return -1, errors.ErrUnsupported }
func sysvShmWrite(int, []byte) error       { return errors.ErrUnsupported }
func sysvShmRead(int, int) ([]byte, error) { return nil, errors.ErrUnsupported }
func sysvShmRemove(int) error              { return errors.ErrUnsupported }
func sysvSemCreate() (int, error)          { return -1, errors.ErrUnsupported }
func sysvSemGetVal(int) (int, error)       { return -1, errors.ErrUnsupported }
func sysvSemAdd(int, int16) error          { return errors.ErrUnsupported }
func sysvSemRemove(int) error              { return errors.ErrUnsupported }
func runPlatformSysVForeignProbe() error   { return errors.ErrUnsupported }
