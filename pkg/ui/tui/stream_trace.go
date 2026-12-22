package tui

import (
	"encoding/json"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const streamTraceEnvVar = "GOLEMMUS_STREAM_TRACE"

var (
	streamTraceActive atomic.Bool

	streamTraceMu         sync.Mutex
	streamTraceWriter     io.Writer
	streamTraceFile       *os.File
	streamTracePath       string
	streamTraceOpened     bool
	streamTraceLastRecvNs int64
)

func init() {
	if p := os.Getenv(streamTraceEnvVar); p != "" {
		streamTracePath = p
		streamTraceActive.Store(true)
	}
}

func streamTraceEnabled() bool {
	return streamTraceActive.Load()
}

type streamTraceRecvEntry struct {
	Kind  string `json:"kind"`
	TsMs  int64  `json:"ts_ms"`
	Seq   uint64 `json:"seq"`
	Phase string `json:"phase,omitempty"`
	Type  string `json:"type,omitempty"`
	Bytes int    `json:"bytes"`
	GapMs int64  `json:"gap_ms"`
}

type streamTraceUpdateEntry struct {
	Kind      string `json:"kind"`
	TsMs      int64  `json:"ts_ms"`
	Batch     int    `json:"batch"`
	PureDelta bool   `json:"pure_delta"`
	Refresh   bool   `json:"refresh"`
	DurUs     int64  `json:"dur_us"`
}

type streamTraceViewEntry struct {
	Kind  string `json:"kind"`
	TsMs  int64  `json:"ts_ms"`
	DurUs int64  `json:"dur_us"`
	Lines int    `json:"lines"`
}

func streamTraceWriteLocked(entry any) {
	if streamTraceWriter == nil && !streamTraceOpened && streamTracePath != "" {
		streamTraceOpened = true
		f, err := os.OpenFile(streamTracePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			streamTraceActive.Store(false)
			return
		}
		streamTraceFile = f
		streamTraceWriter = f
	}
	if streamTraceWriter == nil {
		return
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')
	_, _ = streamTraceWriter.Write(data)
}

func streamTraceRecv(seq uint64, phase, evType string, bytes int) {
	if !streamTraceEnabled() {
		return
	}
	now := time.Now()
	nowNs := now.UnixNano()
	streamTraceMu.Lock()
	var gapMs int64
	if streamTraceLastRecvNs > 0 && nowNs >= streamTraceLastRecvNs {
		gapMs = (nowNs - streamTraceLastRecvNs) / int64(time.Millisecond)
	}
	streamTraceLastRecvNs = nowNs
	streamTraceWriteLocked(streamTraceRecvEntry{
		Kind:  "recv",
		TsMs:  now.UnixMilli(),
		Seq:   seq,
		Phase: phase,
		Type:  evType,
		Bytes: bytes,
		GapMs: gapMs,
	})
	streamTraceMu.Unlock()
}

func streamTraceUpdate(batch int, pureDelta, refresh bool, dur time.Duration) {
	if !streamTraceEnabled() {
		return
	}
	now := time.Now()
	streamTraceMu.Lock()
	streamTraceWriteLocked(streamTraceUpdateEntry{
		Kind:      "update",
		TsMs:      now.UnixMilli(),
		Batch:     batch,
		PureDelta: pureDelta,
		Refresh:   refresh,
		DurUs:     dur.Microseconds(),
	})
	streamTraceMu.Unlock()
}

func streamTraceView(dur time.Duration, lines int) {
	if !streamTraceEnabled() {
		return
	}
	now := time.Now()
	streamTraceMu.Lock()
	streamTraceWriteLocked(streamTraceViewEntry{
		Kind:  "view",
		TsMs:  now.UnixMilli(),
		DurUs: dur.Microseconds(),
		Lines: lines,
	})
	streamTraceMu.Unlock()
}

// setStreamTraceWriterForTest redirects stream trace output to w (or disables
// tracing when w is nil) and returns a restore function suitable for t.Cleanup.
func setStreamTraceWriterForTest(w io.Writer) func() {
	streamTraceMu.Lock()
	prevActive := streamTraceActive.Load()
	prevWriter := streamTraceWriter
	prevFile := streamTraceFile
	prevPath := streamTracePath
	prevOpened := streamTraceOpened
	prevLastRecv := streamTraceLastRecvNs

	streamTraceWriter = w
	streamTraceFile = nil
	streamTracePath = ""
	streamTraceOpened = w != nil
	streamTraceLastRecvNs = 0
	streamTraceActive.Store(w != nil)
	streamTraceMu.Unlock()

	return func() {
		streamTraceMu.Lock()
		streamTraceWriter = prevWriter
		streamTraceFile = prevFile
		streamTracePath = prevPath
		streamTraceOpened = prevOpened
		streamTraceLastRecvNs = prevLastRecv
		streamTraceActive.Store(prevActive)
		streamTraceMu.Unlock()
	}
}
