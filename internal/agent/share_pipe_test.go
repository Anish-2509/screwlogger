package agent

import (
	"testing"

	"screwlogger/internal/protocol"
)

func TestDecodePipeLineShare(t *testing.T) {
	ev := protocol.ShareEvent{ID: "s1", TS: 7, Medium: protocol.MediumWeb, File: "a.psd", Destination: "PairDrop", Path: `C:\a.psd`}
	line := EncodeShare(ev)
	s, got, isShare, err := decodePipeLine(line)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !isShare {
		t.Fatal("expected a share line")
	}
	if s != (Sample{}) {
		t.Fatalf("sample should be zero for a share line, got %+v", s)
	}
	if got != ev {
		t.Fatalf("round-trip mismatch: got %+v want %+v", got, ev)
	}
}

func TestDecodePipeLineSampleUnchanged(t *testing.T) {
	// A bare sample line (the legacy/unchanged format) still decodes as a sample.
	line := EncodeSample(Sample{App: "chrome.exe", Active: true, Detail: "PairDrop"})
	s, _, isShare, err := decodePipeLine(line)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if isShare {
		t.Fatal("sample line must not be classified as a share")
	}
	if s.App != "chrome.exe" || !s.Active || s.Detail != "PairDrop" {
		t.Fatalf("sample = %+v", s)
	}
}

func TestDecodePipeLineMalformed(t *testing.T) {
	if _, _, _, err := decodePipeLine([]byte("not json")); err == nil {
		t.Fatal("expected error on malformed line")
	}
}
