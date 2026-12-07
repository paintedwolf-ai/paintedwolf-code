//go:build darwin && cgo

package descriptors

/*
#include <libproc.h>
#include <stdlib.h>
#include <unistd.h>
// A size-only query reserves slack; the second call returns actual records.
static struct proc_fdinfo* sample_fds(int *count) {
 for (int attempt=0;attempt<3;attempt++){
  int n=proc_pidinfo(getpid(),PROC_PIDLISTFDS,0,NULL,0);
  if(n<=0)return NULL;
  n+=64*sizeof(struct proc_fdinfo);
  struct proc_fdinfo *buf=malloc(n);
  if(!buf)return NULL;
  int used=proc_pidinfo(getpid(),PROC_PIDLISTFDS,0,buf,n);
  if(used>0 && used<n){*count=used/sizeof(*buf);return buf;}
  free(buf);
 }
 return NULL;
}
*/
import "C"

import "unsafe"

func countNativeFDs() (map[uintptr]struct{}, [fdClassCount]int, bool) {
	var classes [fdClassCount]int
	var n C.int
	buf := C.sample_fds(&n)
	if buf == nil {
		return nil, classes, false
	}
	defer C.free(unsafe.Pointer(buf))
	ids := make(map[uintptr]struct{}, int(n))
	for _, fd := range unsafe.Slice(buf, int(n)) {
		ids[uintptr(fd.proc_fd)] = struct{}{}
	}
	return ids, classes, true
}
