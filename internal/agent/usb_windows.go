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

	netapi32             = windows.NewLazySystemDLL("netapi32.dll")
	procNetUseEnum       = netapi32.NewProc("NetUseEnum")
	procNetApiBufferFree = netapi32.NewProc("NetApiBufferFree")
)

// useInfo1 mirrors USE_INFO_1 (NetUseEnum level 1).
type useInfo1 struct {
	Local    *uint16
	Remote   *uint16
	Password *uint16
	Status   uint32
	AsgType  uint32
	RefCount uint32
	UseCount uint32
}

// connectedUNCPaths returns the machine's active network connections that have
// NO drive letter — the \\server\share paths created by opening a UNC location
// in Explorer. It uses NetUseEnum, the same source `net use` reads, which lists
// letter-less connections reliably (WNetEnumResource does not). Mapped drives
// (which carry a drive letter) are excluded; GetLogicalDrives covers those.
func connectedUNCPaths() []string {
	var buf *byte
	var read, total, resume uint32
	const maxPreferredLength = 0xFFFFFFFF // MAX_PREFERRED_LENGTH
	r, _, _ := procNetUseEnum.Call(0, 1,
		uintptr(unsafe.Pointer(&buf)), uintptr(maxPreferredLength),
		uintptr(unsafe.Pointer(&read)), uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&resume)))
	if r != 0 || buf == nil { // non-zero = not NERR_Success
		return nil
	}
	defer procNetApiBufferFree.Call(uintptr(unsafe.Pointer(buf)))
	items := unsafe.Slice((*useInfo1)(unsafe.Pointer(buf)), int(read))
	var out []string
	for i := range items {
		local := ""
		if items[i].Local != nil {
			local = windows.UTF16PtrToString(items[i].Local)
		}
		if local != "" || items[i].Remote == nil {
			continue // has a drive letter (covered elsewhere) or no remote name
		}
		remote := windows.UTF16PtrToString(items[i].Remote)
		if !strings.HasPrefix(remote, `\\`) || strings.HasSuffix(strings.ToUpper(remote), `\IPC$`) {
			continue // IPC$ is a named-pipe admin connection, not a file share
		}
		out = append(out, remote)
	}
	return out
}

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
	watched := map[string]*driveMon{}
	stopAll := func() {
		for root, m := range watched {
			m.cancel()
			<-m.done
			delete(watched, root)
		}
	}
	defer stopAll()

	reconcile := func() {
		cur := w.currentRoots()
		for root := range cur {
			if _, ok := watched[root]; ok {
				continue
			}
			r := root
			dctx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.watchDrive(dctx, r, emit)
			}()
			watched[root] = &driveMon{cancel: cancel, done: done}
			log.Printf("share(%s): watching %s", w.medium, root)
		}
		for root, m := range watched {
			if !cur[root] {
				m.cancel()
				<-m.done
				delete(watched, root)
				log.Printf("share(%s): %s: removed", w.medium, root)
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

// currentRoots returns the set of roots to watch for this watcher's drive type:
// drive-letter roots (e.g. `E:\`, `Z:\`) whose GetDriveType matches, plus — for
// the network watcher — letter-less UNC connections (`\\server\share`) the user
// has open in Explorer. Keyed by root path so both letter and UNC roots coexist.
func (w *driveWatcher) currentRoots() map[string]bool {
	out := map[string]bool{}
	mappedUNC := map[string]bool{} // UNCs already covered by a drive letter
	if mask, err := windows.GetLogicalDrives(); err == nil {
		for i := 0; i < 26; i++ {
			if mask&(1<<uint(i)) == 0 {
				continue
			}
			root := string(rune('A'+i)) + `:\`
			p, err := windows.UTF16PtrFromString(root)
			if err != nil {
				continue
			}
			if windows.GetDriveType(p) != w.driveType {
				continue
			}
			out[root] = true
			if w.driveType == windows.DRIVE_REMOTE {
				if unc := uncForDrive(root); unc != "" {
					mappedUNC[strings.ToUpper(unc)] = true
				}
			}
		}
	}
	if w.driveType == windows.DRIVE_REMOTE {
		for _, unc := range connectedUNCPaths() {
			if mappedUNC[strings.ToUpper(unc)] {
				continue // same share already watched via its drive letter
			}
			out[unc] = true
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
	if strings.HasPrefix(root, `\\`) {
		return root // already a UNC share path
	}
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

// noiseFiles are OS/application-generated files that are not user file shares.
var noiseFiles = map[string]bool{
	"thumbs.db": true, "ehthumbs.db": true, "desktop.ini": true, ".ds_store": true,
}

// noiseExts are temporary / partial-transfer extensions written mid-copy; the
// real file lands under its own name once the transfer completes.
var noiseExts = []string{".tmp", ".temp", ".crdownload", ".part", ".partial", ".download"}

// skipSharePath drops volume bookkeeping, OS thumbnail/metadata files, temp and
// partial-transfer files, and directory creations — none of which are a user
// file share.
func skipSharePath(full string) bool {
	if strings.Contains(full, `System Volume Information`) || strings.Contains(full, `$RECYCLE.BIN`) {
		return true
	}
	base := strings.ToLower(filepath.Base(full))
	if noiseFiles[base] || strings.HasPrefix(base, "~$") || strings.HasPrefix(base, ".~lock.") {
		return true
	}
	for _, ext := range noiseExts {
		if strings.HasSuffix(base, ext) {
			return true
		}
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
