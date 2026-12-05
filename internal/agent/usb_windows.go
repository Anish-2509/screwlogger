//go:build windows

package agent

import (
	"context"
	"encoding/binary"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

var (
	mpr                    = windows.NewLazySystemDLL("mpr.dll")
	procWNetGetConnectionW = mpr.NewProc("WNetGetConnectionW")
)

// uncForDrive resolves a mapped network drive root (e.g. `Z:\`) to its UNC path
// (\\server\share) via WNetGetConnection, or returns "" if it is not a mapped
// drive or cannot be resolved.
func uncForDrive(root string) string {
	local := strings.TrimSuffix(root, `\`) // WNetGetConnection wants "Z:", not "Z:\"
	lp, err := windows.UTF16PtrFromString(local)
	if err != nil {
		return ""
	}
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	r, _, _ := procWNetGetConnectionW.Call(
		uintptr(unsafe.Pointer(lp)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&n)))
	if r != 0 { // non-zero = not NO_ERROR
		return ""
	}
	return windows.UTF16ToString(buf)
}

// USB watcher tuning.
const (
	// usbScanInterval is how often the drive set is reconciled (insert/remove).
	usbScanInterval = 2 * time.Second
	// usbDedupeWindow collapses the repeat notifications a single file copy
	// produces (and re-adds of the same path) into one share event.
	usbDedupeWindow = 5 * time.Second
	// notifyBufBytes is the ReadDirectoryChanges buffer. A zero return length
	// means it overflowed and that round's changes were lost — rare for human
	// file copies, and the next copy is still caught.
	notifyBufBytes = 64 * 1024
)

// driveWatcher implements ShareWatcher for a class of mounted drives: it detects
// files created on any drive of driveType and reports each under medium. Two
// instances are used — removable drives (DRIVE_REMOVABLE, usb) and mapped
// network drives (DRIVE_REMOTE, network) — sharing one ReadDirectoryChanges
// loop. Removable drives are globally visible (the watcher can run in the SYSTEM
// service); mapped network drives are per-session, so that instance must run in
// the user's session (console mode or the in-session watcher).
type driveWatcher struct {
	now       func() time.Time
	driveType uint32
	medium    string
	mu        sync.Mutex
	seen      map[string]time.Time
}

func newDriveWatcher(now func() time.Time, driveType uint32, medium string) *driveWatcher {
	if now == nil {
		now = time.Now
	}
	return &driveWatcher{now: now, driveType: driveType, medium: medium, seen: map[string]time.Time{}}
}

// NewUSBWatcher returns the removable-drive share watcher (DRIVE_REMOVABLE).
func NewUSBWatcher(now func() time.Time) ShareWatcher {
	return newDriveWatcher(now, windows.DRIVE_REMOVABLE, protocol.MediumUSB)
}

// NewNetworkWatcher returns the mapped-network-drive share watcher
// (DRIVE_REMOTE). It must run in the user's session, where mapped drives exist.
func NewNetworkWatcher(now func() time.Time) ShareWatcher {
	return newDriveWatcher(now, windows.DRIVE_REMOTE, protocol.MediumNetwork)
}

type driveMon struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Run reconciles the removable-drive set every usbScanInterval, starting a
// per-drive watch goroutine on insertion and stopping it on removal, until ctx
// is cancelled.
func (w *driveWatcher) Run(ctx context.Context, emit func(protocol.ShareEvent)) {
	watched := map[byte]*driveMon{}
	stopAll := func() {
		for letter, m := range watched {
			m.cancel()
			<-m.done
			delete(watched, letter)
		}
	}
	defer stopAll()

	reconcile := func() {
		cur := w.roots()
		for letter := range cur {
			if _, ok := watched[letter]; ok {
				continue
			}
			root := string(rune(letter)) + `:\`
			dctx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.watchDrive(dctx, root, emit)
			}()
			watched[letter] = &driveMon{cancel: cancel, done: done}
			log.Printf("share(%s): watching %s", w.medium, root)
		}
		for letter, m := range watched {
			if !cur[letter] {
				m.cancel()
				<-m.done
				delete(watched, letter)
				log.Printf("share(%s): %c: removed", w.medium, letter)
			}
		}
	}

	tick := time.NewTicker(usbScanInterval)
	defer tick.Stop()
	reconcile()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			reconcile()
		}
	}
}

// roots returns the set of drive letters currently mounted with this watcher's
// drive type (DRIVE_REMOVABLE for USB sticks/SD cards, DRIVE_REMOTE for mapped
// network drives).
func (w *driveWatcher) roots() map[byte]bool {
	out := map[byte]bool{}
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return out
	}
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		letter := byte('A' + i)
		root := string(rune(letter)) + `:\`
		p, err := windows.UTF16PtrFromString(root)
		if err != nil {
			continue
		}
		if windows.GetDriveType(p) == w.driveType {
			out[letter] = true
		}
	}
	return out
}

// watchDrive opens root as a directory and blocks in ReadDirectoryChanges,
// emitting a share event for each file created (or renamed into place) anywhere
// in the tree, until ctx is cancelled. Cancellation closes the handle, which
// unblocks the pending read.
func (w *driveWatcher) watchDrive(ctx context.Context, root string, emit func(protocol.ShareEvent)) {
	dest := w.destination(root)
	pathPtr, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return
	}
	h, err := windows.CreateFile(pathPtr,
		windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		log.Printf("share(%s): open %s: %v", w.medium, root, err)
		return
	}
	var closeOnce sync.Once
	closeH := func() { closeOnce.Do(func() { windows.CloseHandle(h) }) }
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-stop:
		}
		closeH() // unblocks the ReadDirectoryChanges below
	}()
	defer closeH()
	defer close(stop)

	buf := make([]byte, notifyBufBytes)
	for {
		var retlen uint32
		err := windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), true,
			windows.FILE_NOTIFY_CHANGE_FILE_NAME, &retlen, nil, 0)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("share(%s): read %s: %v", w.medium, root, err)
			}
			return
		}
		if retlen == 0 {
			continue // notification buffer overflowed; this round's changes lost
		}
		for _, n := range parseNotifications(buf[:retlen]) {
			if n.action != windows.FILE_ACTION_ADDED && n.action != windows.FILE_ACTION_RENAMED_NEW_NAME {
				continue
			}
			full := filepath.Join(root, n.name)
			if skipSharePath(full) || w.seenRecently(full) {
				continue
			}
			emit(protocol.ShareEvent{
				TS:          w.now().Unix(),
				Medium:      w.medium,
				File:        filepath.Base(n.name),
				Path:        full,
				Destination: dest,
				SizeBytes:   fileSize(full),
			})
			log.Printf("share(%s): %s -> %s", w.medium, filepath.Base(n.name), dest)
		}
	}
}

// destination resolves the human-facing destination for root. For a mapped
// network drive it resolves the drive letter to its UNC path (\\server\share)
// so the report names the real share rather than the local letter; for any
// other drive, or when resolution fails, it returns the root unchanged.
func (w *driveWatcher) destination(root string) string {
	if w.driveType == windows.DRIVE_REMOTE {
		if unc := uncForDrive(root); unc != "" {
			return unc
		}
	}
	return root
}

// notifyEvent is one decoded FILE_NOTIFY_INFORMATION record.
type notifyEvent struct {
	action uint32
	name   string // path relative to the watched root, backslash-separated
}

// parseNotifications decodes the packed FILE_NOTIFY_INFORMATION list returned by
// ReadDirectoryChanges. Layout per record: NextEntryOffset(u32), Action(u32),
// FileNameLength(u32, bytes), FileName(UTF-16, FileNameLength bytes). A zero
// NextEntryOffset marks the last record. It is pure (no syscalls) so it is unit
// tested against hand-built buffers.
func parseNotifications(buf []byte) []notifyEvent {
	var out []notifyEvent
	for off := 0; off+12 <= len(buf); {
		next := binary.LittleEndian.Uint32(buf[off:])
		action := binary.LittleEndian.Uint32(buf[off+4:])
		nameLen := int(binary.LittleEndian.Uint32(buf[off+8:]))
		start := off + 12
		end := start + nameLen
		if nameLen < 0 || end > len(buf) {
			break
		}
		out = append(out, notifyEvent{action: action, name: utf16BytesToString(buf[start:end])})
		if next == 0 {
			break
		}
		off += int(next)
	}
	return out
}

// utf16BytesToString converts a little-endian UTF-16 byte run to a Go string.
func utf16BytesToString(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return windows.UTF16ToString(u)
}

// skipSharePath drops volume bookkeeping that is not a user file copy.
func skipSharePath(full string) bool {
	if strings.Contains(full, `System Volume Information`) || strings.Contains(full, `$RECYCLE.BIN`) {
		return true
	}
	if fi, err := os.Stat(full); err == nil && fi.IsDir() {
		return true // directory creations are not file shares
	}
	return false
}

// fileSize returns the file's size, or 0 if it cannot be stat'd (e.g. the copy
// is still in flight or the file was already removed).
func fileSize(p string) int64 {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return 0
	}
	return fi.Size()
}

// seenRecently reports whether key fired within usbDedupeWindow, refreshing its
// timestamp. One file copy emits an ADD plus trailing writes, and re-copies
// repeat the path; this collapses them to one event. Safe for the concurrent
// per-drive goroutines.
func (w *driveWatcher) seenRecently(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	if t, ok := w.seen[key]; ok && now.Sub(t) < usbDedupeWindow {
		w.seen[key] = now
		return true
	}
	w.seen[key] = now
	for k, t := range w.seen { // opportunistic eviction of stale entries
		if now.Sub(t) > 10*usbDedupeWindow {
			delete(w.seen, k)
		}
	}
	return false
}
