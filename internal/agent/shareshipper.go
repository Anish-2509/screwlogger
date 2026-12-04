package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"screwlogger/internal/protocol"
)

// ShareShipper uploads buffered share events to the server's share-ingest
// endpoint. It mirrors Shipper (device-token auth, 200-acks-the-batch,
// idempotent so retries are safe) but rides the separate /v1/ingest/shares
// endpoint and the share buffer. Share volume is low, so the batch limit and
// cadence need no separate tuning — it reuses the heartbeat flush constants.
type ShareShipper struct {
	serverURL string
	token     string
	buf       *Buffer[protocol.ShareEvent]
	client    *http.Client
	failures  int
}

func NewShareShipper(serverURL, token string, buf *Buffer[protocol.ShareEvent], client *http.Client) *ShareShipper {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &ShareShipper{serverURL: serverURL, token: token, buf: buf, client: client}
}

// Flush posts up to batchLimit unacked share events; on HTTP 200 acks them and
// returns the count. Any failure acks nothing.
func (s *ShareShipper) Flush(ctx context.Context) (int, error) {
	evs, err := s.buf.Unacked(batchLimit)
	if err != nil {
		return 0, err
	}
	if len(evs) == 0 {
		return 0, nil
	}
	batch := protocol.ShareBatch{
		SchemaVersion: protocol.SchemaVersion,
		DeviceSentAt:  time.Now().Unix(),
		Shares:        evs,
	}
	body, err := json.Marshal(batch)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.serverURL+"/v1/ingest/shares", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.token)
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("ingest shares: unexpected status %d", resp.StatusCode)
	}
	if err := s.buf.Ack(len(evs)); err != nil {
		return 0, err
	}
	return len(evs), nil
}

// NextInterval returns how long to wait before the next flush attempt, using
// the same backoff ladder as the heartbeat shipper.
func (s *ShareShipper) NextInterval(lastError error) time.Duration {
	if lastError == nil {
		s.failures = 0
		return HealthyFlushInterval
	}
	step := s.failures
	if step >= len(BackoffSteps) {
		step = len(BackoffSteps) - 1
	}
	s.failures++
	return BackoffSteps[step]
}
