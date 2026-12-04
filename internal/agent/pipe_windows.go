//go:build windows

package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

// samplePipeName is the local pipe in-session watchers write samples to.
const samplePipeName = `\\.\pipe\monsvc-samples`

// baseSD denies everyone by default and grants full access to SYSTEM and
// Administrators; EnsureSDDL appends read+write ACEs for the console session
// user's SID (spec §4.3).
const baseSD = "D:P(A;;GA;;;SY)(A;;GA;;;BA)"

// PipeServer accepts watcher connections (newest wins) and publishes decoded
// samples to a channel. All state is guarded by mu; Serve owns the accept
// loop, EnsureSDDL may run on the spawner's goroutine.
type PipeServer struct {
	name string

	mu         sync.Mutex
	sddl       string
	pending    windows.Handle // instance waiting in ConnectNamedPipe, 0 when none
	pendingGen uint64         // bumped each time pending is stored
	client     io.ReadCloser
	connected  bool
	dirty      bool // DACL changed; Serve must drop the pending instance

	// shareOut, when set before Serve starts, receives share events decoded from
	// the watcher stream (browser-upload tracking). nil leaves share lines
	// ignored, so the pipe behaves exactly as before for the sample-only path.
	shareOut chan<- protocol.ShareEvent
}

// SetShareOut sets the sink for share events arriving over the pipe. It must be
// called before Serve, by the service wiring; the sample path is unaffected.
func (p *PipeServer) SetShareOut(ch chan<- protocol.ShareEvent) { p.shareOut = ch }

// NewPipeServer creates the server; the DACL starts as baseSD (no user ACE)
// until EnsureSDDL names the session user.
func NewPipeServer(name string) *PipeServer {
	return &PipeServer{name: name, sddl: baseSD}
}

// Connected reports whether a watcher is currently attached.
func (p *PipeServer) Connected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connected
}

// EnsureSDDL grants the session user access to the pipe. The ACE is FRFW
// (FILE_GENERIC_READ|FILE_GENERIC_WRITE): NPFS rejects client opens that lack
// the read bits even on a write-direction open, and a plain GW ACE fails the
// check (probed empirically — spec §4.3). A DACL change drops the current
// client and the pending instance so the watcher for the new session can
// attach (a stale watcher is denied on reconnect and exits; the spawner then
// launches the new session's watcher — spec §4.3, Review Focus #2).
func (p *PipeServer) EnsureSDDL(userSID string) {
	if userSID == "" {
		return
	}
	sddl := baseSD + fmt.Sprintf("(A;;FRFW;;;%s)", userSID)
	p.mu.Lock()
	defer p.mu.Unlock()
	if sddl == p.sddl {
		return
	}
	p.sddl = sddl
	p.dirty = true
	p.connected = false
	if p.client != nil {
		p.client.Close()
		p.client = nil
	}
	if p.pending != 0 {
		p.dropPendingLocked()
	}
}

// dropPendingLocked interrupts the pending ConnectNamedPipe until Serve has
// consumed the instance (p.pending cleared or replaced — pendingGen changes).
// A single CancelIoEx can be a no-op if it lands before the connect goroutine
// has issued the call, which would leave Serve blocked in ConnectNamedPipe on
// an instance no client can open (stale DACL), so the cancel repeats, bounded.
// The check and the cancel share one lock hold, and Serve closes pending
// handles only after popping them under mu, so the captured handle stays
// valid for the whole loop. Caller holds p.mu; it is dropped while sleeping.
func (p *PipeServer) dropPendingLocked() {
	h, gen := p.pending, p.pendingGen
	if h == 0 {
		return
	}
	for i := 0; i < 100; i++ {
		windows.CancelIoEx(h, nil)
		p.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		p.mu.Lock()
		if p.pending == 0 || p.pendingGen != gen {
			return
		}
	}
	log.Printf("pipe: pending connect did not observe cancel")
}

// Serve accepts clients until ctx is cancelled, publishing decoded samples
// to out. Exactly one pending pipe instance exists at a time; on accept, any
// previous client is closed (newest wins).
func (p *PipeServer) Serve(ctx context.Context, out chan<- Sample) {
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.connected = false
		if p.client != nil {
			p.client.Close()
			p.client = nil
		}
		if p.pending != 0 {
			windows.CancelIoEx(p.pending, nil)
			windows.CloseHandle(p.pending)
			p.pending = 0
		}
	}()
	for {
		if ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		sddl, dirty := p.sddl, p.dirty
		p.dirty = false
		p.mu.Unlock()

		if dirty && p.pendingHandle() != 0 {
			// Drop the stale-DACL instance; recreate below.
			p.mu.Lock()
			h := p.pending
			p.pending = 0
			p.mu.Unlock()
			windows.DisconnectNamedPipe(h)
			windows.CloseHandle(h)
		}
		pending := p.pendingHandle()
		if pending == 0 {
			h, err := createPipeInstance(p.name, sddl)
			if err != nil {
				log.Printf("pipe create: %v (retry in 1s)", err)
				if !sleepCtx(ctx, time.Second) {
					return
				}
				continue
			}
			// Store the pending handle and re-check dirty atomically: an
			// EnsureSDDL between the sddl read and the create must not leave
			// a stale-DACL instance waiting forever.
			p.mu.Lock()
			if p.dirty {
				p.mu.Unlock()
				windows.DisconnectNamedPipe(h)
				windows.CloseHandle(h)
				continue
			}
			p.pendingGen++
			p.pending = h
			p.mu.Unlock()
			pending = h
		}

		connCh := make(chan error, 1)
		go func() {
			// The instance is an overlapped handle (FILE_FLAG_OVERLAPPED):
			// Go's os.File reads on it are cancellable by CancelIoEx, which
			// is what lets EnsureSDDL's client.Close() evict a parked read
			// instead of deadlocking on it (a blocking sync-mode read can
			// only be broken by the peer or the handle itself). The connect
			// call must therefore carry an OVERLAPPED too; GetOverlappedResult
			// blocks until a client lands or the cancel completes it.
			ev, err := windows.CreateEvent(nil, 1, 0, nil)
			if err != nil {
				connCh <- err
				return
			}
			defer windows.CloseHandle(ev)
			ol := &windows.Overlapped{HEvent: ev}
			err = windows.ConnectNamedPipe(pending, ol)
			if err == windows.ERROR_IO_PENDING {
				var n uint32
				err = windows.GetOverlappedResult(pending, ol, &n, true)
			}
			connCh <- err
		}()
		var connErr error
		select {
		case <-ctx.Done():
			windows.CancelIoEx(pending, nil)
			p.mu.Lock()
			p.pending = 0
			p.mu.Unlock()
			windows.DisconnectNamedPipe(pending)
			windows.CloseHandle(pending)
			return
		case connErr = <-connCh:
		}
		p.mu.Lock()
		p.pending = 0
		p.mu.Unlock()

		if connErr != nil && connErr != windows.ERROR_PIPE_CONNECTED {
			// ERROR_PIPE_CONNECTED means the client dialed before the
			// ConnectNamedPipe call was issued: the connection exists and is
			// accepted below. Anything else discarded the instance.
			// Disconnect first: the instance stays open until CloseHandle, and
			// a dial landing in between would attach to a connection that is
			// about to be killed.
			windows.DisconnectNamedPipe(pending)
			windows.CloseHandle(pending)
			if ctx.Err() != nil {
				return
			}
			continue // canceled by EnsureSDDL or spurious; recreate
		}
		// On success pending is the server's read end of the connection: it
		// stays open and is adopted (and later closed) by readClient via the
		// os.File below — closing it here would break every client.

		p.mu.Lock()
		if p.dirty {
			// The DACL changed while this instance waited: this client (or
			// connect) belongs to the old session — drop and recreate.
			c := os.NewFile(uintptr(pending), p.name)
			c.Close()
			p.mu.Unlock()
			continue
		}
		if p.client != nil {
			p.client.Close() // newest wins
		}
		c := os.NewFile(uintptr(pending), p.name)
		p.client = c
		p.connected = true
		p.mu.Unlock()
		go p.readClient(c, out)
	}
}

func (p *PipeServer) pendingHandle() windows.Handle {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending
}

// readClient decodes lines until the client goes away; malformed lines are
// logged and skipped (Review Focus #3). On disconnect it clears connected
// state unless a newer client already replaced it.
func (p *PipeServer) readClient(c io.ReadCloser, out chan<- Sample) {
	defer func() {
		p.mu.Lock()
		if p.client == c {
			p.client = nil
			p.connected = false
		}
		p.mu.Unlock()
		c.Close()
	}()
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 0, 4096), 4096)
	for sc.Scan() {
		s, ev, isShare, err := decodePipeLine(sc.Bytes())
		if err != nil {
			log.Printf("pipe: %v", err)
			continue
		}
		if isShare {
			if p.shareOut != nil {
				select {
				case p.shareOut <- ev:
				default:
					log.Printf("pipe: share dropped (consumer slow)")
				}
			}
			continue
		}
		select {
		case out <- s:
		default:
			log.Printf("pipe: sample dropped (consumer slow)")
		}
	}
}

// createPipeInstance opens one server-side pipe instance with the given DACL.
func createPipeInstance(name, sddl string) (windows.Handle, error) {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return 0, fmt.Errorf("sddl: %w", err)
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	h, err := windows.CreateNamedPipe(windows.StringToUTF16Ptr(name),
		windows.PIPE_ACCESS_INBOUND|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		windows.PIPE_UNLIMITED_INSTANCES, 512, 512, 0, sa)
	if err != nil {
		return 0, err
	}
	return h, nil
}

// sleepCtx waits for d or ctx cancellation; reports whether d elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
