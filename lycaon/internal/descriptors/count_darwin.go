//go:build darwin && cgo

package descriptors

/*
#include <libproc.h>
#include <stdlib.h>
#include <unistd.h>
// A size-only query reserves slack; the second call returns actual records.
static int count_process_fds(void) {
 for (int attempt = 0; attempt < 3; attempt++) {
  int bytes = proc_pidinfo(getpid(), PROC_PIDLISTFDS, 0, NULL, 0);
  if (bytes <= 0) return -1;
  bytes += 64 * sizeof(struct proc_fdinfo);
  void *buf = malloc(bytes);
  if (!buf) return -1;
  int used = proc_pidinfo(getpid(), PROC_PIDLISTFDS, 0, buf, bytes);
  free(buf);
  if (used > 0 && used < bytes) return used / sizeof(struct proc_fdinfo);
 }
 return -1;
}
*/
import "C"

func countNativeFDs() (int, bool) { n := int(C.count_process_fds()); return n, n >= 0 }
