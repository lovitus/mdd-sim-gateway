//go:build windows

package windowspnp

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procCMLocateDevNode = cfgmgr32.NewProc("CM_Locate_DevNodeW")

// ReaderUSBParent resolves the physical USB parent instance ID for a PC/SC
// smart-card reader by enumerating present SmartCardReader PnP device nodes
// and walking CM_Get_Parent up to the USB device node.
//
// For composite USB devices (e.g. a cellular modem with an embedded CCID
// interface under USB\VID_xxxx&PID_xxxx&MI_xx\...), it walks past the MI_xx
// interface node to the shared physical composite parent USB\VID_xxxx&PID_xxxx\<serial>
// and reports composite=true. For standalone single-interface CCID readers it
// returns the unique USB device instance ID and composite=false.
func ReaderUSBParent(readerName string) (parentKey string, composite bool, err error) {
	want := strings.ToLower(strings.TrimSpace(readerName))
	if want == "" {
		return "", false, errors.New("empty reader name")
	}
	guids, err := windows.SetupDiClassGuidsFromNameEx("SmartCardReader", "")
	if err != nil {
		return "", false, fmt.Errorf("enumerate SmartCardReader class: %w", err)
	}
	type match struct {
		parent    string
		composite bool
		exact     bool
	}
	var matches []match
	for _, guid := range guids {
		set, devErr := windows.SetupDiGetClassDevsEx(&guid, "", 0, windows.DIGCF_PRESENT, 0, "")
		if devErr != nil {
			return "", false, fmt.Errorf("SetupDiGetClassDevsEx(SmartCardReader): %w", devErr)
		}
		for index := 0; ; index++ {
			data, enumErr := windows.SetupDiEnumDeviceInfo(set, index)
			if errors.Is(enumErr, windows.ERROR_NO_MORE_ITEMS) {
				break
			}
			if enumErr != nil {
				_ = windows.SetupDiDestroyDeviceInfoList(set)
				return "", false, enumErr
			}
			friendly := ""
			if val, pErr := windows.SetupDiGetDeviceRegistryProperty(set, data, windows.SPDRP_FRIENDLYNAME); pErr == nil {
				friendly, _ = val.(string)
			}
			desc := ""
			if val, pErr := windows.SetupDiGetDeviceRegistryProperty(set, data, windows.SPDRP_DEVICEDESC); pErr == nil {
				desc, _ = val.(string)
			}
			if !readerLabelMatches(want, friendly, desc) {
				continue
			}
			instID, instErr := windows.SetupDiGetDeviceInstanceId(set, data)
			if instErr != nil {
				continue
			}
			pKey, isComp, walkErr := resolveUSBParentFromDevInst(data.DevInst, instID)
			if walkErr != nil {
				_ = windows.SetupDiDestroyDeviceInfoList(set)
				return "", false, walkErr
			}
			exact := strings.EqualFold(strings.TrimSpace(friendly), strings.TrimSpace(readerName)) ||
				strings.EqualFold(strings.TrimSpace(desc), strings.TrimSpace(readerName))
			matches = append(matches, match{parent: pKey, composite: isComp, exact: exact})
		}
		_ = windows.SetupDiDestroyDeviceInfoList(set)
	}
	if len(matches) == 0 {
		return "", false, fmt.Errorf("USB PnP lineage not found for reader %q", readerName)
	}
	if len(matches) == 1 {
		return matches[0].parent, matches[0].composite, nil
	}
	var exactMatches []match
	for _, m := range matches {
		if m.exact {
			exactMatches = append(exactMatches, m)
		}
	}
	if len(exactMatches) == 1 {
		return exactMatches[0].parent, exactMatches[0].composite, nil
	}
	// If all matches resolve to the same USB parent, return it unambiguously.
	first := matches[0]
	for _, m := range matches[1:] {
		if m.parent != first.parent {
			return "", false, fmt.Errorf("ambiguous USB PnP lineage for reader %q (%d distinct parents)", readerName, len(matches))
		}
	}
	return first.parent, first.composite, nil
}

// DeviceUSBParent resolves the canonical physical USB parent instance ID for a
// Windows PnP device instance ID OR a Windows MBN interface GUID attachment ID
// (by resolving Win32_NetworkAdapter.PNPDeviceID when CM_Locate_DevNodeW does
// not match directly).
func DeviceUSBParent(instanceOrPhysicalID string) (string, error) {
	id := strings.ToUpper(strings.TrimSpace(instanceOrPhysicalID))
	if id == "" {
		return "", errors.New("empty device instance ID")
	}
	if strings.HasPrefix(id, "USB\\") && !strings.Contains(id, "&MI_") {
		return id, nil
	}
	if devInst, ok := locateDevNode(id); ok {
		parentKey, _, err := resolveUSBParentFromDevInst(devInst, id)
		return parentKey, err
	}
	// Windows MBN modems report AttachmentID as a network adapter interface GUID
	// (e.g. "{GUID}" or "mbn:{GUID}"); resolve its PnP instance ID first.
	mbnID := strings.TrimPrefix(id, "MBN:")
	if guid := normalizeGUID(mbnID); len(guid) == 36 && strings.Count(guid, "-") == 4 {
		pnpID, err := resolveMBNAdapterPnPID(mbnID)
		if err != nil {
			return "", fmt.Errorf("resolve MBN attachment %q to PnP device: %w", id, err)
		}
		if strings.HasPrefix(pnpID, "USB\\") && !strings.Contains(pnpID, "&MI_") {
			return pnpID, nil
		}
		if devInst, ok := locateDevNode(pnpID); ok {
			parentKey, _, err := resolveUSBParentFromDevInst(devInst, pnpID)
			return parentKey, err
		}
		return "", fmt.Errorf("CM_Locate_DevNodeW(%q from MBN %q) failed", pnpID, id)
	}
	return "", fmt.Errorf("CM_Locate_DevNodeW(%q) failed", id)
}

func locateDevNode(pnpID string) (windows.DEVINST, bool) {
	ptr, err := windows.UTF16PtrFromString(pnpID)
	if err != nil {
		return 0, false
	}
	var devInst windows.DEVINST
	status, _, _ := procCMLocateDevNode.Call(uintptr(unsafe.Pointer(&devInst)), uintptr(unsafe.Pointer(ptr)), 0)
	if status != 0 {
		return 0, false
	}
	return devInst, true
}

func resolveMBNAdapterPnPID(attachmentID string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	payload, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"Get-CimInstance Win32_NetworkAdapter | Select-Object GUID,PNPDeviceID | ConvertTo-Json -Compress").Output()
	if err != nil {
		return "", err
	}
	return parseRestartTarget(payload, attachmentID)
}

func readerLabelMatches(wantLower, friendly, desc string) bool {
	check := func(candidate string) bool {
		c := strings.ToLower(strings.TrimSpace(candidate))
		if c == "" {
			return false
		}
		if c == wantLower || strings.HasPrefix(wantLower, c+" ") || strings.HasPrefix(c, wantLower+" ") {
			return true
		}
		// PC/SC appends numeric slot index (" 0", " 00 00"); strip trailing digits/spaces from want.
		trimmed := strings.TrimRight(wantLower, "0123456789 ")
		return trimmed != "" && (c == trimmed || strings.HasPrefix(c, trimmed) || strings.HasPrefix(trimmed, c))
	}
	return check(friendly) || check(desc)
}

func resolveUSBParentFromDevInst(devInst windows.DEVINST, instanceID string) (string, bool, error) {
	upper := strings.ToUpper(strings.TrimSpace(instanceID))
	// Composite interface node: USB\VID_xxxx&PID_xxxx&MI_xx\... -> parent is the composite USB device!
	if strings.HasPrefix(upper, "USB\\") && strings.Contains(upper, "&MI_") {
		parent, err := parentInstanceID(devInst)
		if err != nil {
			return "", true, err
		}
		pUpper := strings.ToUpper(strings.TrimSpace(parent))
		if strings.HasPrefix(pUpper, "USB\\") {
			return pUpper, true, nil
		}
		return upper, true, nil
	}
	// Walk up at most 3 levels if the SmartCardReader node sits below a USB interface node.
	curInst := devInst
	curID := upper
	for depth := 0; depth < 3; depth++ {
		if strings.HasPrefix(curID, "USB\\") {
			if strings.Contains(curID, "&MI_") {
				parent, err := parentInstanceID(curInst)
				if err != nil {
					return "", true, err
				}
				return strings.ToUpper(strings.TrimSpace(parent)), true, nil
			}
			return curID, false, nil
		}
		var parentInst windows.DEVINST
		status, _, _ := procCMGetParent.Call(uintptr(unsafe.Pointer(&parentInst)), uintptr(curInst), 0)
		if status != 0 {
			break
		}
		pID, err := parentInstanceID(curInst)
		if err != nil {
			break
		}
		curInst = parentInst
		curID = strings.ToUpper(strings.TrimSpace(pID))
	}
	if strings.HasPrefix(curID, "USB\\") {
		return curID, false, nil
	}
	return "", false, fmt.Errorf("device %q has no USB parent lineage (top=%q)", instanceID, curID)
}
