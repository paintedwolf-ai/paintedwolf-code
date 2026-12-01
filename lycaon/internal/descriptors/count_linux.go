package descriptors

func countNativeFDs() (map[uintptr]struct{}, bool) { return countDirectory("/proc/self/fd") }
