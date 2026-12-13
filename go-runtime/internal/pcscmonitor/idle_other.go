//go:build !windows

package pcscmonitor

import "runtime"

func allowIdleNoReaders(error) bool {
	return false
}

func defaultHasUSBCCID() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	return hasPhysicalUSBCCID("/sys")
}
