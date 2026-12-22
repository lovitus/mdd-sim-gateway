//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

const (
	webviewWindowWidth  = 1240
	webviewWindowHeight = 820
	webviewMinWidth     = 920
	webviewMinHeight    = 640
	webviewDownloadURL  = "https://go.microsoft.com/fwlink/p/?LinkId=2124703"
)

// comRawIface accesses standard Windows COM vtable slots directly without
// uintptr->unsafe.Pointer casts.
type comRawIface struct {
	vtbl *[32]uintptr
}

const (
	comSlotIUnknownRelease             = 2
	comSlotControllerClose             = 24
	comSlotControllerGetCoreWebView2   = 25
)

// releaseWebView2COM shuts down WebView2 controller and balances every COM
// reference held by go-webview2's edge.Chromium (environment +1, controller +1,
// webview +2) so all msedgewebview2.exe child processes exit cleanly.
func releaseWebView2COM(ch *edge.Chromium) {
	if ch == nil {
		return
	}
	ctrl := ch.GetController()
	env := ch.Environment()

	var wv *comRawIface
	if ctrl != nil {
		rawCtrl := (*comRawIface)(unsafe.Pointer(ctrl))
		if rawCtrl != nil && rawCtrl.vtbl != nil {
			// Retrieve ICoreWebView2* (+1 ref) before Close so we can balance chromium's 2 refs.
			if proc := rawCtrl.vtbl[comSlotControllerGetCoreWebView2]; proc != 0 {
				_, _, _ = syscall.SyscallN(proc, uintptr(unsafe.Pointer(ctrl)), uintptr(unsafe.Pointer(&wv)))
			}
			// ICoreWebView2Controller::Close detaches from parent HWND and shuts down browser process.
			if proc := rawCtrl.vtbl[comSlotControllerClose]; proc != 0 {
				_, _, _ = syscall.SyscallN(proc, uintptr(unsafe.Pointer(ctrl)))
			}
			if wv != nil && wv.vtbl != nil {
				if rel := wv.vtbl[comSlotIUnknownRelease]; rel != 0 {
					// 1 ref from our GetCoreWebView2 + 2 refs from edge.Chromium (GetCoreWebView2 + AddRef).
					for i := 0; i < 3; i++ {
						rem, _, _ := syscall.SyscallN(rel, uintptr(unsafe.Pointer(wv)))
						if rem == 0 {
							break
						}
					}
				}
			}
			if rel := rawCtrl.vtbl[comSlotIUnknownRelease]; rel != 0 {
				_, _, _ = syscall.SyscallN(rel, uintptr(unsafe.Pointer(ctrl)))
			}
		}
	}
	if env != nil {
		rawEnv := (*comRawIface)(unsafe.Pointer(env))
		if rawEnv != nil && rawEnv.vtbl != nil {
			if rel := rawEnv.vtbl[comSlotIUnknownRelease]; rel != 0 {
				_, _, _ = syscall.SyscallN(rel, uintptr(unsafe.Pointer(env)))
			}
		}
	}
}

func releaseCOMObject(ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	raw := (*comRawIface)(ptr)
	if raw != nil && raw.vtbl != nil && raw.vtbl[comSlotIUnknownRelease] != 0 {
		_, _, _ = syscall.SyscallN(raw.vtbl[comSlotIUnknownRelease], uintptr(ptr))
	}
}

type win32WebView2Host struct {
	core      *desktopAppCore
	hInstance windows.Handle
	hIcon     uintptr

	trayHwnd uintptr
	uiHwnd   uintptr
	chromium *edge.Chromium
	bridge   *desktopBridgeServer

	minimizedAt          time.Time
	openingUI            bool
	pendingReleaseReason string
	fallbackFyne         bool
	quitting             bool

	dispatchMu    sync.Mutex
	dispatchQueue []func()
}

var (
	modOle32             = syscall.NewLazyDLL("ole32.dll")
	procOle32CoInitEx    = modOle32.NewProc("CoInitializeEx")
	trayWndProcPtr       = sync.OnceValue(func() uintptr { return windows.NewCallback(trayWndProc) })
	webviewUIWndProcPtr  = sync.OnceValue(func() uintptr { return windows.NewCallback(webviewUIWndProc) })
	activeWebView2HostMu sync.Mutex
	activeWebView2Host   *win32WebView2Host
)

func ensureWin32STA() {
	runtime.LockOSThread()
	const coinitApartmentThreaded = 0x2
	_, _, _ = procOle32CoInitEx.Call(0, coinitApartmentThreaded)
}

// countDescendantWebView2Processes counts live msedgewebview2.exe processes
// whose ancestor process chain includes rootPID.
func countDescendantWebView2Processes(rootPID uint32) int {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return 0
	}
	parentByPID := make(map[uint32]uint32)
	var webviewPIDs []uint32
	for {
		parentByPID[entry.ProcessID] = entry.ParentProcessID
		exe := windows.UTF16ToString(entry.ExeFile[:])
		if strings.EqualFold(exe, "msedgewebview2.exe") {
			webviewPIDs = append(webviewPIDs, entry.ProcessID)
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	count := 0
	for _, pid := range webviewPIDs {
		cur := pid
		for depth := 0; depth < 16; depth++ {
			ppid, ok := parentByPID[cur]
			if !ok || ppid == 0 || ppid == cur {
				break
			}
			if ppid == rootPID {
				count++
				break
			}
			cur = ppid
		}
	}
	return count
}

func getActiveWebView2Host() *win32WebView2Host {
	activeWebView2HostMu.Lock()
	defer activeWebView2HostMu.Unlock()
	return activeWebView2Host
}

func setActiveWebView2Host(h *win32WebView2Host) {
	activeWebView2HostMu.Lock()
	activeWebView2Host = h
	activeWebView2HostMu.Unlock()
}

// runWindowsWebView2Host runs the resident Win32 native tray host + on-demand
// WebView2 window directly on the main STA OS thread initialized by edge.init().
// Returns (fallbackFyne=true, nil) when the operator explicitly switches to the
// emergency Fyne UI or WebView2 Runtime is missing and Fyne fallback is chosen.
func runWindowsWebView2Host(settings config, configPath string, opts guiLaunchOptions) (bool, error) {
	// Pin to STA OS thread and ensure COM STA is initialized.
	ensureWin32STA()
	enablePerMonitorDPIAwareness()

	var hInstance windows.Handle
	if err := windows.GetModuleHandleEx(0, nil, &hInstance); err != nil {
		return false, fmt.Errorf("GetModuleHandleEx: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	core := newDesktopAppCore(ctx, settings, configPath)
	if ver, err := webviewloader.GetInstalledVersion(); err == nil && strings.TrimSpace(ver) != "" {
		core.SetRuntimeVersion(ver)
	}

	host := &win32WebView2Host{
		core:      core,
		hInstance: hInstance,
		hIcon:     buildMDDTrayIcon(),
	}
	setActiveWebView2Host(host)
	defer func() {
		setActiveWebView2Host(nil)
		if host.hIcon != 0 {
			_, _, _ = procDestroyIcon.Call(host.hIcon)
			host.hIcon = 0
		}
	}()

	core.mu.Lock()
	core.onNotifyBalloon = func(title, body string) {
		host.postToMain(func() {
			if host.trayHwnd != 0 {
				showTrayBalloon(host.trayHwnd, title, body)
			}
		})
	}
	core.onWakeUI = func(route string) {
		host.postToMain(func() {
			host.openUIOnMain(route)
		})
	}
	core.onReleaseUI = func(reason string) {
		host.postToMain(func() {
			host.releaseUIOnMain(reason)
		})
	}
	core.onRequestQuit = func() {
		host.postToMain(func() {
			host.quitOnMain(false)
		})
	}
	core.onSwitchFyne = func() {
		host.postToMain(func() {
			host.quitOnMain(true)
		})
	}
	core.mu.Unlock()

	if err := host.registerWindowClasses(); err != nil {
		core.Close()
		return false, err
	}
	if err := host.createTrayWindow(); err != nil {
		core.Close()
		return false, err
	}

	addTrayIcon(host.trayHwnd, host.hIcon, "MDD Agent · 托盘常驻 (界面内存已释放)")
	core.Start()

	if !opts.Minimized {
		host.openUIOnMain("overview")
	}

	var msg w32Msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	host.releaseUIOnMain("app_exit")
	if host.trayHwnd != 0 {
		removeTrayIcon(host.trayHwnd)
		_, _, _ = procDestroyWindow.Call(host.trayHwnd)
		host.trayHwnd = 0
	}
	core.Close()
	return host.fallbackFyne, nil
}

func (h *win32WebView2Host) registerWindowClasses() error {
	trayClass, _ := windows.UTF16PtrFromString(trayMessageWindowClass)
	trayWC := w32WndClassExW{
		CbSize:        uint32(unsafe.Sizeof(w32WndClassExW{})),
		LpfnWndProc:   trayWndProcPtr(),
		HInstance:     h.hInstance,
		HIcon:         h.hIcon,
		HIconSm:       h.hIcon,
		LpszClassName: trayClass,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&trayWC)))

	uiClass, _ := windows.UTF16PtrFromString(webviewUIWindowClass)
	uiWC := w32WndClassExW{
		CbSize:        uint32(unsafe.Sizeof(w32WndClassExW{})),
		LpfnWndProc:   webviewUIWndProcPtr(),
		HInstance:     h.hInstance,
		HIcon:         h.hIcon,
		HIconSm:       h.hIcon,
		LpszClassName: uiClass,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&uiWC)))
	return nil
}

func (h *win32WebView2Host) createTrayWindow() error {
	classPtr, _ := windows.UTF16PtrFromString(trayMessageWindowClass)
	titlePtr, _ := windows.UTF16PtrFromString("MDD Agent Tray")
	hwnd, _, err := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		0,
		0, 0, 0, 0,
		0, 0,
		uintptr(h.hInstance),
		0,
	)
	if hwnd == 0 {
		return fmt.Errorf("create tray message window failed: %w", err)
	}
	h.trayHwnd = hwnd
	return nil
}

func (h *win32WebView2Host) postToMain(fn func()) {
	if h == nil || fn == nil {
		return
	}
	h.dispatchMu.Lock()
	h.dispatchQueue = append(h.dispatchQueue, fn)
	hwnd := h.trayHwnd
	h.dispatchMu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmMDDDispatch, 0, 0)
	}
}

func (h *win32WebView2Host) drainMainQueue() {
	for {
		h.dispatchMu.Lock()
		if len(h.dispatchQueue) == 0 {
			h.dispatchMu.Unlock()
			return
		}
		batch := h.dispatchQueue
		h.dispatchQueue = nil
		h.dispatchMu.Unlock()
		for _, fn := range batch {
			fn()
		}
	}
}

func (h *win32WebView2Host) openUIOnMain(route string) {
	if h.quitting || h.openingUI {
		return
	}
	if strings.TrimSpace(route) == "" {
		route = h.core.LastActiveRoute()
	}
	route = sanitizeDesktopRoute(route)

	// Already open: restore & bring to front.
	if h.uiHwnd != 0 && h.chromium != nil {
		h.clearIdleTimerOnMain()
		_, _, _ = procShowWindow.Call(h.uiHwnd, swRestore)
		_, _, _ = procSetForegroundWindow.Call(h.uiHwnd)
		h.chromium.Focus()
		if h.bridge != nil && route != "" {
			h.chromium.Navigate(h.bridge.RouteURL(route))
		}
		return
	}

	h.openingUI = true
	h.pendingReleaseReason = ""
	defer func() {
		h.openingUI = false
		if pending := h.pendingReleaseReason; pending != "" {
			h.pendingReleaseReason = ""
			h.releaseUIOnMain(pending)
		}
	}()

	ver, verErr := webviewloader.GetInstalledVersion()
	if verErr != nil || strings.TrimSpace(ver) == "" {
		h.handleMissingWebView2Runtime(verErr)
		return
	}
	h.core.SetRuntimeVersion(ver)

	bridge, err := startDesktopBridgeServer(h.core, route)
	if err != nil {
		log.Printf("mdd-agent start desktop bridge failed: %v", err)
		return
	}

	classPtr, _ := windows.UTF16PtrFromString(webviewUIWindowClass)
	titlePtr, _ := windows.UTF16PtrFromString("MDD Agent")
	screenW, _, _ := procGetSystemMetrics.Call(smCxScreen)
	screenH, _, _ := procGetSystemMetrics.Call(smCyScreen)
	posX := uintptr(cwUseDefault)
	posY := uintptr(cwUseDefault)
	if int(screenW) > webviewWindowWidth && int(screenH) > webviewWindowHeight {
		posX = uintptr((int(screenW) - webviewWindowWidth) / 2)
		posY = uintptr((int(screenH) - webviewWindowHeight) / 2)
	}

	hwnd, _, createErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(classPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		wsOverlappedWindow|wsVisible,
		posX, posY,
		webviewWindowWidth, webviewWindowHeight,
		0, 0,
		uintptr(h.hInstance),
		0,
	)
	if hwnd == 0 {
		log.Printf("mdd-agent create webview2 window failed: %v", createErr)
		bridge.Close()
		return
	}
	if h.hIcon != 0 {
		_, _, _ = procSendMessageW.Call(hwnd, wmSetIcon, iconBig, h.hIcon)
		_, _, _ = procSendMessageW.Call(hwnd, wmSetIcon, iconSmall, h.hIcon)
	}
	_, _, _ = procShowWindow.Call(hwnd, swShow)
	_, _, _ = procUpdateWindow.Call(hwnd)
	_, _, _ = procSetFocus.Call(hwnd)

	dataRoot := os.Getenv("LOCALAPPDATA")
	if strings.TrimSpace(dataRoot) == "" {
		if cfgDir, err := os.UserCacheDir(); err == nil {
			dataRoot = cfgDir
		}
	}
	userDataDir := filepath.Join(dataRoot, "MDD", "WebView2Data")
	_ = os.MkdirAll(userDataDir, 0o700)

	ch := edge.NewChromium()
	ch.DataPath = userDataDir
	ch.SetPermission(edge.CoreWebView2PermissionKindClipboardRead, edge.CoreWebView2PermissionStateAllow)
	if !ch.Embed(hwnd) {
		log.Printf("mdd-agent WebView2 Embed failed")
		_, _, _ = procDestroyWindow.Call(hwnd)
		bridge.Close()
		return
	}
	if settings, err := ch.GetSettings(); err == nil && settings != nil {
		_ = settings.PutAreDevToolsEnabled(false)
		_ = settings.PutAreDefaultContextMenusEnabled(true)
		_ = settings.PutIsStatusBarEnabled(false)
		_ = settings.PutIsBuiltInErrorPageEnabled(true)
		releaseCOMObject(unsafe.Pointer(settings))
	}

	h.uiHwnd = hwnd
	h.chromium = ch
	h.bridge = bridge
	h.clearIdleTimerOnMain()

	ch.Resize()
	ch.Navigate(bridge.LaunchURL(route))
	h.core.RecordWebView2Opened(route)
	if h.trayHwnd != 0 {
		updateTrayTooltip(h.trayHwnd, "MDD Agent · 界面已打开")
	}
}

func (h *win32WebView2Host) releaseUIOnMain(reason string) {
	if h.openingUI {
		h.pendingReleaseReason = reason
		return
	}
	if h.uiHwnd == 0 && h.chromium == nil && h.bridge == nil {
		return
	}
	h.clearIdleTimerOnMain()

	if h.bridge != nil {
		h.bridge.Close()
		h.bridge = nil
	}
	if h.chromium != nil {
		releaseWebView2COM(h.chromium)
		h.chromium = nil
	}
	if h.uiHwnd != 0 {
		hwnd := h.uiHwnd
		h.uiHwnd = 0
		_, _, _ = procDestroyWindow.Call(hwnd)
	}
	// Pump pending Win32/COM messages briefly so WebView2 finalizes shutdown.
	var msg w32Msg
	for i := 0; i < 64; i++ {
		has, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, pmRemove)
		if has == 0 {
			break
		}
		if msg.Message == wmQuit {
			_, _, _ = procPostQuitMessage.Call(msg.WParam)
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	h.core.RecordWebView2Released(reason)
	if h.trayHwnd != 0 {
		updateTrayTooltip(h.trayHwnd, "MDD Agent · 托盘常驻 (界面内存已释放)")
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		runtime.GC()
		debug.FreeOSMemory()
	}()
}

func (h *win32WebView2Host) armIdleTimerOnMain() {
	if h.trayHwnd == 0 || h.uiHwnd == 0 {
		return
	}
	if h.core.AutoReleaseIdleDuration() <= 0 {
		return
	}
	h.minimizedAt = time.Now()
	_, _, _ = procSetTimer.Call(h.trayHwnd, idleCheckTimerID, idleCheckMS, 0)
}

func (h *win32WebView2Host) clearIdleTimerOnMain() {
	h.minimizedAt = time.Time{}
	if h.trayHwnd != 0 {
		_, _, _ = procKillTimer.Call(h.trayHwnd, idleCheckTimerID)
	}
}

func (h *win32WebView2Host) checkIdleReleaseOnMain() {
	if h.uiHwnd == 0 || h.minimizedAt.IsZero() {
		h.clearIdleTimerOnMain()
		return
	}
	idleLimit := h.core.AutoReleaseIdleDuration()
	if idleLimit <= 0 {
		h.clearIdleTimerOnMain()
		return
	}
	iconic, _, _ := procIsIconic.Call(h.uiHwnd)
	if iconic == 0 {
		h.clearIdleTimerOnMain()
		return
	}
	if time.Since(h.minimizedAt) < idleLimit {
		return
	}
	if h.core.IsUIBusy() {
		return
	}
	h.releaseUIOnMain("idle_minimized")
}

func (h *win32WebView2Host) showTrayMenuOnMain() {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)

	appendItem := func(flags uintptr, id uintptr, label string) {
		var textPtr uintptr
		if label != "" {
			u, _ := windows.UTF16PtrFromString(label)
			textPtr = uintptr(unsafe.Pointer(u))
		}
		_, _, _ = procAppendMenuW.Call(menu, flags, id, textPtr)
	}

	appendItem(mfString, trayMenuOpenUI, "打开 MDD Agent")
	relFlags := uintptr(mfString)
	if h.uiHwnd == 0 {
		relFlags |= mfGrayed
	}
	appendItem(relFlags, trayMenuReleaseUI, "立即释放界面内存（退回托盘）")
	appendItem(mfString, trayMenuSwitchFyne, "切换应急原生界面 (Fyne)")
	appendItem(mfSeparator, 0, "")
	appendItem(mfString, trayMenuQuit, "退出桌面端（后台服务继续运行）")

	var pt w32Point
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(h.trayHwnd)
	_, _, _ = procTrackPopupMenu.Call(
		menu,
		tpmLeftAlign|tpmBottomAlign|tpmRightButton,
		uintptr(pt.X),
		uintptr(pt.Y),
		0,
		h.trayHwnd,
		0,
	)
}

func (h *win32WebView2Host) quitOnMain(switchToFyne bool) {
	if h.quitting {
		return
	}
	h.quitting = true
	h.fallbackFyne = switchToFyne
	h.releaseUIOnMain("app_exit")
	_, _, _ = procPostQuitMessage.Call(0)
}

func (h *win32WebView2Host) handleMissingWebView2Runtime(verErr error) {
	detail := "当前系统未检测到 Microsoft Edge WebView2 Runtime。\n\n" +
		"点击“是(Y)”：立即切换至应急原生界面 (Fyne)；\n" +
		"点击“否(N)”：打开微软官方 WebView2 Runtime 下载页；\n" +
		"点击“取消”：保持后台托盘常驻。"
	if verErr != nil {
		detail += "\n\n检测详情：" + verErr.Error()
	}
	textPtr, _ := windows.UTF16PtrFromString(detail)
	titlePtr, _ := windows.UTF16PtrFromString("MDD Agent · 缺少 WebView2 Runtime")
	const (
		mbYesNoCancel = 0x00000003
		mbIconWarning = 0x00000030
		idYes         = 6
		idNo          = 7
	)
	res, _, _ := procMessageBoxW.Call(h.trayHwnd, uintptr(unsafe.Pointer(textPtr)), uintptr(unsafe.Pointer(titlePtr)), mbYesNoCancel|mbIconWarning)
	switch res {
	case idYes:
		h.quitOnMain(true)
	case idNo:
		_ = openExternalURLWindows(webviewDownloadURL)
	}
}

func trayWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	host := getActiveWebView2Host()
	if host != nil && hwnd == host.trayHwnd {
		switch msg {
		case wmMDDDispatch:
			host.drainMainQueue()
			return 0
		case wmMDDShowUI:
			host.openUIOnMain("")
			return 0
		case wmMDDTray:
			switch lp & 0xFFFF {
			case wmLButtonUp, wmLButtonDblClk:
				host.openUIOnMain("")
			case wmRButtonUp, wmContextMenu:
				host.showTrayMenuOnMain()
			}
			return 0
		case wmCommand:
			switch wp & 0xFFFF {
			case trayMenuOpenUI:
				host.openUIOnMain("")
			case trayMenuReleaseUI:
				host.releaseUIOnMain("tray_menu")
			case trayMenuSwitchFyne:
				host.quitOnMain(true)
			case trayMenuQuit:
				host.quitOnMain(false)
			}
			return 0
		case wmTimer:
			if wp == idleCheckTimerID {
				host.checkIdleReleaseOnMain()
			}
			return 0
		case wmQueryEndSess:
			return 1
		case wmEndSession:
			if wp != 0 {
				host.quitOnMain(false)
			}
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
	return ret
}

func webviewUIWndProc(hwnd, msg, wp, lp uintptr) uintptr {
	host := getActiveWebView2Host()
	if host != nil && hwnd == host.uiHwnd {
		switch msg {
		case wmMove, wmMoving:
			if host.chromium != nil {
				_ = host.chromium.NotifyParentWindowPositionChanged()
			}
			return 0
		case wmSize:
			if wp == sizeMinimized {
				host.armIdleTimerOnMain()
			} else {
				host.clearIdleTimerOnMain()
				if host.chromium != nil {
					host.chromium.Resize()
				}
			}
			return 0
		case wmActivate:
			if wp != waInactive {
				host.clearIdleTimerOnMain()
				if host.chromium != nil {
					host.chromium.Focus()
				}
			}
			return 0
		case wmGetMinMaxInfo:
			mmi := (*w32MinMaxInfo)(*(*unsafe.Pointer)(unsafe.Pointer(&lp)))
			mmi.PtMinTrackSize.X = webviewMinWidth
			mmi.PtMinTrackSize.Y = webviewMinHeight
			return 0
		case wmClose:
			// Close button releases WebView2 & returns to tray (zero msedgewebview2.exe!).
			host.releaseUIOnMain("window_close")
			return 0
		case wmDestroy:
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wp, lp)
	return ret
}
