//go:build android && cgo

package naraboxroot

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <pthread.h>

#define NARABOX_M_PURGE (-101)
#define NARABOX_M_PURGE_ALL (-104)

typedef int (*narabox_mallopt_fn)(int, int);
static pthread_once_t narabox_mallopt_once = PTHREAD_ONCE_INIT;
static narabox_mallopt_fn narabox_mallopt_ptr = NULL;

static void narabox_init_mallopt(void) {
	narabox_mallopt_ptr = (narabox_mallopt_fn)dlsym(RTLD_DEFAULT, "mallopt");
}

static int narabox_call_mallopt(int param) {
	pthread_once(&narabox_mallopt_once, narabox_init_mallopt);
	if (narabox_mallopt_ptr == NULL) {
		return -1;
	}
	return narabox_mallopt_ptr(param, 0);
}
*/
import "C"

import "sync/atomic"

var (
	malloptMissing      atomic.Bool
	purgeAllUnsupported atomic.Bool
	purgeUnsupported    atomic.Bool
)

// PurgeNativeMemory returns free Bionic native allocator pages to the OS via mallopt
// (M_PURGE_ALL on API 34+, M_PURGE on API 28+; safely no-ops on older Android versions
// and caches unsupported options after the first probe).
func PurgeNativeMemory(aggressive bool) {
	if malloptMissing.Load() {
		return
	}
	if aggressive && !purgeAllUnsupported.Load() {
		rc := C.narabox_call_mallopt(C.NARABOX_M_PURGE_ALL)
		if rc > 0 {
			return
		}
		if rc < 0 {
			malloptMissing.Store(true)
			return
		}
		purgeAllUnsupported.Store(true)
	}
	if purgeUnsupported.Load() {
		return
	}
	rc := C.narabox_call_mallopt(C.NARABOX_M_PURGE)
	if rc < 0 {
		malloptMissing.Store(true)
	} else if rc == 0 {
		purgeUnsupported.Store(true)
	}
}

func purgeNativeMemory(aggressive bool) {
	PurgeNativeMemory(aggressive)
}
