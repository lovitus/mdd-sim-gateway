//go:build !windows

package windowspnp

import "errors"

func ReaderUSBParent(string) (string, bool, error) {
	return "", false, errors.New("Windows PnP reader lineage is unavailable on this platform")
}

func DeviceUSBParent(string) (string, error) {
	return "", errors.New("Windows PnP device lineage is unavailable on this platform")
}
