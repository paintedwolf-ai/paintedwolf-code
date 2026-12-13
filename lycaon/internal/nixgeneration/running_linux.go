package nixgeneration

import "os"

// runningLayout reads the generation through the running ELF descriptor.
func runningLayout() (*Layout, error) {
	executable, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return nil, err
	}
	image, err := os.Open("/proc/self/exe")
	if err != nil {
		return nil, err
	}
	defer func() { _ = image.Close() }()
	return readLayout(executable, image)
}
