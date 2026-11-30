//go:build darwin && arm64 && cgo

package inference

/*
#include <dispatch/dispatch.h>
#include <errno.h>
#include <mach/mach.h>
#include <stdint.h>
#include <sys/sysctl.h>

static int pw_live_memory(uint64_t *available, int *pressured) {
	mach_port_t host = mach_host_self();
	vm_size_t page_size = 0;
	vm_statistics64_data_t stats = {0};
	// Use the stable prefix that contains every counter used below.
	const mach_msg_type_number_t required = HOST_VM_INFO64_REV1_COUNT;
	mach_msg_type_number_t count = required;
	kern_return_t status = host_page_size(host, &page_size);
	if (status == KERN_SUCCESS) {
		status = host_statistics64(host, HOST_VM_INFO64, (host_info64_t)&stats, &count);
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
		*pressured = level != DISPATCH_MEMORYPRESSURE_NORMAL;
		break;
	default:
		return EIO;
	}

	// Charge every potentially busy page against the file-backed count
	// before giving credit for inactive cache. Purgeable and inactive file
	// pages can overlap, so count only the larger category.
	uint64_t busy = (uint64_t)stats.active_count + stats.speculative_count + stats.throttled_count;
	uint64_t inactive_cache = stats.external_page_count > busy ? stats.external_page_count - busy : 0;
	if (inactive_cache > stats.inactive_count) {
		inactive_cache = stats.inactive_count;
	}
	uint64_t reclaimable = inactive_cache > stats.purgeable_count ? inactive_cache : stats.purgeable_count;

	// free_count already includes speculative pages.
	*available = ((uint64_t)stats.free_count + reclaimable) * page_size;
	return 0;
}
*/
import "C"

import "syscall"

// ReadLiveMemory samples macOS without initializing a GPU device.
func ReadLiveMemory() (LiveMemory, error) {
	var available C.uint64_t
	var pressured C.int
	if status := C.pw_live_memory(&available, &pressured); status != 0 {
		return LiveMemory{}, syscall.Errno(status)
	}
	return LiveMemory{AvailableBytes: uint64(available), UnderPressure: pressured != 0}, nil
}
