//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	wmDestroy       = 0x0002
	wmNull          = 0x0000
	wmApp           = 0x8000
	wmTray          = wmApp + 1
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205

	nimAdd     = 0x00000000
	nimDelete  = 0x00000002
	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString      = 0x00000000
	mfSeparator   = 0x00000800
	tpmLeftAlign  = 0x0000
	tpmBottomAlgn = 0x0020
	tpmNonotify   = 0x0080
	tpmReturnCmd  = 0x0100

	idiApplication = 32512
	idOpen         = 1001
	idQuit         = 1002
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	pGetModuleHandleW        = kernel32.NewProc("GetModuleHandleW")
	pCreateMutexW            = kernel32.NewProc("CreateMutexW")
	pCloseHandle             = kernel32.NewProc("CloseHandle")
	pRegisterClassExW        = user32.NewProc("RegisterClassExW")
	pCreateWindowExW         = user32.NewProc("CreateWindowExW")
	pDestroyWindow           = user32.NewProc("DestroyWindow")
	pDefWindowProcW          = user32.NewProc("DefWindowProcW")
	pGetMessageW             = user32.NewProc("GetMessageW")
	pTranslateMessage        = user32.NewProc("TranslateMessage")
	pDispatchMessageW        = user32.NewProc("DispatchMessageW")
	pPostQuitMessage         = user32.NewProc("PostQuitMessage")
	pPostMessageW            = user32.NewProc("PostMessageW")
	pSetForegroundWindow     = user32.NewProc("SetForegroundWindow")
	pGetCursorPos            = user32.NewProc("GetCursorPos")
	pCreatePopupMenu         = user32.NewProc("CreatePopupMenu")
	pAppendMenuW             = user32.NewProc("AppendMenuW")
	pTrackPopupMenu          = user32.NewProc("TrackPopupMenu")
	pDestroyMenu             = user32.NewProc("DestroyMenu")
	pLoadIconW               = user32.NewProc("LoadIconW")
	pCreateIconFromResEx     = user32.NewProc("CreateIconFromResourceEx")
	pDestroyIcon             = user32.NewProc("DestroyIcon")
	pShellNotifyIconW        = shell32.NewProc("Shell_NotifyIconW")
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type notifyIconDataW struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
}

type point struct{ x, y int32 }

type winMsg struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       point
	lPrivate uint32
}

var trayOpenFn func()

func configurePlatformLog(dataDir string) func() {
	if dataDir == "" {
		return func() {}
	}
	f, err := os.OpenFile(filepath.Join(dataDir, "agy-remote.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return func() {}
	}
	log.SetOutput(f)
	return func() { _ = f.Close() }
}

func acquirePlatformInstanceLock(dataDir string) (func(), bool) {
	const errAlreadyExists = 183
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(dataDir))))
	name, err := syscall.UTF16PtrFromString("Local\\AgyRemote_" + hex.EncodeToString(sum[:8]))
	if err != nil {
		return func() {}, false
	}
	h, _, lastErr := pCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return func() {}, false
	}
	if errno, ok := lastErr.(syscall.Errno); ok && errno == errAlreadyExists {
		pCloseHandle.Call(h)
		return func() {}, true
	}
	return func() { pCloseHandle.Call(h) }, false
}

func makeSparkleIcon() uintptr {
	const sz = 32
	img := image.NewNRGBA(image.Rect(0, 0, sz, sz))
	cx, cy := float64(sz-1)/2.0, float64(sz-1)/2.0
	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			dx := (float64(x) - cx) / 14.5
			dy := (float64(y) - cy) / 14.5
			// Soft 4-point astroid sparkle
			d := math.Pow(math.Abs(dx), 0.62) + math.Pow(math.Abs(dy), 0.62)
			if d <= 1.0 {
				a := uint8(255)
				if d > 0.88 {
					a = uint8(255 * (1.0 - (d-0.88)/0.12))
				}
				img.SetNRGBA(x, y, color.NRGBA{R: 0x5b, G: 0x90, B: 0xff, A: a})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return 0
	}
	b := buf.Bytes()
	h, _, _ := pCreateIconFromResEx.Call(
		uintptr(unsafe.Pointer(&b[0])),
		uintptr(len(b)),
		1,          // fIcon = TRUE
		0x00030000, // dwVer
		sz, sz, 0,
	)
	return h
}

func trayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == wmTray {
		switch uint32(lParam) {
		case wmLButtonUp, wmLButtonDblClk:
			if trayOpenFn != nil {
				go trayOpenFn()
			}
			return 0
		case wmRButtonUp:
			showTrayMenu(hwnd)
			return 0
		}
	}
	if msg == wmDestroy {
		pPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := pDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func showTrayMenu(hwnd uintptr) {
	menu, _, _ := pCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer pDestroyMenu.Call(menu)
	openTxt, _ := syscall.UTF16PtrFromString("Open agy-remote")
	quitTxt, _ := syscall.UTF16PtrFromString("Quit")
	pAppendMenuW.Call(menu, mfString, idOpen, uintptr(unsafe.Pointer(openTxt)))
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	pAppendMenuW.Call(menu, mfString, idQuit, uintptr(unsafe.Pointer(quitTxt)))

	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWindow.Call(hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(
		menu,
		tpmLeftAlign|tpmBottomAlgn|tpmNonotify|tpmReturnCmd,
		uintptr(pt.x), uintptr(pt.y), 0, hwnd, 0,
	)
	pPostMessageW.Call(hwnd, wmNull, 0, 0)
	switch cmd {
	case idOpen:
		if trayOpenFn != nil {
			go trayOpenFn()
		}
	case idQuit:
		pDestroyWindow.Call(hwnd)
	}
}

func runPlatformLoop(launchURL string, onOpen func(), onQuit func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer onQuit()

	trayOpenFn = onOpen
	hInst, _, _ := pGetModuleHandleW.Call(0)
	clsName, _ := syscall.UTF16PtrFromString("AgyRemoteTrayClass")
	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   syscall.NewCallback(trayWndProc),
		hInstance:     hInst,
		lpszClassName: clsName,
	}
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := pCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(clsName)), uintptr(unsafe.Pointer(clsName)),
		0, 0, 0, 0, 0, 0, 0, hInst, 0,
	)
	if hwnd == 0 {
		log.Printf("tray window creation failed; staying alive headless")
		select {}
	}

	hIcon := makeSparkleIcon()
	customIcon := hIcon != 0
	if !customIcon {
		hIcon, _, _ = pLoadIconW.Call(0, idiApplication)
	} else {
		defer pDestroyIcon.Call(hIcon)
	}

	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTray
	nid.hIcon = hIcon
	tip, _ := syscall.UTF16FromString("agy-remote (click to open)")
	copy(nid.szTip[:], tip)

	pShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	defer pShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))

	safeURL := launchURL
	if i := strings.IndexByte(safeURL, '?'); i >= 0 {
		safeURL = safeURL[:i]
	}
	log.Printf("tray ready; server = %s", safeURL)
	var m winMsg
	for {
		ret, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}
