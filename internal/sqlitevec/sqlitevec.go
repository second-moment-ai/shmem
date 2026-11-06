// Package sqlitevec compiles sqlite-vec (vendored from
// github.com/asg017/sqlite-vec v0.1.6, MIT/Apache-2.0) into the binary and
// registers it with every SQLite connection opened afterwards, which gives
// stores the vec0 virtual table for nearest-neighbour search.
//
// sqlite3.h is mattn/go-sqlite3's own copy of the header, so the extension
// compiles against the SQLite that the driver links; a test checks the two
// still agree. sqlite-vec.c carries two local patches, marked "shmem patch",
// so it compiles under musl and under GCC on arm64.
package sqlitevec

/*
#cgo CFLAGS: -DSQLITE_CORE -DSQLITE_VEC_STATIC -O2
#cgo arm64 CFLAGS: -DSQLITE_VEC_ENABLE_NEON
#cgo linux LDFLAGS: -lm
#include "sqlite3.h"
#include "sqlite-vec.h"

static int shmem_register_vec(void) {
	return sqlite3_auto_extension((void (*)(void))sqlite3_vec_init);
}
static const char *shmem_header_version(void) { return SQLITE_VERSION; }
*/
import "C"

import "fmt"

func init() {
	if rc := C.shmem_register_vec(); rc != 0 {
		panic(fmt.Sprintf("sqlitevec: registering sqlite-vec failed (rc=%d)", int(rc)))
	}
}

// HeaderVersion is the SQLite version of the header sqlite-vec was compiled
// against.
func HeaderVersion() string { return C.GoString(C.shmem_header_version()) }
