package web

import (
	"bytes"
	"io"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4"
	"github.com/yookoala/golemmus/pkg/wire"
)

const (
	dcReadQueueSize    = 256
	dcHighWaterBytes   = 256 * 1024
	dcLowWaterBytes    = 64 * 1024
)

// DCStream adapts an ordered, reliable *webrtc.DataChannel (using pkg/wire
// 16KB chunking) to io.ReadWriteCloser for hub.Daemon.ServeStream.
type DCStream struct {
	dc          *webrtc.DataChannel
	onClose     func()
	reassembler *wire.ChunkReassembler

	inCh    chan []byte
	done    chan struct{}
	lowCh   chan struct{}
	nextMsg atomic.Uint32

	readMu  sync.Mutex
	readBuf []byte

	writeMu  sync.Mutex
	writeBuf bytes.Buffer

	closeOnce sync.Once
}

// NewDCStream wraps dc with 16KB chunking/reassembly into an io.ReadWriteCloser.
// Callers must attach dc handlers before dc opens (e.g. inside OnDataChannel).
func NewDCStream(dc *webrtc.DataChannel, onClose func()) *DCStream {
	s := &DCStream{
		dc:          dc,
		onClose:     onClose,
		reassembler: wire.NewChunkReassembler(),
		inCh:        make(chan []byte, dcReadQueueSize),
		done:        make(chan struct{}),
		lowCh:       make(chan struct{}, 1),
	}

	dc.SetBufferedAmountLowThreshold(dcLowWaterBytes)
	dc.OnBufferedAmountLow(func() {
		select {
		case s.lowCh <- struct{}{}:
		default:
		}
	})

	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		frame, complete, err := s.reassembler.Feed(msg.Data)
		if err != nil {
			_ = s.Close()
			return
		}
		if !complete || len(frame) == 0 {
			return
		}
		if frame[len(frame)-1] != '\n' {
			frame = append(frame, '\n')
		}
		select {
		case s.inCh <- frame:
		case <-s.done:
		}
	})

	dc.OnClose(func() {
		_ = s.Close()
	})

	return s
}

// Read returns reassembled newline-delimited wire frames.
func (s *DCStream) Read(p []byte) (int, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()

	for len(s.readBuf) == 0 {
		select {
		case frame := <-s.inCh:
			s.readBuf = frame
		case <-s.done:
			return 0, io.EOF
		}
	}

	n := copy(p, s.readBuf)
	s.readBuf = s.readBuf[n:]
	return n, nil
}

// Write buffers bytes, splits on '\n', and sends each JSON-RPC frame in <=16KB chunks.
func (s *DCStream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	select {
	case <-s.done:
		return 0, io.ErrClosedPipe
	default:
	}

	if len(p) == 0 {
		return 0, nil
	}
	s.writeBuf.Write(p)

	for {
		buf := s.writeBuf.Bytes()
		idx := bytes.IndexByte(buf, '\n')
		if idx < 0 {
			break
		}
		frame := bytes.TrimSuffix(buf[:idx], []byte{'\r'})
		payload := append([]byte(nil), frame...)
		s.writeBuf.Next(idx + 1)
		if len(payload) == 0 {
			continue
		}
		if err := s.sendFrameLocked(payload); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *DCStream) sendFrameLocked(payload []byte) error {
	msgID := s.nextMsg.Add(1)
	chunks, err := wire.EncodeChunks(msgID, payload)
	if err != nil {
		return err
	}
	for _, chunk := range chunks {
		for s.dc.BufferedAmount() > dcHighWaterBytes {
			select {
			case <-s.lowCh:
			case <-s.done:
				return io.ErrClosedPipe
			}
		}
		if err := s.dc.Send(chunk); err != nil {
			return err
		}
	}
	return nil
}

// Close closes the DataChannel, resets reassembly state, unblocks Read/Write,
// and invokes the optional onClose callback (e.g. closing the PeerConnection).
func (s *DCStream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		s.reassembler.Reset()
		err = s.dc.Close()
		if s.onClose != nil {
			s.onClose()
		}
	})
	return err
}
