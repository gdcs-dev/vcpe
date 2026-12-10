//go:build darwin

package macosnet

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

func (systemHost) ProcessStart(pid int) (time.Time, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, fmt.Errorf("process %d: %w", pid, err)
	}
	start := info.Proc.P_starttime
	return time.Unix(start.Sec, int64(start.Usec)*1000), nil
}
