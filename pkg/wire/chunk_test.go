package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestChunkEncodeDecodeBoundaries(t *testing.T) {
	sizes := []int{
		0,
		1,
		100,
		MaxChunkMessageBytes - 1, // exact max single-chunk payload
		MaxChunkMessageBytes,     // first multi-chunk payload
		MaxChunkPayloadBytes,
		MaxChunkPayloadBytes + 1,
		MaxChunkPayloadBytes*2 - 1,
		MaxChunkPayloadBytes * 2,
		2*1024*1024 + 137, // >2MB payload (e.g. large transcript_tail)
	}

	reassembler := NewChunkReassembler()
	for i, size := range sizes {
		payload := make([]byte, size)
		for j := range payload {
			payload[j] = byte((j*31 + i) & 0xff)
		}

		chunks, err := EncodeChunks(uint32(i+1), payload)
		if err != nil {
			t.Fatalf("size=%d EncodeChunks error: %v", size, err)
		}
		for cIdx, c := range chunks {
			if len(c) > MaxChunkMessageBytes {
				t.Fatalf("size=%d chunk[%d] len=%d exceeds MaxChunkMessageBytes=%d", size, cIdx, len(c), MaxChunkMessageBytes)
			}
		}

		var got []byte
		var complete bool
		for _, c := range chunks {
			got, complete, err = reassembler.Feed(c)
			if err != nil {
				t.Fatalf("size=%d Feed error: %v", size, err)
			}
		}
		if !complete {
			t.Fatalf("size=%d expected complete frame after %d chunks", size, len(chunks))
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("size=%d round-trip payload mismatch", size)
		}
	}
}

func TestChunkRejectsOversizedAndMalformed(t *testing.T) {
	oversized := make([]byte, MaxReassembledFrameBytes+1)
	if _, err := EncodeChunks(1, oversized); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("EncodeChunks oversized err = %v, want ErrFrameTooLarge", err)
	}

	r := NewChunkReassembler()

	if _, _, err := r.Feed(nil); !errors.Is(err, ErrInvalidChunk) {
		t.Fatalf("empty chunk err = %v, want ErrInvalidChunk", err)
	}
	if _, _, err := r.Feed([]byte{0x99, 0x01}); !errors.Is(err, ErrInvalidChunk) {
		t.Fatalf("unknown flag err = %v, want ErrInvalidChunk", err)
	}
	if _, _, err := r.Feed([]byte{ChunkFlagMulti, 0, 0, 0}); !errors.Is(err, ErrInvalidChunk) {
		t.Fatalf("truncated header err = %v, want ErrInvalidChunk", err)
	}

	// idx >= total
	badIdx := make([]byte, ChunkHeaderBytes+4)
	badIdx[0] = ChunkFlagMulti
	binary.BigEndian.PutUint32(badIdx[1:5], 42)
	binary.BigEndian.PutUint16(badIdx[5:7], 2)
	binary.BigEndian.PutUint16(badIdx[7:9], 2)
	if _, _, err := r.Feed(badIdx); !errors.Is(err, ErrInvalidChunk) {
		t.Fatalf("idx>=total err = %v, want ErrInvalidChunk", err)
	}

	// Malformed oversized multi-chunk stream exceeding MaxReassembledFrameBytes
	bigPart := make([]byte, ChunkHeaderBytes+MaxChunkPayloadBytes)
	bigPart[0] = ChunkFlagMulti
	binary.BigEndian.PutUint32(bigPart[1:5], 99)
	binary.BigEndian.PutUint16(bigPart[7:9], 1200)
	var hitLimit bool
	for idx := uint16(0); idx < 1200; idx++ {
		binary.BigEndian.PutUint16(bigPart[5:7], idx)
		_, _, err := r.Feed(bigPart)
		if errors.Is(err, ErrFrameTooLarge) {
			hitLimit = true
			break
		}
		if err != nil {
			t.Fatalf("unexpected error at idx=%d: %v", idx, err)
		}
	}
	if !hitLimit {
		t.Fatal("expected reassembler to reject >16MB multi-chunk stream with ErrFrameTooLarge")
	}

	r.Reset()
}
