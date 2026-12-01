package descriptors

func countNativeFDs() (int, bool) { return countDirectory("/proc/self/fd") }
