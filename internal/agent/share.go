package agent

import (
	"context"

	"screwlogger/internal/protocol"
)

// ShareWatcher observes one class of file-sharing channel and reports each
// observed share via emit. Run blocks until ctx is cancelled. Implementations
// are platform-specific (the USB watcher is Windows-only); emit is safe to call
// from any goroutine the watcher spawns.
//
// The watcher may leave ShareEvent.ID and TS zero — the agent fills them in
// (idempotency key + observation time) in emitShare — but must set Medium,
// File, and whatever Destination/Path/SizeBytes it can determine.
type ShareWatcher interface {
	Run(ctx context.Context, emit func(protocol.ShareEvent))
}
