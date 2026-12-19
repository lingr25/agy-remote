//go:build windows

package client

import (
	"os/exec"
	"strconv"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

var (
	winKernel32         = syscall.NewLazyDLL("kernel32.dll")
	pMultiByteToWideChar = winKernel32.NewProc("MultiByteToWideChar")
)

func prepareCmdForTreeKill(cmd *exec.Cmd) {
	// Hide child console window when client runs as -H=windowsgui.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

func killCmdTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = kill.Run()
	_ = cmd.Process.Kill()
}

// decodeCmdOutput converts native Windows ANSI/OEM (e.g. CP936/GBK on Chinese Windows)
// bytes to UTF-8 when child process output is not already valid UTF-8.
func decodeCmdOutput(b []byte) string {
	if len(b) == 0 || utf8.Valid(b) {
		return string(b)
	}
	const cpACP = 0
	n, _, _ := pMultiByteToWideChar.Call(
		cpACP, 0,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)),
		0, 0,
	)
	if n == 0 {
		return string(b)
	}
	wbuf := make([]uint16, n)
	m, _, _ := pMultiByteToWideChar.Call(
		cpACP, 0,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)),
		uintptr(unsafe.Pointer(&wbuf[0])), n,
	)
	if m == 0 {
		return string(b)
	}
	return string(utf16.Decode(wbuf[:m]))
}
