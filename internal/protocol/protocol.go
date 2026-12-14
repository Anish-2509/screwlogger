// Package protocol defines the wire contract between agent and server.
// It is the single source of truth for the ingest API shape.
package protocol

const (
	// SchemaVersion is the current ingest batch schema. Server rejects others (spec §5).
	SchemaVersion = 1
	// MaxHeartbeatGap is the dwell-time cap in seconds: 2x the agent keep-alive.
	// Heartbeat gaps longer than this are considered real absence (PC off, buffer drop).
	MaxHeartbeatGap = int64(30)
)

// Heartbeat is one observed state of a device. ID is a client UUID and the
// server's idempotency key (spec §3.3).
type Heartbeat struct {
	ID       string `json:"id"`
	TS       int64  `json:"ts"` // original event time, unix seconds
	App      string `json:"app"`
	Category string `json:"category"`
	Active   bool   `json:"active"`
	// Detail is an optional, app-scoped foreground context string: the browser
	// page/site for a browser, or the open document name for Photoshop. Empty
	// for every other app, and empty when title capture is disabled. Adding it
	// is backward-compatible — it is omitted from the wire when empty, and an
	// older server simply ignores the field (schema_version is unchanged).
	Detail string `json:"detail,omitempty"`
}

// AgentVersionResponse is the body of GET /v1/agent/version: the agent release
// the server currently advertises for auto-update. An agent whose own build
// version differs fetches GET /v1/agent/download and self-upgrades.
type AgentVersionResponse struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

// IngestBatch is the body of POST /v1/ingest.
type IngestBatch struct {
	SchemaVersion int          `json:"schema_version"`
	DeviceSentAt  int64        `json:"device_sent_at"` // agent flush time → stored as agent_sent_at
	Heartbeats    []Heartbeat `json:"heartbeats"`
}

// IngestResponse is the 200 body of POST /v1/ingest.
type IngestResponse struct {
	Accepted int64 `json:"accepted"`
}

// Share media: the channel a file left the device by. The server stores the
// string as-is, so later increments (web upload, network share) add values
// here without a schema bump.
const (
	// MediumUSB is a file copied onto a removable drive.
	MediumUSB = "usb"
	// MediumWeb is a file uploaded through the browser to a file-sharing site
	// (PairDrop, Drive, Dropbox, OneDrive, WhatsApp, WeTransfer, Gmail, …).
	// Destination carries the site name.
	MediumWeb = "web"
	// MediumNetwork is a file copied to a network share — a mapped network drive
	// (DRIVE_REMOTE) or a UNC path. Destination carries the share's UNC path
	// (\\server\share) when it can be resolved, else the drive root.
	MediumNetwork = "network"
)

// ShareEvent is one observed file leaving the device: which file, by which
// medium, to where. Like Heartbeat, ID is a client UUID and the server's
// idempotency key — the agent assigns it once so retries and replays are
// deduplicated server-side. This is content capture (a file name), gated behind
// the agent's capture_shares config, which is off by default.
type ShareEvent struct {
	ID          string `json:"id"`
	TS          int64  `json:"ts"` // observation time, unix seconds
	Medium      string `json:"medium"`
	File        string `json:"file"`                  // base file name, e.g. "job-42.psd"
	Path        string `json:"path,omitempty"`        // full path at the destination, when known
	Destination string `json:"destination,omitempty"` // e.g. the drive root "E:\\" for USB
	SizeBytes   int64  `json:"size_bytes,omitempty"`  // file size when it could be stat'd, else 0
}

// ShareBatch is the body of POST /v1/ingest/shares. It mirrors IngestBatch so
// the shipper/ingest plumbing is uniform, but rides a separate buffer and
// endpoint because share events are low-volume and independently acked.
type ShareBatch struct {
	SchemaVersion int          `json:"schema_version"`
	DeviceSentAt  int64        `json:"device_sent_at"`
	Shares        []ShareEvent `json:"shares"`
}
