//go:build windows

package agent

import (
	"context"
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// This file is a minimal Event Tracing for Windows (ETW) real-time consumer,
// hand-rolled on advapi32.dll + tdh.dll via LazyDLL — x/sys/windows wraps none
// of these APIs. It is the same LazyDLL pattern the package already uses for
// other Win32 calls (e.g. user32.dll in upload_windows.go): declare the procs,
// define the Win32 structs with their exact byte layout, and Call through unsafe
// pointers.
//
// The consumer model is: StartTrace (create a real-time session) → EnableTraceEx2
// (turn a provider's events on for it) → OpenTrace (attach a consumer callback) →
// ProcessTrace (block, delivering events to the callback) until the session is
// stopped. TdhGetProperty decodes a named field out of one event using the
// provider's installed manifest. smb_watcher_windows.go is the only caller.

var (
	etwAdvapi32        = windows.NewLazySystemDLL("advapi32.dll")
	procStartTraceW    = etwAdvapi32.NewProc("StartTraceW")
	procEnableTraceEx2 = etwAdvapi32.NewProc("EnableTraceEx2")
	procControlTraceW  = etwAdvapi32.NewProc("ControlTraceW")
	procOpenTraceW     = etwAdvapi32.NewProc("OpenTraceW")
	procProcessTrace   = etwAdvapi32.NewProc("ProcessTrace")
	procCloseTrace     = etwAdvapi32.NewProc("CloseTrace")

	etwTdh                    = windows.NewLazySystemDLL("tdh.dll")
	procTdhGetProperty        = etwTdh.NewProc("TdhGetProperty")
	procTdhGetPropertySize    = etwTdh.NewProc("TdhGetPropertySize")
	procTdhGetEventInformation = etwTdh.NewProc("TdhGetEventInformation")
)

const (
	wnodeFlagTracedGUID          = 0x00020000
	eventTraceRealTimeMode       = 0x00000100
	processTraceModeRealTime     = 0x00000100
	processTraceModeEventRecord  = 0x10000000
	eventControlCodeEnableProvid = 1 // EVENT_CONTROL_CODE_ENABLE_PROVIDER
	eventTraceControlStop        = 1 // EVENT_TRACE_CONTROL_STOP
	traceLevelVerbose            = 5 // TRACE_LEVEL_VERBOSE
	invalidProcessTraceHandle    = ^uintptr(0)
)

// wnodeHeader mirrors WNODE_HEADER (48 bytes on x64).
type wnodeHeader struct {
	BufferSize        uint32
	ProviderId        uint32
	HistoricalContext uint64
	TimeStamp         int64
	Guid              windows.GUID
	ClientContext     uint32
	Flags             uint32
}

// eventTraceProperties mirrors EVENT_TRACE_PROPERTIES (120 bytes on x64). The
// session's logger name is stored in the bytes that follow this struct in its
// backing allocation, at LoggerNameOffset.
type eventTraceProperties struct {
	Wnode               wnodeHeader
	BufferSize          uint32
	MinimumBuffers      uint32
	MaximumBuffers      uint32
	MaximumFileSize     uint32
	LogFileMode         uint32
	FlushTimer          uint32
	EnableFlags         uint32
	AgeLimit            int32
	NumberOfBuffers     uint32
	FreeBuffers         uint32
	EventsLost          uint32
	BuffersWritten      uint32
	LogBuffersLost      uint32
	RealTimeBuffersLost uint32
	LoggerThreadId      uintptr
	LogFileNameOffset   uint32
	LoggerNameOffset    uint32
}

// eventTraceLogfile mirrors EVENT_TRACE_LOGFILEW (448 bytes on x64). CurrentEvent
// and LogfileHeader are opaque here — fixed-size byte arrays whose only job is to
// place the trailing fields (notably EventRecordCallback) at the right offset;
// ETW fills them per event and the consumer never reads them. Go inserts the same
// alignment padding before EventRecordCallback and Context that the C struct has.
type eventTraceLogfile struct {
	LogFileName         *uint16
	LoggerName          *uint16
	CurrentTime         int64
	BuffersRead         uint32
	ProcessTraceMode    uint32
	CurrentEvent        [88]byte  // EVENT_TRACE
	LogfileHeader       [280]byte // TRACE_LOGFILE_HEADER
	BufferCallback      uintptr
	BufferSize          uint32
	Filled              uint32
	EventsLost          uint32
	EventRecordCallback uintptr
	IsKernelTrace       uint32
	Context             uintptr
}

// eventDescriptor mirrors EVENT_DESCRIPTOR (16 bytes). Id selects the event type.
type eventDescriptor struct {
	Id      uint16
	Version uint8
	Channel uint8
	Level   uint8
	Opcode  uint8
	Task    uint16
	Keyword uint64
}

// eventHeader mirrors EVENT_HEADER (80 bytes on x64).
type eventHeader struct {
	Size            uint16
	HeaderType      uint16
	Flags           uint16
	EventProperty   uint16
	ThreadId        uint32
	ProcessId       uint32
	TimeStamp       int64
	ProviderId      windows.GUID
	EventDescriptor eventDescriptor
	ProcessorTime   uint64 // union KernelTime/UserTime or ProcessorTime
	ActivityId      windows.GUID
}

// etwBufferContext mirrors ETW_BUFFER_CONTEXT (4 bytes); unused but sized so the
// fields after it in eventRecord land correctly.
type etwBufferContext struct {
	ProcessorIndex uint16
	LoggerId       uint16
}

// eventRecord mirrors EVENT_RECORD (112 bytes on x64) — the struct a consumer
// callback receives, and the handle passed to TDH to decode the event.
type eventRecord struct {
	EventHeader       eventHeader
	BufferContext     etwBufferContext
	ExtendedDataCount uint16
	UserDataLength    uint16
	ExtendedData      uintptr
	UserData          uintptr
	UserContext       uintptr
}

// propertyDataDescriptor mirrors PROPERTY_DATA_DESCRIPTOR: names one property to
// decode with TDH. PropertyName holds a pointer to the UTF-16 property name.
type propertyDataDescriptor struct {
	PropertyName uint64
	ArrayIndex   uint32
	Reserved     uint32
}

// newTraceProps allocates an EVENT_TRACE_PROPERTIES buffer sized to hold the
// logger name after the struct, pre-filled for a real-time session. The returned
// byte slice backs the struct and must be kept alive across any Call that uses p.
func newTraceProps(name string) ([]byte, *eventTraceProperties) {
	sz := unsafe.Sizeof(eventTraceProperties{})
	total := int(sz) + (len(name)+1)*2 + 8 // +room for the name, +slack
	buf := make([]byte, total)
	p := (*eventTraceProperties)(unsafe.Pointer(&buf[0]))
	p.Wnode.BufferSize = uint32(total)
	p.Wnode.Flags = wnodeFlagTracedGUID
	p.Wnode.ClientContext = 1 // QPC timestamps
	p.LogFileMode = eventTraceRealTimeMode
	p.LoggerNameOffset = uint32(sz)
	return buf, p
}

// stopTraceByName stops a real-time session by name (best effort). It is used
// both to clear a stale session left by a prior crash and to unblock
// ProcessTrace on shutdown. Errors are ignored: a missing session is success.
func stopTraceByName(name string) {
	buf, p := newTraceProps(name)
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return
	}
	procControlTraceW.Call(0, uintptr(unsafe.Pointer(namePtr)),
		uintptr(unsafe.Pointer(p)), eventTraceControlStop)
	runtime.KeepAlive(buf)
	runtime.KeepAlive(namePtr)
}

// consumeETW runs a real-time ETW session named sessionName with provider
// enabled, calling onEvent for every event until ctx is cancelled (or an error
// occurs). onEvent runs on ProcessTrace's thread; it must not block long. The
// session is always torn down before return. Requires Administrator/SYSTEM.
func consumeETW(ctx context.Context, sessionName string, provider windows.GUID, onEvent func(*eventRecord)) error {
	stopTraceByName(sessionName) // clear any stale session from a prior crash

	startBuf, props := newTraceProps(sessionName)
	namePtr, err := windows.UTF16PtrFromString(sessionName)
	if err != nil {
		return err
	}
	var sessionHandle uint64
	r, _, _ := procStartTraceW.Call(uintptr(unsafe.Pointer(&sessionHandle)),
		uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(props)))
	runtime.KeepAlive(startBuf)
	if r != 0 {
		return fmt.Errorf("StartTrace(%s): %w", sessionName, syscall.Errno(r))
	}
	defer stopTraceByName(sessionName)

	g := provider
	r, _, _ = procEnableTraceEx2.Call(uintptr(sessionHandle),
		uintptr(unsafe.Pointer(&g)), eventControlCodeEnableProvid,
		traceLevelVerbose, ^uintptr(0) /*MatchAnyKeyword: all*/, 0, 0, 0)
	if r != 0 {
		return fmt.Errorf("EnableTraceEx2: %w", syscall.Errno(r))
	}

	cb := syscall.NewCallback(func(rec *eventRecord) uintptr {
		defer func() { _ = recover() }() // a bad event must never crash the service
		onEvent(rec)
		return 0
	})

	var logfile eventTraceLogfile
	logfile.LoggerName = namePtr // real-time: consume from the live session, no file
	logfile.ProcessTraceMode = processTraceModeRealTime | processTraceModeEventRecord
	logfile.EventRecordCallback = cb

	traceHandle, _, _ := procOpenTraceW.Call(uintptr(unsafe.Pointer(&logfile)))
	if traceHandle == invalidProcessTraceHandle {
		return fmt.Errorf("OpenTrace(%s): %w", sessionName, windows.GetLastError())
	}
	defer procCloseTrace.Call(traceHandle)

	// ProcessTrace blocks until the session stops; cancelling ctx stops it.
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-stopped:
		}
		stopTraceByName(sessionName)
	}()
	defer close(stopped)

	h := traceHandle
	r, _, _ = procProcessTrace.Call(uintptr(unsafe.Pointer(&h)), 1, 0, 0)
	runtime.KeepAlive(namePtr)
	runtime.KeepAlive(&logfile)
	if ctx.Err() == nil {
		// ProcessTrace should block until ctx cancels the session. Returning
		// while ctx is still live means the session stopped on its own (an
		// error, or it never entered real-time blocking) — surface it rather
		// than silently delivering no events.
		if r != 0 {
			return fmt.Errorf("ProcessTrace: %w", syscall.Errno(r))
		}
		return fmt.Errorf("ProcessTrace(%s) returned early with no error — session not consuming", sessionName)
	}
	return nil
}

// tdhProperty decodes one named property from a decodable event into its raw
// bytes, using the provider's installed manifest via TDH. Returns nil if the
// property is absent or decoding fails.
func tdhProperty(rec *eventRecord, name string) []byte {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil
	}
	desc := propertyDataDescriptor{PropertyName: uint64(uintptr(unsafe.Pointer(namePtr)))}
	var size uint32
	r, _, _ := procTdhGetPropertySize.Call(uintptr(unsafe.Pointer(rec)), 0, 0, 1,
		uintptr(unsafe.Pointer(&desc)), uintptr(unsafe.Pointer(&size)))
	if r != 0 || size == 0 {
		runtime.KeepAlive(namePtr)
		return nil
	}
	buf := make([]byte, size)
	r, _, _ = procTdhGetProperty.Call(uintptr(unsafe.Pointer(rec)), 0, 0, 1,
		uintptr(unsafe.Pointer(&desc)), uintptr(size), uintptr(unsafe.Pointer(&buf[0])))
	runtime.KeepAlive(namePtr)
	if r != 0 {
		return nil
	}
	return buf
}

// traceEventInfo mirrors the fixed head of TRACE_EVENT_INFO (112 bytes on x64);
// the EVENT_PROPERTY_INFO array follows it in the same buffer.
type traceEventInfo struct {
	ProviderGuid          windows.GUID
	EventGuid             windows.GUID
	EventDescriptor       eventDescriptor
	DecodingSource        uint32
	ProviderNameOffset    uint32
	LevelNameOffset       uint32
	ChannelNameOffset     uint32
	KeywordsNameOffset    uint32
	TaskNameOffset        uint32
	OpcodeNameOffset      uint32
	EventMessageOffset    uint32
	ProviderMessageOffset uint32
	BinaryXMLOffset       uint32
	BinaryXMLSize         uint32
	EventNameOffset       uint32
	EventAttributesOffset uint32
	PropertyCount         uint32
	TopLevelPropertyCount uint32
	Flags                 uint32
}

// eventPropertyInfo mirrors EVENT_PROPERTY_INFO (24 bytes); only the fields the
// dump reads (NameOffset, InType) are named precisely, the rest fill the layout.
type eventPropertyInfo struct {
	Flags         uint32
	NameOffset    uint32
	InType        uint16
	OutType       uint16
	MapNameOffset uint32
	Count         uint16
	Length        uint16
	Reserved      uint32
}

// tdhEventProperties returns a "name(in=TYPE) …" listing of an event's top-level
// properties via TdhGetEventInformation — the authoritative field list for this
// exact event instance. Debug use only, to see which properties an event really
// carries (e.g. whether a 32004 variant has MajorFunction).
func tdhEventProperties(rec *eventRecord) string {
	var size uint32
	procTdhGetEventInformation.Call(uintptr(unsafe.Pointer(rec)), 0, 0, 0, uintptr(unsafe.Pointer(&size)))
	if size == 0 {
		return "(no event info)"
	}
	buf := make([]byte, size)
	r, _, _ := procTdhGetEventInformation.Call(uintptr(unsafe.Pointer(rec)), 0, 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r != 0 {
		return fmt.Sprintf("(TdhGetEventInformation err=%d)", r)
	}
	ti := (*traceEventInfo)(unsafe.Pointer(&buf[0]))
	base := unsafe.Sizeof(traceEventInfo{})
	elem := unsafe.Sizeof(eventPropertyInfo{})
	var names []string
	for i := uint32(0); i < ti.TopLevelPropertyCount; i++ {
		off := base + uintptr(i)*elem
		if int(off)+int(elem) > len(buf) {
			break
		}
		pi := (*eventPropertyInfo)(unsafe.Pointer(&buf[off]))
		names = append(names, fmt.Sprintf("%s(in=%d)", utf16StringAtOffset(buf, pi.NameOffset), pi.InType))
	}
	return fmt.Sprintf("ver=%d props=%d: %s", ti.EventDescriptor.Version, ti.TopLevelPropertyCount, strings.Join(names, " "))
}

// utf16StringAtOffset reads a NUL-terminated UTF-16 string at off within buf.
func utf16StringAtOffset(buf []byte, off uint32) string {
	if int(off) >= len(buf) {
		return ""
	}
	var u []uint16
	for i := int(off); i+1 < len(buf); i += 2 {
		c := binary.LittleEndian.Uint16(buf[i:])
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return windows.UTF16ToString(u)
}

// tdhUint32 decodes a 32-bit integer property; ok is false if absent/undersized.
func tdhUint32(rec *eventRecord, name string) (uint32, bool) {
	b := tdhProperty(rec, name)
	if len(b) < 4 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}

// tdhUint8 decodes a small integer property by its low byte. It works whether
// the manifest types the field as UINT8 (1 byte) or a wider integer — the values
// it is used for (an IRP major function) are always < 256. ok is false only if
// the property is absent. SMBClient types MajorFunction as UINT8, which is why a
// UINT32 read of it fails.
func tdhUint8(rec *eventRecord, name string) (uint8, bool) {
	b := tdhProperty(rec, name)
	if len(b) < 1 {
		return 0, false
	}
	return b[0], true
}

// tdhString decodes a UTF-16 string property; ok is false if the property is
// absent. utf16BytesToString (usb_windows.go) handles the trailing NUL.
func tdhString(rec *eventRecord, name string) (string, bool) {
	b := tdhProperty(rec, name)
	if b == nil {
		return "", false
	}
	return utf16BytesToString(b), true
}
