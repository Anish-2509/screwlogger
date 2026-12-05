//go:build windows

package agent

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

func TestDriveWatcherMediumAndType(t *testing.T) {
	usb, ok := NewUSBWatcher(nil).(*driveWatcher)
	if !ok || usb.medium != protocol.MediumUSB || usb.driveType != windows.DRIVE_REMOVABLE {
		t.Fatalf("USB watcher = %+v", usb)
	}
	net, ok := NewNetworkWatcher(nil).(*driveWatcher)
	if !ok || net.medium != protocol.MediumNetwork || net.driveType != windows.DRIVE_REMOTE {
		t.Fatalf("network watcher = %+v", net)
	}
}

func TestDestinationResolution(t *testing.T) {
	root := `Z:\`
	// USB never resolves UNC: destination is the root unchanged.
	usb := NewUSBWatcher(nil).(*driveWatcher)
	if got := usb.destination(root); got != root {
		t.Fatalf("usb destination = %q, want %q", got, root)
	}
	// Network resolves UNC when the drive is mapped, else falls back to root.
	// In the test environment Z: is almost certainly not mapped, so expect the
	// root; tolerate a real UNC in case a mapping exists.
	net := NewNetworkWatcher(nil).(*driveWatcher)
	got := net.destination(root)
	if got != root && !strings.HasPrefix(got, `\\`) {
		t.Fatalf("network destination = %q, want %q or a UNC path", got, root)
	}
	// A UNC root is reported as-is (it is already the share path).
	unc := `\\PC2\A File transfer`
	if got := net.destination(unc); got != unc {
		t.Fatalf("UNC destination = %q, want %q", got, unc)
	}
}

// buildNotify packs records into the FILE_NOTIFY_INFORMATION wire layout that
// ReadDirectoryChanges returns, so parseNotifications can be tested without a
// real volume.
func buildNotify(recs []notifyEvent) []byte {
	var out []byte
	for i, r := range recs {
		name := windows.StringToUTF16(r.name)
		name = name[:len(name)-1] // drop the trailing NUL; the struct is length-prefixed
		nameBytes := make([]byte, len(name)*2)
		for j, u := range name {
			binary.LittleEndian.PutUint16(nameBytes[j*2:], u)
		}
		rec := make([]byte, 12+len(nameBytes))
		binary.LittleEndian.PutUint32(rec[4:], r.action)
		binary.LittleEndian.PutUint32(rec[8:], uint32(len(nameBytes)))
		copy(rec[12:], nameBytes)
		// NextEntryOffset: 0 on the last record, else this record's length.
		if i != len(recs)-1 {
			binary.LittleEndian.PutUint32(rec[0:], uint32(len(rec)))
		}
		out = append(out, rec...)
	}
	return out
}

func TestParseNotificationsRoundTrip(t *testing.T) {
	in := []notifyEvent{
		{action: windows.FILE_ACTION_ADDED, name: `job-42.psd`},
		{action: windows.FILE_ACTION_MODIFIED, name: `sub\banner.png`},
		{action: windows.FILE_ACTION_RENAMED_NEW_NAME, name: `final.ai`},
	}
	got := parseNotifications(buildNotify(in))
	if len(got) != len(in) {
		t.Fatalf("got %d records, want %d: %+v", len(got), len(in), got)
	}
	for i := range in {
		if got[i].action != in[i].action || got[i].name != in[i].name {
			t.Fatalf("record %d = %+v, want %+v", i, got[i], in[i])
		}
	}
}

func TestParseNotificationsTruncatedIsSafe(t *testing.T) {
	buf := buildNotify([]notifyEvent{{action: windows.FILE_ACTION_ADDED, name: `a.psd`}})
	// A buffer cut mid-name must not panic or over-read; it returns what it can.
	if got := parseNotifications(buf[:len(buf)-3]); len(got) != 0 {
		t.Fatalf("truncated parse should yield no complete record, got %+v", got)
	}
	if got := parseNotifications(nil); len(got) != 0 {
		t.Fatalf("nil buffer should yield nothing, got %+v", got)
	}
}

func TestSeenRecentlyDedupes(t *testing.T) {
	now := time.Unix(1000, 0)
	w := &driveWatcher{now: func() time.Time { return now }, medium: protocol.MediumUSB, seen: map[string]time.Time{}}
	if w.seenRecently(`E:\a.psd`) {
		t.Fatal("first sighting must not be deduped")
	}
	if !w.seenRecently(`E:\a.psd`) {
		t.Fatal("immediate repeat must be deduped")
	}
	// A different file is independent.
	if w.seenRecently(`E:\b.psd`) {
		t.Fatal("distinct file must not be deduped")
	}
	// After the window passes, the same file is reportable again.
	now = now.Add(usbDedupeWindow + time.Second)
	if w.seenRecently(`E:\a.psd`) {
		t.Fatal("after dedupe window the file must be reportable again")
	}
}

func TestSkipSharePathDropsBookkeeping(t *testing.T) {
	cases := map[string]bool{
		`E:\System Volume Information\x`:  true,
		`E:\$RECYCLE.BIN\y`:              true,
		`E:\Thumbs.db`:                   true,  // OS thumbnail cache
		`E:\sub\desktop.ini`:            true,  // folder metadata
		`E:\~$report.docx`:              true,  // Office lock file
		`E:\movie.mp4.part`:             true,  // partial transfer
		`E:\download.crdownload`:        true,  // Chrome partial download
		`E:\report.psd`:                 false, // nonexistent real file: not skipped on name grounds
		`E:\design.ai`:                  false,
	}
	for p, want := range cases {
		if got := skipSharePath(p); got != want {
			t.Fatalf("skipSharePath(%q)=%v, want %v", p, got, want)
		}
	}
}
