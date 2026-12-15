package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
)

const (
	// DataChannelLabel is the ordered, reliable WebRTC DataChannel label used
	// to carry chunked pkg/wire JSON-RPC frames.
	DataChannelLabel = "golemmus-wire-v1"

	// ChunkFlagSingle marks a complete single-message frame: [0x00][payload].
	ChunkFlagSingle byte = 0x00
	// ChunkFlagMulti marks one fragment of a multi-chunk frame:
	// [0x01][uint32BE msgID][uint16BE idx][uint16BE total][payload].
	ChunkFlagMulti byte = 0x01

	// ChunkHeaderBytes is the header size for ChunkFlagMulti frames.
	ChunkHeaderBytes = 9
	// MaxChunkMessageBytes is the maximum SCTP DataChannel message size (16 KiB).
	MaxChunkMessageBytes = 16 * 1024
	// MaxChunkPayloadBytes is the max payload per multi-chunk fragment.
	MaxChunkPayloadBytes = MaxChunkMessageBytes - ChunkHeaderBytes
	// MaxReassembledFrameBytes caps a single reassembled frame (16 MiB).
	MaxReassembledFrameBytes = 16 * 1024 * 1024
	// maxInflightChunkMessages bounds concurrent incomplete messages.
	maxInflightChunkMessages = 64
)

var (
	ErrFrameTooLarge = errors.New("wire chunk frame exceeds maximum size")
	ErrInvalidChunk  = errors.New("invalid wire chunk envelope")
)

// EncodeChunks splits payload into one or more DataChannel-sized chunks
// (each <= MaxChunkMessageBytes).
func EncodeChunks(msgID uint32, payload []byte) ([][]byte, error) {
	if len(payload) > MaxReassembledFrameBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(payload), MaxReassembledFrameBytes)
	}
	if len(payload) <= MaxChunkMessageBytes-1 {
		out := make([]byte, 1+len(payload))
		out[0] = ChunkFlagSingle
		copy(out[1:], payload)
		return [][]byte{out}, nil
	}

	total := (len(payload) + MaxChunkPayloadBytes - 1) / MaxChunkPayloadBytes
	if total > 0xFFFF {
		return nil, fmt.Errorf("%w: chunk count %d exceeds uint16", ErrFrameTooLarge, total)
	}

	chunks := make([][]byte, 0, total)
	for idx := 0; idx < total; idx++ {
		start := idx * MaxChunkPayloadBytes
		end := start + MaxChunkPayloadBytes
		if end > len(payload) {
			end = len(payload)
		}
		part := payload[start:end]
		buf := make([]byte, ChunkHeaderBytes+len(part))
		buf[0] = ChunkFlagMulti
		binary.BigEndian.PutUint32(buf[1:5], msgID)
		binary.BigEndian.PutUint16(buf[5:7], uint16(idx))
		binary.BigEndian.PutUint16(buf[7:9], uint16(total))
		copy(buf[ChunkHeaderBytes:], part)
		chunks = append(chunks, buf)
	}
	return chunks, nil
}

type inflightChunkMsg struct {
	total      uint16
	received   int
	totalBytes int
	parts      [][]byte
}

// ChunkReassembler reassembles chunked DataChannel messages back into complete
// wire frames while enforcing MaxReassembledFrameBytes.
type ChunkReassembler struct {
	mu           sync.Mutex
	inflight     map[uint32]*inflightChunkMsg
	bufferedSize int
}

// NewChunkReassembler creates an empty reassembler.
func NewChunkReassembler() *ChunkReassembler {
	return &ChunkReassembler{
		inflight: make(map[uint32]*inflightChunkMsg),
	}
}

// Reset discards all incomplete in-flight messages (called on channel close).
func (r *ChunkReassembler) Reset() {
	r.mu.Lock()
	r.inflight = make(map[uint32]*inflightChunkMsg)
	r.bufferedSize = 0
	r.mu.Unlock()
}

// Feed ingests one DataChannel message. When a complete frame is assembled, it
// returns (frame, true, nil). Incomplete fragments return (nil, false, nil).
func (r *ChunkReassembler) Feed(chunk []byte) ([]byte, bool, error) {
	if len(chunk) == 0 {
		return nil, false, fmt.Errorf("%w: empty chunk", ErrInvalidChunk)
	}

	switch chunk[0] {
	case ChunkFlagSingle:
		payload := chunk[1:]
		if len(payload) > MaxReassembledFrameBytes {
			return nil, false, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(payload), MaxReassembledFrameBytes)
		}
		out := make([]byte, len(payload))
		copy(out, payload)
		return out, true, nil

	case ChunkFlagMulti:
		if len(chunk) < ChunkHeaderBytes {
			return nil, false, fmt.Errorf("%w: truncated multi-chunk header", ErrInvalidChunk)
		}
		msgID := binary.BigEndian.Uint32(chunk[1:5])
		idx := binary.BigEndian.Uint16(chunk[5:7])
		total := binary.BigEndian.Uint16(chunk[7:9])
		if total == 0 || idx >= total {
			return nil, false, fmt.Errorf("%w: invalid idx=%d total=%d", ErrInvalidChunk, idx, total)
		}
		part := chunk[ChunkHeaderBytes:]

		r.mu.Lock()
		defer r.mu.Unlock()

		entry, exists := r.inflight[msgID]
		if !exists {
			if len(r.inflight) >= maxInflightChunkMessages {
				return nil, false, fmt.Errorf("%w: too many in-flight messages", ErrFrameTooLarge)
			}
			entry = &inflightChunkMsg{
				total: total,
				parts: make([][]byte, total),
			}
			r.inflight[msgID] = entry
		} else if entry.total != total {
			r.bufferedSize -= entry.totalBytes
			delete(r.inflight, msgID)
			return nil, false, fmt.Errorf("%w: mismatched total for msg %d", ErrInvalidChunk, msgID)
		}

		if entry.parts[idx] != nil {
			// Ignore exact duplicate index without double-counting.
			return nil, false, nil
		}

		if entry.totalBytes+len(part) > MaxReassembledFrameBytes || r.bufferedSize+len(part) > MaxReassembledFrameBytes*2 {
			r.bufferedSize -= entry.totalBytes
			delete(r.inflight, msgID)
			return nil, false, fmt.Errorf("%w: reassembled frame exceeds %d bytes", ErrFrameTooLarge, MaxReassembledFrameBytes)
		}

		copied := make([]byte, len(part))
		copy(copied, part)
		entry.parts[idx] = copied
		entry.received++
		entry.totalBytes += len(part)
		r.bufferedSize += len(part)

		if entry.received < int(entry.total) {
			return nil, false, nil
		}

		assembled := make([]byte, 0, entry.totalBytes)
		for _, p := range entry.parts {
			assembled = append(assembled, p...)
		}
		r.bufferedSize -= entry.totalBytes
		delete(r.inflight, msgID)
		return assembled, true, nil

	default:
		return nil, false, fmt.Errorf("%w: unknown flag 0x%02x", ErrInvalidChunk, chunk[0])
	}
}
