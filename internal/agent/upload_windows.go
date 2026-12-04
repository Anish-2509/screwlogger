//go:build windows

package agent

import (
	"context"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

// Win32 bits used by the upload-dialog probe that win32_windows.go does not
// already expose.
var (
	procGetClassNameW   = user32.NewProc("GetClassNameW")
	procGetWindow       = user32.NewProc("GetWindow")
	procGetDlgItem      = user32.NewProc("GetDlgItem")
	procEnumChildWindow = user32.NewProc("EnumChildWindows")
	procSendMessageW    = user32.NewProc("SendMessageW")
)

const (
	gwOwner      = 4      // GetWindow(..., GW_OWNER)
	dialogClass  = "#32770"
	fileNameCmb  = 0x047C // cmb13: the classic Open dialog's file-name combo box
	wmGetText    = 0x000D
	wmGetTextLen = 0x000E
)

// UploadProbe observes the current foreground file-open dialog. The real
// implementation reads Win32 windows; tests inject a fake.
type UploadProbe interface {
	Probe() dialogState
}

// win32UploadProbe reads the foreground window and, when it is a file-open
// dialog owned by a browser on a known sharing site, reports the owning site and
// the file currently selected in the dialog.
type win32UploadProbe struct{}

// NewUploadProbe returns the production Win32 upload-dialog probe.
func NewUploadProbe() UploadProbe { return win32UploadProbe{} }

func (win32UploadProbe) Probe() dialogState {
	hwnd, _, _ := procGetForegroundWindow.Call()
	if hwnd == 0 || className(hwnd) != dialogClass {
		return dialogState{}
	}
	owner, _, _ := procGetWindow.Call(hwnd, uintptr(gwOwner))
	if owner == 0 {
		return dialogState{} // a dialog with no owner window is not a browser picker
	}
	site := matchShareSite(windowExe(owner), windowText(owner))
	return dialogState{open: true, site: site, file: dialogFileName(hwnd)}
}

// uploadWatcher adapts the probe + tracker to the ShareWatcher interface so the
// agent can run browser-upload capture in-process (console mode). In service
// mode the equivalent loop lives in the in-session watcher, which streams the
// events to the service over the pipe.
type uploadWatcher struct {
	now   func() time.Time
	probe UploadProbe
}

// NewUploadWatcher returns the in-process browser-upload share watcher.
func NewUploadWatcher(now func() time.Time) ShareWatcher {
	if now == nil {
		now = time.Now
	}
	return &uploadWatcher{now: now, probe: NewUploadProbe()}
}

func (w *uploadWatcher) Run(ctx context.Context, emit func(protocol.ShareEvent)) {
	var tr uploadTracker
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if ev := tr.step(w.probe.Probe()); ev != nil {
				ev.TS = w.now().Unix()
				emit(*ev)
			}
		}
	}
}

// className returns the window-class name of hwnd.
func className(hwnd uintptr) string {
	var buf [64]uint16
	n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

// windowText returns hwnd's title/caption text.
func windowText(hwnd uintptr) string {
	n, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, int(n)+1)
	r, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:r])
}

// windowExe returns the base executable name of the process that owns hwnd, or
// "" when it cannot be resolved.
func windowExe(hwnd uintptr) string {
	var pid uint32
	procGetWindowThreadProcessI.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	var buf [syscall.MAX_PATH]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return ""
	}
	return baseName(windows.UTF16ToString(buf[:size]))
}

// dialogFileName reads the file currently entered in a file-open dialog. It
// tries the classic file-name combo (cmb13) first, then falls back to scanning
// the dialog's Edit controls for the first non-empty value — covering both the
// legacy GetOpenFileName dialog and the Vista+ common item dialog as far as
// out-of-process Win32 reads allow.
func dialogFileName(dlg uintptr) string {
	if h, _, _ := procGetDlgItem.Call(dlg, uintptr(fileNameCmb)); h != 0 {
		if s := controlText(h); s != "" {
			return s
		}
	}
	return firstEditText(dlg)
}

// controlText reads a control's text via WM_GETTEXT.
func controlText(hwnd uintptr) string {
	n, _, _ := procSendMessageW.Call(hwnd, wmGetTextLen, 0, 0)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, int(n)+1)
	r, _, _ := procSendMessageW.Call(hwnd, wmGetText, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	if r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:r])
}

// firstEditText enumerates the dialog's descendant windows and returns the text
// of the first non-empty Edit control.
func firstEditText(dlg uintptr) string {
	var found string
	cb := syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
		if className(hwnd) != "Edit" {
			return 1 // continue
		}
		if s := controlText(hwnd); s != "" {
			found = s
			return 0 // stop enumeration
		}
		return 1
	})
	procEnumChildWindow.Call(dlg, cb, 0)
	return found
}
