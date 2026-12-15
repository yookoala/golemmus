import { describe, expect, it } from "vitest";
import {
  CHUNK_FLAG_MULTI,
  CHUNK_HEADER_BYTES,
  ChunkReassembler,
  MAX_CHUNK_MESSAGE_BYTES,
  MAX_CHUNK_PAYLOAD_BYTES,
  MAX_REASSEMBLED_FRAME_BYTES,
  encodeChunks,
} from "./chunk";

function expectBytesEqual(actual: Uint8Array, expected: Uint8Array): void {
  expect(actual.byteLength).toBe(expected.byteLength);
  for (let i = 0; i < expected.byteLength; i++) {
    if (actual[i] !== expected[i]) {
      throw new Error(`byte mismatch at offset ${i}: got ${actual[i]}, want ${expected[i]}`);
    }
  }
}

describe("DataChannel chunking & reassembly", () => {
  it("round-trips boundary sizes including >1MB frames", () => {
    const sizes = [
      0,
      1,
      MAX_CHUNK_MESSAGE_BYTES - 1,
      MAX_CHUNK_MESSAGE_BYTES,
      MAX_CHUNK_PAYLOAD_BYTES,
      MAX_CHUNK_PAYLOAD_BYTES + 1,
      1024 * 1024 + 519,
    ];
    const reassembler = new ChunkReassembler();

    sizes.forEach((size, idx) => {
      const payload = new Uint8Array(size);
      for (let i = 0; i < size; i++) {
        payload[i] = (i * 29 + idx) & 0xff;
      }

      const chunks = encodeChunks(idx + 1, payload);
      for (const c of chunks) {
        expect(c.byteLength).toBeLessThanOrEqual(MAX_CHUNK_MESSAGE_BYTES);
      }

      let out: Uint8Array | null = null;
      for (const c of chunks) {
        out = reassembler.feed(c);
      }
      expect(out).not.toBeNull();
      expectBytesEqual(out!, payload);
    });
  });

  it("rejects oversized and malformed chunks", () => {
    expect(() => encodeChunks(1, new Uint8Array(MAX_REASSEMBLED_FRAME_BYTES + 1))).toThrow(
      /too large/i
    );

    const r = new ChunkReassembler();
    expect(() => r.feed(new Uint8Array(0))).toThrow(/empty/i);
    expect(() => r.feed(new Uint8Array([0x77, 0x01]))).toThrow(/flag/i);
    expect(() => r.feed(new Uint8Array([CHUNK_FLAG_MULTI, 0, 0]))).toThrow(/truncated/i);

    // Oversized multi-chunk stream (>16MB)
    const part = new Uint8Array(CHUNK_HEADER_BYTES + MAX_CHUNK_PAYLOAD_BYTES);
    const view = new DataView(part.buffer);
    part[0] = CHUNK_FLAG_MULTI;
    view.setUint32(1, 55, false);
    view.setUint16(7, 1200, false);

    let threw = false;
    for (let i = 0; i < 1200; i++) {
      view.setUint16(5, i, false);
      try {
        r.feed(part);
      } catch {
        threw = true;
        break;
      }
    }
    expect(threw).toBe(true);
    r.reset();
  });
});
