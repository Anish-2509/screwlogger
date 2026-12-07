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

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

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

// driveWatcher implements ShareWatcher for removable drives: it detects files
// created on any drive of driveType (DRIVE_REMOVABLE) and reports each under
// medium (usb) via ReadDirectoryChanges. Removable drives are globally visible,
// so it runs in the SYSTEM service. (Network shares used to be watched the same
// way via a second instance; that was replaced by the ETW SMB watcher —
// smb_watcher_windows.go — so driveType/medium are now effectively constant.)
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

// currentRoots returns the drive-letter roots to watch: those (e.g. `E:\`) whose
// GetDriveType matches the watcher's drive type (removable).
func (w *driveWatcher) currentRoots() map[string]bool {
	out := map[string]bool{}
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
		}
	}
	return out
}

// watchDrive opens root as a directory and blocks in ReadDirectoryChanges,
// emitting a share event for each file created (or renamed into place) anywhere
// in the tree, until ctx is cancelled. Cancellation closes the handle, which
// unblocks the pending read.
func (w *driveWatcher) watchDrive(ctx context.Context, root string, emit func(protocol.ShareEvent)) {
	dest := root // for a removable drive the destination is the drive root (e.g. E:\)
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
