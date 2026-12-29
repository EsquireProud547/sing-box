//go:build android && cgo

package naraboxroot

import "C"

import (
	"fmt"
	"os"
	"unsafe"
)

//export narabox_run_root
func narabox_run_root(argc C.int, argv **C.char) C.int {
	var args []string
	if argc > 1 && argv != nil {
		rawArgs := unsafe.Slice(argv, int(argc))
		args = make([]string, 0, len(rawArgs)-1)
		for _, raw := range rawArgs[1:] {
			if raw == nil {
				break
			}
			args = append(args, C.GoString(raw))
		}
	}
	if err := RunArgs(args); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
