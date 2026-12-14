package agent

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"

	"screwlogger/internal/protocol"
)

// Agent ties poller → heartbeat builder → categorizer → buffer → shipper.
type Agent struct {
	cfg     Config
	fg      ForegroundSource
	idle    IdleSource
	title   TitleSource // optional; nil when fg exposes no window title
	now     func() time.Time
	builder *HeartbeatBuilder
	rules   Rules
	buf     *Buffer[protocol.Heartbeat]
	ship    *Shipper

	// Share tracking (file-exfiltration capture) is optional and off unless
	// cfg.ShouldCaptureShares() is set. When on, shareBuf/shareShip run a second
	// durable buffer + shipper for ShareEvents, and shareWatcher (the USB
	// removable-drive monitor) feeds it. shareMu serializes shareBuf the way mu
	// serializes buf: the watcher goroutine Appends while the share ship loop
	// Flushes/Acks. All three are nil when share tracking is disabled.
	shareBuf     *Buffer[protocol.ShareEvent]
	shareShip    *ShareShipper
	shareWatcher ShareWatcher // USB removable-drive watcher (runs in both modes)
	// uploadWatcher captures browser uploads by reading the file-open dialog. It
	// needs the interactive desktop, so it runs in-process only in console mode
	// (Run). In service mode the in-session watcher process does this and streams
	// the events over the pipe, so RunSamples does not start it.
	uploadWatcher ShareWatcher
	// networkWatcher captures files copied to network shares via ETW (the
	// Microsoft-Windows-SMBClient provider). Nil unless capture_shares and
	// capture_smb are both on (SMB defaults off). SMBClient events are
	// machine-wide, so unlike uploadWatcher this runs service-side (SYSTEM).
	networkWatcher ShareWatcher
	shareMu        sync.Mutex
	shareWG        sync.WaitGroup

	// mu serializes ALL Buffer access. Buffer is not safe for concurrent use
	// (no internal lock): it shares one file descriptor and mutable offsets
	// (ackedOff/size, Seek-based scans, compaction rewrites that close and
	// reopen the fd). Run polls Append on the main goroutine while shipLoop
	// calls Flush → Unacked/Ack (and possibly compact/rewrite) on another, so
	// every buf touch — Append, Flush, Close — happens under this mutex. The
	// lock is held across Flush's HTTP round trip: that blocks polling for the
	// request duration, which is the price of keeping Unacked→Ack atomic
	// w.r.t. appends (an Append during a compaction rewrite would target a
	// closed fd). Flushes are at most once per FlushInterval, so pauses are
	// rare and bounded by the HTTP client timeout.
	mu sync.Mutex
}

// New constructs the agent. LoadRules failures are fatal for missing file?
// No: a missing rules file is fine — everything is Uncategorized (spec §3.2).
func New(cfg Config, fg ForegroundSource, idle IdleSource, now func() time.Time) (*Agent, error) {
	if now == nil {
		now = time.Now // Task 10's cmd entry calls New with a nil clock
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	buf, err := OpenBuffer(filepath.Join(cfg.DataDir, "buffer.jsonl"), cfg.MaxBufferBytes)
	if err != nil {
		return nil, err
	}
	rules, err := LoadRules(filepath.Join(cfg.DataDir, "rules.yaml"))
	if err != nil {
		log.Printf("rules: %v (starting with no rules — everything Uncategorized)", err)
		rules = nil
	}
	title, _ := fg.(TitleSource) // nil for sources without a title (tests, non-Win32)
	a := &Agent{
		cfg: cfg, fg: fg, idle: idle, title: title, now: now,
		builder: NewHeartbeatBuilder(now, DefaultKeepAlive),
		rules:   rules, buf: buf,
		ship: NewShipper(cfg.ServerURL, cfg.Token, buf, nil),
	}
	if cfg.ShouldCaptureShares() {
		shareBuf, err := OpenTypedBuffer[protocol.ShareEvent](filepath.Join(cfg.DataDir, "shares.jsonl"), cfg.MaxBufferBytes)
		if err != nil {
			buf.Close()
			return nil, err
		}
		a.shareBuf = shareBuf
		a.shareShip = NewShareShipper(cfg.ServerURL, cfg.Token, shareBuf, nil)
		a.shareWatcher = NewUSBWatcher(now)
		a.uploadWatcher = NewUploadWatcher(now)
		// SMB is a separate opt-in on top of capture_shares (defaults off).
		if cfg.ShouldCaptureSMB() {
			a.networkWatcher = NewSMBShareWatcher(now)
		}
	}
	return a, nil
}

// Run polls until ctx is cancelled, shipping in a separate goroutine.
func (a *Agent) Run(ctx context.Context) error {
	defer a.closeBuffers()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.shipLoop(ctx)
	}()
	a.startShareTracking(ctx, a.shareWatcher, a.uploadWatcher, a.networkWatcher)

	tick := time.NewTicker(a.cfg.PollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			<-done // let shipper finish its current attempt
			return nil
		case <-tick.C:
			a.pollOnce()
		}
	}
}

func (a *Agent) pollOnce() {
	app := a.fg.ForegroundApp()
	active := a.idle.IdleSeconds() < float64(a.cfg.IdleThresholdSeconds)
	a.Observe(app, active, a.captureDetail(app))
}

// captureDetail reads the foreground window title and extracts the app-scoped
// context string (browser page / Photoshop document) — but only when capture is
// enabled, the source exposes a title, and app is in the capture set. Otherwise
// it returns "", so no other app's window title is ever read or shipped.
func (a *Agent) captureDetail(app string) string {
	if a.title == nil || !a.cfg.ShouldCaptureTitles() || !ShouldCaptureTitle(app) {
		return ""
	}
	return ExtractDetail(app, a.title.ForegroundTitle())
}

// Observe feeds one foreground/active reading through the heartbeat builder,
// categorizer, and buffer. Console mode calls it per tick; service mode calls
// it per pipe sample. detail is the (possibly empty) foreground-context string.
func (a *Agent) Observe(app string, active bool, detail string) {
	hb := a.builder.ObserveDetail(app, active, detail)
	if hb == nil {
		return
	}
	hb.ID = uuid.NewString()
	hb.Category = a.rules.Categorize(app)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.buf.Append(*hb); err != nil {
		log.Printf("buffer append: %v", err)
	}
}

// RunSamples consumes watcher samples until ctx is cancelled, shipping in a
// separate goroutine (service mode). Samples arrive over the local pipe; no
// samples — watcher dead, no user logged on — means no heartbeats, so the
// device reports offline (spec §5).
func (a *Agent) RunSamples(ctx context.Context, samples <-chan Sample) error {
	defer a.closeBuffers()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.shipLoop(ctx)
	}()
	// USB (removable drives) and the ETW network watcher are machine-wide, so
	// they run here in the SYSTEM service. The upload watcher needs the
	// interactive desktop and runs in the in-session watcher instead, streaming
	// its events over the pipe.
	a.startShareTracking(ctx, a.shareWatcher, a.networkWatcher)
	for {
		select {
		case <-ctx.Done():
			<-done // let the shipper finish its current attempt
			return nil
		case s := <-samples:
			a.Observe(s.App, s.Active, s.Detail)
		}
	}
}

func (a *Agent) shipLoop(ctx context.Context) {
	timer := time.NewTimer(a.cfg.FlushInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			a.mu.Lock()
			_, err := a.ship.Flush(ctx)
			a.mu.Unlock()
			wait := a.ship.NextInterval(err)
			if err != nil {
				log.Printf("flush: %v (next attempt in %v)", err, wait)
			}
			timer.Reset(wait)
		}
	}
}

// startShareTracking launches the share watcher and its ship loop when share
// capture is enabled. It is a no-op otherwise, so the heartbeat path is
// unchanged for the default (shares off) configuration.
func (a *Agent) startShareTracking(ctx context.Context, watchers ...ShareWatcher) {
	if a.shareShip == nil {
		return
	}
	log.Printf("share tracking enabled")
	a.shareWG.Add(1)
	go func() {
		defer a.shareWG.Done()
		a.shareShipLoop(ctx)
	}()
	for _, w := range watchers {
		if w == nil {
			continue
		}
		w := w
		a.shareWG.Add(1)
		go func() {
			defer a.shareWG.Done()
			w.Run(ctx, a.emitShare)
		}()
	}
}

// emitShare records one observed share event into the durable share buffer. It
// fills in the idempotency ID and timestamp if the watcher left them unset, so
// watchers stay simple. Safe for concurrent callers via shareMu.
func (a *Agent) emitShare(e protocol.ShareEvent) {
	if a.shareBuf == nil {
		return // share tracking disabled: drop (e.g. a late pipe event)
	}
	if e.ID == "" {
		e.ID = uuid.NewString()
	}
	if e.TS == 0 {
		e.TS = a.now().Unix()
	}
	a.shareMu.Lock()
	defer a.shareMu.Unlock()
	if err := a.shareBuf.Append(e); err != nil {
		log.Printf("share buffer append: %v", err)
	}
}

// shareShipLoop flushes the share buffer on the same cadence and backoff as the
// heartbeat ship loop, under shareMu (never a.mu — the two buffers are
// independent). Share volume is low, so most flushes send nothing.
func (a *Agent) shareShipLoop(ctx context.Context) {
	timer := time.NewTimer(a.cfg.FlushInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			a.shareMu.Lock()
			_, err := a.shareShip.Flush(ctx)
			a.shareMu.Unlock()
			wait := a.shareShip.NextInterval(err)
			if err != nil {
				log.Printf("share flush: %v (next attempt in %v)", err, wait)
			}
			timer.Reset(wait)
		}
	}
}

// closeBuffers waits for the share goroutines to stop (ctx is already cancelled
// by the time the run loop returns) and then closes both buffers under their
// respective locks. The share buffer must not be closed while the watcher or
// ship loop could still touch it, hence the Wait first.
func (a *Agent) closeBuffers() {
	a.shareWG.Wait()
	a.mu.Lock()
	a.buf.Close()
	a.mu.Unlock()
	if a.shareBuf != nil {
		a.shareMu.Lock()
		a.shareBuf.Close()
		a.shareMu.Unlock()
	}
}
