package agent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"screwlogger/internal/agent"
	"screwlogger/internal/protocol"
)

func TestShareShipperFlushPostsAndAcks(t *testing.T) {
	var got protocol.ShareBatch
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		json.NewEncoder(w).Encode(protocol.IngestResponse{Accepted: int64(len(got.Shares))})
	}))
	defer srv.Close()

	buf, err := agent.OpenTypedBuffer[protocol.ShareEvent](filepath.Join(t.TempDir(), "shares.jsonl"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer buf.Close()
	buf.Append(protocol.ShareEvent{ID: "s1", TS: 10, Medium: protocol.MediumUSB, File: "a.psd", Destination: `E:\`})
	buf.Append(protocol.ShareEvent{ID: "s2", TS: 20, Medium: protocol.MediumUSB, File: "b.ai", Destination: `E:\`})

	sh := agent.NewShareShipper(srv.URL, "sl_tok", buf, srv.Client())
	n, err := sh.Flush(context.Background())
	if err != nil {
		t.Fatalf("flush: %v", err)
	}
	if n != 2 {
		t.Fatalf("flushed %d, want 2", n)
	}
	if path != "/v1/ingest/shares" {
		t.Fatalf("posted to %q", path)
	}
	if auth != "Bearer sl_tok" {
		t.Fatalf("auth header %q", auth)
	}
	if got.SchemaVersion != protocol.SchemaVersion || len(got.Shares) != 2 || got.Shares[0].File != "a.psd" {
		t.Fatalf("batch wrong: %+v", got)
	}
	// After a 200 the batch is acked, so a second flush sends nothing.
	if n, _ := sh.Flush(context.Background()); n != 0 {
		t.Fatalf("second flush sent %d, want 0 (acked)", n)
	}
}

func TestShareShipperFlushAcksNothingOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	buf, _ := agent.OpenTypedBuffer[protocol.ShareEvent](filepath.Join(t.TempDir(), "shares.jsonl"), 1<<20)
	defer buf.Close()
	buf.Append(protocol.ShareEvent{ID: "s1", TS: 10, Medium: protocol.MediumUSB, File: "a.psd"})

	sh := agent.NewShareShipper(srv.URL, "sl_tok", buf, srv.Client())
	if _, err := sh.Flush(context.Background()); err == nil {
		t.Fatal("expected error on 500")
	}
	// Nothing acked: the event survives for the next attempt.
	left, _ := buf.Unacked(10)
	if len(left) != 1 {
		t.Fatalf("after failed flush want 1 unacked, got %d", len(left))
	}
}

func TestShouldCaptureSharesDefaultsOff(t *testing.T) {
	if (agent.Config{}).ShouldCaptureShares() {
		t.Fatal("shares capture must default OFF")
	}
	on := true
	if !(agent.Config{CaptureShares: &on}).ShouldCaptureShares() {
		t.Fatal("capture_shares:true must enable")
	}
}

func TestShouldCaptureSMBDefaultsOff(t *testing.T) {
	if (agent.Config{}).ShouldCaptureSMB() {
		t.Fatal("SMB capture must default OFF")
	}
	on := true
	if !(agent.Config{CaptureSMB: &on}).ShouldCaptureSMB() {
		t.Fatal("capture_smb:true must enable")
	}
	// capture_shares alone must not imply SMB.
	if (agent.Config{CaptureShares: &on}).ShouldCaptureSMB() {
		t.Fatal("capture_shares must not enable SMB by itself")
	}
}
