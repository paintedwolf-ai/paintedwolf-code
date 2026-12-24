package fseffect

import (
	"os"

	"golang.org/x/sys/windows"
)

// LinkedIdentity uses the held file, never its possibly replaced spelling.
func (r *ReadRoot) LinkedIdentity(rel string) (func(os.FileInfo) bool, error) {
	file, err := r.OpenExact(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, err
	}
	var found windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &found); err != nil {
		return nil, err
	}
	if found.NumberOfLinks < 2 {
		return nil, nil
	}
	return func(other os.FileInfo) bool { return os.SameFile(info, other) }, nil
}
