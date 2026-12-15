export const DATA_CHANNEL_LABEL = "golemmus-wire-v1";

export const CHUNK_FLAG_SINGLE = 0x00;
export const CHUNK_FLAG_MULTI = 0x01;
export const CHUNK_HEADER_BYTES = 9;
export const MAX_CHUNK_MESSAGE_BYTES = 16 * 1024;
export const MAX_CHUNK_PAYLOAD_BYTES = MAX_CHUNK_MESSAGE_BYTES - CHUNK_HEADER_BYTES;
export const MAX_REASSEMBLED_FRAME_BYTES = 16 * 1024 * 1024;
const MAX_INFLIGHT_MESSAGES = 64;

/**
 * Encodes a UTF-8 or binary wire frame into one or more DataChannel-sized
 * chunks (each <= 16 KiB), wire-identical to Go pkg/wire/chunk.go.
 */
export function encodeChunks(msgId: number, payload: Uint8Array): Uint8Array[] {
  if (payload.byteLength > MAX_REASSEMBLED_FRAME_BYTES) {
    throw new Error(
      `Frame too large: ${payload.byteLength} > ${MAX_REASSEMBLED_FRAME_BYTES}`
    );
  }
  if (payload.byteLength <= MAX_CHUNK_MESSAGE_BYTES - 1) {
    const out = new Uint8Array(1 + payload.byteLength);
    out[0] = CHUNK_FLAG_SINGLE;
    out.set(payload, 1);
    return [out];
  }

  const total = Math.ceil(payload.byteLength / MAX_CHUNK_PAYLOAD_BYTES);
  if (total > 0xffff) {
    throw new Error(`Chunk count ${total} exceeds uint16`);
  }

  const chunks: Uint8Array[] = [];
  for (let idx = 0; idx < total; idx++) {
    const start = idx * MAX_CHUNK_PAYLOAD_BYTES;
    const end = Math.min(start + MAX_CHUNK_PAYLOAD_BYTES, payload.byteLength);
    const part = payload.subarray(start, end);
    const buf = new Uint8Array(CHUNK_HEADER_BYTES + part.byteLength);
    const view = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
    buf[0] = CHUNK_FLAG_MULTI;
    view.setUint32(1, msgId >>> 0, false);
    view.setUint16(5, idx, false);
    view.setUint16(7, total, false);
    buf.set(part, CHUNK_HEADER_BYTES);
    chunks.push(buf);
  }
  return chunks;
}

interface InflightMsg {
  total: number;
  received: number;
  totalBytes: number;
  parts: Array<Uint8Array | undefined>;
}

/**
 * Reassembles chunked binary DataChannel messages back into complete frames
 * while enforcing the 16 MiB cap.
 */
export class ChunkReassembler {
  private inflight = new Map<number, InflightMsg>();
  private bufferedSize = 0;

  reset(): void {
    this.inflight.clear();
    this.bufferedSize = 0;
  }

  feed(chunk: Uint8Array): Uint8Array | null {
    if (chunk.byteLength === 0) {
      throw new Error("Invalid wire chunk: empty");
    }

    const flag = chunk[0];
    if (flag === CHUNK_FLAG_SINGLE) {
      const payload = chunk.subarray(1);
      if (payload.byteLength > MAX_REASSEMBLED_FRAME_BYTES) {
        throw new Error(`Frame too large: ${payload.byteLength}`);
      }
      return payload.slice();
    }

    if (flag !== CHUNK_FLAG_MULTI) {
      throw new Error(`Invalid wire chunk flag: 0x${flag.toString(16)}`);
    }

    if (chunk.byteLength < CHUNK_HEADER_BYTES) {
      throw new Error("Invalid wire chunk: truncated header");
    }

    const view = new DataView(chunk.buffer, chunk.byteOffset, chunk.byteLength);
    const msgId = view.getUint32(1, false);
    const idx = view.getUint16(5, false);
    const total = view.getUint16(7, false);
    if (total === 0 || idx >= total) {
      throw new Error(`Invalid wire chunk indices: idx=${idx} total=${total}`);
    }

    const part = chunk.subarray(CHUNK_HEADER_BYTES);
    let entry = this.inflight.get(msgId);
    if (!entry) {
      if (this.inflight.size >= MAX_INFLIGHT_MESSAGES) {
        throw new Error("Too many in-flight chunked messages");
      }
      entry = {
        total,
        received: 0,
        totalBytes: 0,
        parts: new Array<Uint8Array | undefined>(total),
      };
      this.inflight.set(msgId, entry);
    } else if (entry.total !== total) {
      this.bufferedSize -= entry.totalBytes;
      this.inflight.delete(msgId);
      throw new Error(`Mismatched chunk total for msg ${msgId}`);
    }

    if (entry.parts[idx] !== undefined) {
      return null; // ignore duplicate
    }

    if (
      entry.totalBytes + part.byteLength > MAX_REASSEMBLED_FRAME_BYTES ||
      this.bufferedSize + part.byteLength > MAX_REASSEMBLED_FRAME_BYTES * 2
    ) {
      this.bufferedSize -= entry.totalBytes;
      this.inflight.delete(msgId);
      throw new Error(`Reassembled frame exceeds ${MAX_REASSEMBLED_FRAME_BYTES} bytes`);
    }

    entry.parts[idx] = part.slice();
    entry.received++;
    entry.totalBytes += part.byteLength;
    this.bufferedSize += part.byteLength;

    if (entry.received < entry.total) {
      return null;
    }

    const assembled = new Uint8Array(entry.totalBytes);
    let offset = 0;
    for (const p of entry.parts) {
      if (p) {
        assembled.set(p, offset);
        offset += p.byteLength;
      }
    }
    this.bufferedSize -= entry.totalBytes;
    this.inflight.delete(msgId);
    return assembled;
  }
}
