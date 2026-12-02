//go:build !linux && !darwin

package confinetest

import "errors"

func SysVShmCreate(int) (int, error)       { return -1, errors.ErrUnsupported }
func SysVShmWrite(int, []byte) error       { return errors.ErrUnsupported }
func SysVShmRead(int, int) ([]byte, error) { return nil, errors.ErrUnsupported }
func SysVShmRemove(int) error              { return errors.ErrUnsupported }
func SysVSemCreate() (int, error)          { return -1, errors.ErrUnsupported }
func SysVSemGetVal(int) (int, error)       { return -1, errors.ErrUnsupported }
func SysVSemSetVal(int, int) error         { return errors.ErrUnsupported }
func SysVSemAdd(int, int16) error          { return errors.ErrUnsupported }
func SysVSemRemove(int) error              { return errors.ErrUnsupported }
