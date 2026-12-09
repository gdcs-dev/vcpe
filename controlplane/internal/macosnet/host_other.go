//go:build !darwin

package macosnet

import (
	"fmt"
	"time"
)

func (systemHost) ProcessStart(pid int) (time.Time, error) {
	return time.Time{}, fmt.Errorf("process start times are read on macOS only")
}
