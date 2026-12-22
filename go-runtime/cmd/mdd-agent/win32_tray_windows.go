//go:build gui && windows

package main

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	trayMessageWindowClass = "MDDAgentTrayMessageWindow"
	webviewUIWindowClass   = "MDDAgentWebView2Window"

	wmDestroy       = 0x0002
	wmMove          = 0x0003
	wmSize          = 0x0005
	wmActivate      = 0x0006
	wmClose         = 0x0010
	wmQuit          = 0x0012
	wmQueryEndSess  = 0x0011
	wmEndSession    = 0x0016
	wmGetMinMaxInfo = 0x0024
	wmSetIcon       = 0x0080
	wmCommand       = 0x0111
	wmTimer         = 0x0113
	wmMoving        = 0x0216
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmContextMenu   = 0x007B
	wmApp           = 0x8000

	wmMDDShowUI   = wmApp + 1
	wmMDDTray     = wmApp + 2
	wmMDDDispatch = wmApp + 3

	sizeMinimized = 1
	waInactive    = 0

	swHide    = 0
	swShow    = 5
	swRestore = 9

	iconSmall = 0
	iconBig   = 1

	wsOverlappedWindow = 0x00CF0000
	wsVisible          = 0x10000000
	cwUseDefault       = 0x80000000

	smCxScreen = 0
	smCyScreen = 1

	nimAdd        = 0x00000000
	nimModify     = 0x00000001
	nimDelete     = 0x00000002
	nifMessage    = 0x00000001
	nifIcon       = 0x00000002
	nifTip        = 0x00000004
	nifInfo       = 0x00000010
	niifInfo      = 0x00000001
	mfString      = 0x00000000
	mfGrayed      = 0x00000001
	mfSeparator   = 0x00000800
	tpmLeftAlign  = 0x0000
	tpmBottomAlign = 0x0020
	tpmRightButton = 0x0002
	pmRemove      = 0x0001

	trayMenuOpenUI     = 1001
	trayMenuReleaseUI  = 1002
	trayMenuSwitchFyne = 1003
	trayMenuQuit       = 1004

	idleCheckTimerID = 2001
	idleCheckMS      = 30000
)

var (
	modUser32  = syscall.NewLazyDLL("user32.dll")
	modShell32 = syscall.NewLazyDLL("shell32.dll")
	modGdi32   = syscall.NewLazyDLL("gdi32.dll")

	procRegisterClassExW          = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW           = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow             = modUser32.NewProc("DestroyWindow")
	procDefWindowProcW            = modUser32.NewProc("DefWindowProcW")
	procGetMessageW               = modUser32.NewProc("GetMessageW")
	procPeekMessageW              = modUser32.NewProc("PeekMessageW")
	procTranslateMessage          = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW          = modUser32.NewProc("DispatchMessageW")
	procPostMessageW              = modUser32.NewProc("PostMessageW")
	procPostQuitMessage           = modUser32.NewProc("PostQuitMessage")
	procSendMessageW              = modUser32.NewProc("SendMessageW")
	procShowWindow                = modUser32.NewProc("ShowWindow")
	procUpdateWindow              = modUser32.NewProc("UpdateWindow")
	procSetForegroundWindow       = modUser32.NewProc("SetForegroundWindow")
	procSetFocus                  = modUser32.NewProc("SetFocus")
	procIsIconic                  = modUser32.NewProc("IsIconic")
	procGetSystemMetrics          = modUser32.NewProc("GetSystemMetrics")
	procGetCursorPos              = modUser32.NewProc("GetCursorPos")
	procCreatePopupMenu           = modUser32.NewProc("CreatePopupMenu")
	procAppendMenuW               = modUser32.NewProc("AppendMenuW")
	procTrackPopupMenu            = modUser32.NewProc("TrackPopupMenu")
	procDestroyMenu               = modUser32.NewProc("DestroyMenu")
	procSetTimer                  = modUser32.NewProc("SetTimer")
	procKillTimer                 = modUser32.NewProc("KillTimer")
	procMessageBoxW               = modUser32.NewProc("MessageBoxW")
	procCreateIconIndirect        = modUser32.NewProc("CreateIconIndirect")
	procDestroyIcon               = modUser32.NewProc("DestroyIcon")
	procSetProcessDpiAwarenessCtx = modUser32.NewProc("SetProcessDpiAwarenessContext")

	procShellNotifyIconW = modShell32.NewProc("Shell_NotifyIconW")

	procCreateDIBSection = modGdi32.NewProc("CreateDIBSection")
	procCreateBitmap     = modGdi32.NewProc("CreateBitmap")
	procDeleteObject     = modGdi32.NewProc("DeleteObject")
)

type w32Point struct {
	X, Y int32
}

type w32Msg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      w32Point
}

type w32MinMaxInfo struct {
	PtReserved     w32Point
	PtMaxSize      w32Point
	PtMaxPosition  w32Point
	PtMinTrackSize w32Point
	PtMaxTrackSize w32Point
}

type w32WndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     windows.Handle
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type w32NotifyIconDataW struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type w32BitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type w32IconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

func copyUTF16Fixed(dst []uint16, s string) {
	u, err := syscall.UTF16FromString(s)
	if err != nil {
		return
	}
	n := len(u)
	if n > len(dst) {
		n = len(dst)
	}
	copy(dst[:n], u[:n])
	if len(dst) > 0 {
		dst[len(dst)-1] = 0
	}
}

func enablePerMonitorDPIAwareness() {
	if procSetProcessDpiAwarenessCtx.Find() != nil {
		return
	}
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
	neg4 := ^uintptr(3)
	_, _, _ = procSetProcessDpiAwarenessCtx.Call(neg4)
}

// buildMDDTrayIcon renders a crisp 32x32 ARGB HICON in pure Go matching
// assets/mdd-agent.svg (rounded navy #081A29 background with blue-to-teal "M").
func buildMDDTrayIcon() uintptr {
	const size = 32
	var hdr w32BitmapInfoHeader
	hdr.BiSize = uint32(unsafe.Sizeof(hdr))
	hdr.BiWidth = size
	hdr.BiHeight = -size // top-down DIB
	hdr.BiPlanes = 1
	hdr.BiBitCount = 32
	hdr.BiCompression = 0 // BI_RGB

	var bits unsafe.Pointer
	hColor, _, _ := procCreateDIBSection.Call(
		0,
		uintptr(unsafe.Pointer(&hdr)),
		0, // DIB_RGB_COLORS
		uintptr(unsafe.Pointer(&bits)),
		0,
		0,
	)
	if hColor == 0 || bits == nil {
		return 0
	}
	defer procDeleteObject.Call(hColor)

	pixels := unsafe.Slice((*uint32)(bits), size*size)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			// Rounded rect mask (radius 7)
			dx, dy := 0, 0
			if x < 7 {
				dx = 7 - x
			} else if x >= size-7 {
				dx = x - (size - 8)
			}
			if y < 7 {
				dy = 7 - y
			} else if y >= size-7 {
				dy = y - (size - 8)
			}
			if dx*dx+dy*dy > 52 {
				pixels[y*size+x] = 0x00000000
				continue
			}
			// Base navy #081A29
			var r, g, b uint32 = 0x08, 0x1A, 0x29
			// Stylized "M" glyph inside [6..25] x [8..23]
			inM := false
			if y >= 8 && y <= 23 {
				if (x >= 6 && x <= 9) || (x >= 22 && x <= 25) {
					inM = true
				} else if x > 9 && x <= 16 {
					diagY := 8 + (x-9)*11/7
					if y >= diagY && y <= diagY+4 {
						inM = true
					}
				} else if x > 16 && x < 22 {
					diagY := 8 + (22-x)*11/7
					if y >= diagY && y <= diagY+4 {
						inM = true
					}
				}
			}
			if inM {
				// Linear gradient from #168CFF (top-left) to #20D9AE (bottom-right)
				t := uint32((x + y) * 255 / (2 * size))
				r = (0x16*(255-t) + 0x20*t) / 255
				g = (0x8C*(255-t) + 0xD9*t) / 255
				b = (0xFF*(255-t) + 0xAE*t) / 255
			}
			pixels[y*size+x] = (0xFF << 24) | (r << 16) | (g << 8) | b
		}
	}

	hMask, _, _ := procCreateBitmap.Call(size, size, 1, 1, 0)
	if hMask == 0 {
		return 0
	}
	defer procDeleteObject.Call(hMask)

	ii := w32IconInfo{
		FIcon:    1,
		HbmMask:  hMask,
		HbmColor: hColor,
	}
	hIcon, _, _ := procCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	return hIcon
}

func addTrayIcon(hwnd, hIcon uintptr, tip string) {
	var nid w32NotifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = hwnd
	nid.UID = 1
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmMDDTray
	nid.HIcon = hIcon
	copyUTF16Fixed(nid.SzTip[:], tip)
	_, _, _ = procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
}

func updateTrayTooltip(hwnd uintptr, tip string) {
	var nid w32NotifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = hwnd
	nid.UID = 1
	nid.UFlags = nifTip
	copyUTF16Fixed(nid.SzTip[:], tip)
	_, _, _ = procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func showTrayBalloon(hwnd uintptr, title, body string) {
	var nid w32NotifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = hwnd
	nid.UID = 1
	nid.UFlags = nifInfo
	nid.DwInfoFlags = niifInfo
	copyUTF16Fixed(nid.SzInfoTitle[:], title)
	copyUTF16Fixed(nid.SzInfo[:], body)
	_, _, _ = procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func removeTrayIcon(hwnd uintptr) {
	var nid w32NotifyIconDataW
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = hwnd
	nid.UID = 1
	_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}
