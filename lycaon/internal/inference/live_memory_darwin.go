//go:build darwin && arm64 && cgo

package inference

/*
#include <dispatch/dispatch.h>
#include <errno.h>
#include <mach/mach.h>
#include <stdint.h>
#include <sys/sysctl.h>

static int pw_live_memory(vm_statistics64_data_t *stats, uint64_t *page_bytes, int *pressure) {
	mach_port_t host = mach_host_self();
	vm_size_t page_size = 0;
	// Use the stable prefix that contains every counter used below.
	const mach_msg_type_number_t required = HOST_VM_INFO64_REV1_COUNT;
	mach_msg_type_number_t count = required;
	kern_return_t status = host_page_size(host, &page_size);
	if (status == KERN_SUCCESS) {
		status = host_statistics64(host, HOST_VM_INFO64, (host_info64_t)stats, &count);
	}
	mach_port_deallocate(mach_task_self(), host);
	if (status != KERN_SUCCESS || count != required || page_size == 0) {
		return EIO;
	}

	int level = 0;
	size_t level_size = sizeof(level);
	if (sysctlbyname("kern.memorystatus_vm_pressure_level", &level, &level_size, NULL, 0) != 0) {
		return errno;
	}
	if (level_size != sizeof(level)) {
		return EIO;
	}
	switch (level) {
	case DISPATCH_MEMORYPRESSURE_NORMAL:
	case DISPATCH_MEMORYPRESSURE_WARN:
	case DISPATCH_MEMORYPRESSURE_CRITICAL:
		*pressure = level == DISPATCH_MEMORYPRESSURE_NORMAL ? 0 : (level == DISPATCH_MEMORYPRESSURE_WARN ? 1 : 2);
		break;
	default:
		return EIO;
	}

	*page_bytes = page_size;
	return 0;
}
*/
import "C"

import "syscall"

// ReadLiveMemory samples macOS without initializing a GPU device.
func ReadLiveMemory() (LiveMemory, error) {
	var stats C.vm_statistics64_data_t
	var pageBytes C.uint64_t
	var pressured C.int
	if status := C.pw_live_memory(&stats, &pageBytes, &pressured); status != 0 {
		return LiveMemory{}, syscall.Errno(status)
	}
	return unifiedMemorySnapshot(uint64(pageBytes), uint64(stats.free_count),
		uint64(stats.external_page_count), uint64(stats.speculative_count), MemoryPressure(pressured)), nil
}

func unifiedMemorySnapshot(pageBytes, freePages, fileBackedPages, speculativePages uint64, level MemoryPressure) LiveMemory {
	// XNU counts speculative pages as both free and pageable file cache.
	// Count them once, and credit file-backed pages without relying on swapping.
	fileCachePages := fileBackedPages - min(fileBackedPages, speculativePages)
	return LiveMemory{AvailableBytes: (freePages + fileCachePages) * pageBytes, Pressure: level}
}
