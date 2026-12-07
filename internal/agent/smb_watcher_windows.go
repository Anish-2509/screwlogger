//go:build windows

package agent

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

// etwDebug, when SCREWLOGGER_ETW_DEBUG is set, logs every observed SMBClient
// 32004 event with its decoded MajorFunction and FileName, plus the first event
// seen — so a capture that emits nothing can be traced to the exact failing
// layer (callback not firing, event-ID mismatch, or TDH decode) without a
// debugger. Off by default; costs nothing in production.
var etwDebug = os.Getenv("SCREWLOGGER_ETW_DEBUG") != ""

// smbShareWatcher implements ShareWatcher for files copied to network shares,
// using ETW instead of directory watching. It consumes the Microsoft-Windows-
// SMBClient provider and reports each file WRITTEN to a \\server\share — the
// data-leaving-the-machine signal — whether the share is reached by a mapped
// drive, a `net use` connection, or an ad-hoc \\server\share path typed into
// Explorer. The earlier directory-watch approach could only see the first two
// (it needed a mapped/enumerable folder to watch); this sees all three because
// it watches the SMB client's own operations rather than a discoverable folder.
//
// Because ETW SMBClient events are machine-wide, this runs in the SYSTEM service
// and emits straight to the share buffer (no per-session pipe, unlike the browser
// upload watcher). Starting an ETW session requires Administrator/SYSTEM.
type smbShareWatcher struct {
	now  func() time.Time
	mu   sync.Mutex
	seen map[string]time.Time
}

// NewSMBShareWatcher returns the ETW-based network-share watcher.
func NewSMBShareWatcher(now func() time.Time) ShareWatcher {
	if now == nil {
		now = time.Now
	}
	return &smbShareWatcher{now: now, seen: map[string]time.Time{}}
}

// smbSessionName is the ETW real-time session this watcher owns. A stale session
// from a prior crash is stopped and recreated on start (consumeETW).
const smbSessionName = "ScrewLogger-SMBClient"

// SMBClient events of interest. 32004 is the per-IRP trace that carries the full
// \\server\share\file path in its FileName field; filtering MajorFunction to
// IRP_MJ_WRITE keeps only files written TO the share (exfiltration), not files
// read FROM it. Established by the Phase 0 spike (.run/etw-smb-spike.ps1).
const (
	smbEventFileOp = 32004
	irpMjWrite     = 4 // IRP_MJ_WRITE
)

// smbClientProvider is Microsoft-Windows-SMBClient {988C59C5-0A1C-45B6-A555-0C62276E327D}.
var smbClientProvider = windows.GUID{
	Data1: 0x988C59C5, Data2: 0x0A1C, Data3: 0x45B6,
	Data4: [8]byte{0xA5, 0x55, 0x0C, 0x62, 0x27, 0x6E, 0x32, 0x7D},
}

// smbWrite is one decoded write-to-share, handed from the ETW callback thread to
// the watcher goroutine over a channel so the callback stays fast.
type smbWrite struct{ dest, full, base string }

// Run consumes SMBClient ETW events, filtering to writes to a network share and
// emitting one share event per file (deduped). It blocks until ctx is cancelled.
func (w *smbShareWatcher) Run(ctx context.Context, emit func(protocol.ShareEvent)) {
	writes := make(chan smbWrite, 128)
	var firstSeen, dumped int32

	onEvent := func(rec *eventRecord) {
		id := rec.EventHeader.EventDescriptor.Id
		if etwDebug && atomic.CompareAndSwapInt32(&firstSeen, 0, 1) {
			log.Printf("etw-debug: callback is firing (first event id=%d)", id)
		}
		if id != smbEventFileOp {
			return
		}
		mf, mok := tdhUint8(rec, "MajorFunction")
		name, nok := tdhString(rec, "FileName")
		if etwDebug {
			// One authoritative property dump for the first file-bearing 32004,
			// to confirm which fields this event variant actually carries.
			if nok && name != "" && atomic.CompareAndSwapInt32(&dumped, 0, 1) {
				log.Printf("etw-debug: 32004 property list: %s", tdhEventProperties(rec))
			}
			log.Printf("etw-debug: 32004 mf=%d(ok=%v) file=%q(ok=%v)", mf, mok, name, nok)
		}
		if !mok || mf != irpMjWrite {
			return // not a write: an open/read/query/close of the share
		}
		if !nok {
			return
		}
		dest, full, base, ok := normalizeSmbShareName(name)
		if !ok {
			return
		}
		select {
		case writes <- smbWrite{dest, full, base}:
		default: // channel full: drop rather than stall the ETW thread
		}
	}

	go func() {
		if err := consumeETW(ctx, smbSessionName, smbClientProvider, onEvent); err != nil && ctx.Err() == nil {
			log.Printf("share(network): ETW SMB consumer stopped: %v", err)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case e := <-writes:
			if skipSharePath(e.full) || w.seenRecently(e.full) {
				continue
			}
			emit(protocol.ShareEvent{
				TS:          w.now().Unix(),
				Medium:      protocol.MediumNetwork,
				File:        e.base,
				Path:        e.full,
				Destination: e.dest,
				SizeBytes:   fileSize(e.full),
			})
			log.Printf("share(network): %s -> %s", e.base, e.dest)
		}
	}
}

// normalizeSmbShareName turns an SMBClient FileName field into the UNC share
// destination, the full UNC path, and the base file name. It is pure, so it is
// unit tested against the exact forms the spike observed:
//
//	\PC2\A File transfer\file.bin                 (direct \\server\share)
//	\;Z:000000001fcc4366\PC2\A File transfer\f    (via a mapped drive letter)
//
// The leading \;<letter>:<id> segment a mapped drive adds is stripped, then the
// remainder is read as \server\share\...\file. ok is false for anything without
// a server, share and file (e.g. a bare share root or a directory).
func normalizeSmbShareName(fileName string) (dest, full, base string, ok bool) {
	s := fileName
	if strings.HasPrefix(s, `\;`) {
		// Drop the "\;<drive>:<id>" prefix segment, up to the next backslash.
		i := strings.IndexByte(s[2:], '\\')
		if i < 0 {
			return "", "", "", false
		}
		s = s[2+i:]
	}
	if s == "" || strings.HasSuffix(s, `\`) {
		return "", "", "", false // empty or a directory path
	}
	trimmed := strings.TrimPrefix(s, `\`)
	parts := strings.Split(trimmed, `\`)
	if len(parts) < 3 { // need at least server\share\file
		return "", "", "", false
	}
	for _, p := range parts {
		if p == "" {
			return "", "", "", false
		}
	}
	// Drop SMB named-pipe / IPC administrative shares (e.g. \\server\PIPE\srvsvc,
	// \\server\IPC$): these are RPC calls over the same SMB client, not files.
	if share := parts[1]; strings.EqualFold(share, "PIPE") || strings.EqualFold(share, "IPC$") {
		return "", "", "", false
	}
	full = `\\` + trimmed
	dest = `\\` + parts[0] + `\` + parts[1]
	base = parts[len(parts)-1]
	return dest, full, base, true
}

// seenRecently collapses the repeat events one logical file copy produces (a
// large copy emits many WRITE IRPs) into a single share event, within
// usbDedupeWindow. It mirrors driveWatcher.seenRecently.
func (w *smbShareWatcher) seenRecently(key string) bool {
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
