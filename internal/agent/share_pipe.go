package agent

import (
	"encoding/json"

	"screwlogger/internal/protocol"
)

// pipeShareKind tags a pipe line as a share event rather than a Sample. Samples
// stay bare JSON (unchanged wire format); a share line is {"kind":"share",...}
// so the service can tell them apart without disturbing the sample path.
const pipeShareKind = "share"

type pipeShareLine struct {
	Kind  string              `json:"kind"`
	Share protocol.ShareEvent `json:"share"`
}

// EncodeShare renders a share event as a tagged JSON pipe line (trailing newline
// included), for the in-session watcher to stream to the service.
func EncodeShare(e protocol.ShareEvent) []byte {
	b, _ := json.Marshal(pipeShareLine{Kind: pipeShareKind, Share: e})
	return append(b, '\n')
}

// decodePipeLine classifies one pipe line. A line tagged kind:"share" decodes to
// a ShareEvent (isShare true); anything else is decoded as a Sample, preserving
// the legacy/bare-sample format exactly.
func decodePipeLine(line []byte) (Sample, protocol.ShareEvent, bool, error) {
	var tag struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(line, &tag) == nil && tag.Kind == pipeShareKind {
		var ps pipeShareLine
		if err := json.Unmarshal(line, &ps); err != nil {
			return Sample{}, protocol.ShareEvent{}, true, err
		}
		return Sample{}, ps.Share, true, nil
	}
	s, err := DecodeSample(line)
	return s, protocol.ShareEvent{}, false, err
}
