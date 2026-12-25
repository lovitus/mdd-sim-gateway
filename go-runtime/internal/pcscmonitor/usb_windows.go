//go:build windows

package pcscmonitor

import (
	"errors"

	"golang.org/x/sys/windows"
)

func defaultProbeReaderUSB(pcsc pcscContext, readerName string) readerUSBMeta {
	attrs := queryDirectPCSCAttrs(pcsc, readerName)
	candidates := enumeratePresentWindowsSmartCardReaders()
	return matchWindowsPnPReader(readerName, attrs, candidates)
}

func enumeratePresentWindowsSmartCardReaders() []windowsPnPReaderCandidate {
	guid := smartCardReaderClassGUID
	set, err := windows.SetupDiGetClassDevsEx(&guid, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil
	}
	defer windows.SetupDiDestroyDeviceInfoList(set)

	var out []windowsPnPReaderCandidate
	for idx := 0; ; idx++ {
		info, err := windows.SetupDiEnumDeviceInfo(set, idx)
		if err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
				break
			}
			break
		}
		instanceID, err := windows.SetupDiGetDeviceInstanceId(set, info)
		if err != nil || instanceID == "" {
			continue
		}
		cand := windowsPnPReaderCandidate{InstanceID: instanceID}
		if v, err := windows.SetupDiGetDeviceRegistryProperty(set, info, windows.SPDRP_FRIENDLYNAME); err == nil {
			if s, ok := v.(string); ok {
				cand.FriendlyName = s
			}
		}
		if v, err := windows.SetupDiGetDeviceRegistryProperty(set, info, windows.SPDRP_DEVICEDESC); err == nil {
			if s, ok := v.(string); ok {
				cand.Description = s
			}
		}
		if v, err := windows.SetupDiGetDeviceRegistryProperty(set, info, windows.SPDRP_LOCATION_PATHS); err == nil {
			if list, ok := v.([]string); ok {
				cand.LocationPaths = list
			}
		}
		if v, err := windows.SetupDiGetDeviceRegistryProperty(set, info, windows.SPDRP_LOCATION_INFORMATION); err == nil {
			if s, ok := v.(string); ok {
				cand.LocationInfo = s
			}
		}
		out = append(out, cand)
	}
	return out
}
