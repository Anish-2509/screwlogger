//go:build windows

package agent

import (
	"testing"
	"unsafe"
)

// TestETWStructSizes pins the hand-laid Win32 struct layouts to their exact x64
// byte sizes. These structs are passed by pointer to advapi32/tdh, which read
// and write fields at fixed offsets; a layout that drifts (an added field, wrong
// padding) would corrupt memory or crash ProcessTrace at runtime rather than
// fail a test. ETW is only exercised live on an elevated machine with SMB
// traffic, so this is the cheap guard that runs everywhere.
func TestETWStructSizes(t *testing.T) {
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"wnodeHeader", unsafe.Sizeof(wnodeHeader{}), 48},
		{"eventTraceProperties", unsafe.Sizeof(eventTraceProperties{}), 120},
		{"eventTraceLogfile", unsafe.Sizeof(eventTraceLogfile{}), 448},
		{"eventDescriptor", unsafe.Sizeof(eventDescriptor{}), 16},
		{"eventHeader", unsafe.Sizeof(eventHeader{}), 80},
		{"eventRecord", unsafe.Sizeof(eventRecord{}), 112},
		{"propertyDataDescriptor", unsafe.Sizeof(propertyDataDescriptor{}), 16},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("sizeof(%s) = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestEventRecordFieldOffsets pins the two fields the SMB callback reads from an
// EVENT_RECORD so a layout change that keeps the total size but shifts a field is
// still caught.
func TestEventRecordFieldOffsets(t *testing.T) {
	var r eventRecord
	if off := unsafe.Offsetof(r.EventHeader.ProcessId); off != 12 {
		t.Errorf("EventHeader.ProcessId offset = %d, want 12", off)
	}
	if off := unsafe.Offsetof(r.EventHeader.EventDescriptor); off != 40 {
		t.Errorf("EventHeader.EventDescriptor offset = %d, want 40", off)
	}
}
