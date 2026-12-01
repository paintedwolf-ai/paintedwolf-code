//go:build linux || darwin

package socketref

import "github.com/lycaon/lycaon/internal/descriptors"

// Open retains one local destination. Darwin may hold a guard for a second
// volume in addition to the private reference directory.
func Open(path string) (*Reference, error) {
	charge, ok := descriptors.Process().TryAcquire(descriptors.Transient, 2)
	if !ok {
		return nil, descriptors.ErrCapacity
	}
	ref, err := openNative(path)
	if err != nil {
		charge.Release()
		descriptors.Process().NoteError(err)
		return nil, err
	}
	charge.Attach(ref.file.Fd())
	ref.resource = charge
	return ref, nil
}
