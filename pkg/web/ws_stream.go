package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// maxWSMessageBytes caps a single incoming JSON-RPC WebSocket frame.
	maxWSMessageBytes = 16 << 20 // 16 MiB
	defaultWriteWait  = 10 * time.Second
)

// WSStream adapts a *websocket.Conn to io.ReadWriteCloser for hub.Daemon.ServeStream.
// Each WebSocket text message maps to one newline-delimited JSON-RPC frame:
// reads append '\n' if omitted, and writes split on '\n' and send one text
// message per frame.
type WSStream struct {
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	readMu  sync.Mutex
	readBuf []byte

	writeMu       sync.Mutex
	writeBuf      bytes.Buffer
	writeDeadline time.Time

	closeOnce sync.Once
}

// NewWSStream wraps an accepted WebSocket connection as a framed io.ReadWriteCloser.
func NewWSStream(ctx context.Context, conn *websocket.Conn) *WSStream {
	if ctx == nil {
		ctx = context.Background()
	}
	conn.SetReadLimit(maxWSMessageBytes)
	streamCtx, cancel := context.WithCancel(ctx)
	return &WSStream{
		conn:   conn,
		ctx:    streamCtx,
		cancel: cancel,
	}
}

// Read returns bytes from incoming WebSocket frames, ensuring each frame ends
// with a newline delimiter as expected by the hub's JSON-lines reader.
func (s *WSStream) Read(p []byte) (int, error) {
	s.readMu.Lock()
	defer s.readMu.Unlock()

	for len(s.readBuf) == 0 {
		_, data, err := s.conn.Read(s.ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure ||
				websocket.CloseStatus(err) == websocket.StatusGoingAway ||
				errors.Is(err, context.Canceled) {
				return 0, io.EOF
			}
			return 0, err
		}
		if len(data) == 0 {
			continue
		}
		if data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		s.readBuf = data
	}

	n := copy(p, s.readBuf)
	s.readBuf = s.readBuf[n:]
	return n, nil
}

// Write buffers bytes and flushes each newline-delimited JSON-RPC frame as a
// single WebSocket text message.
func (s *WSStream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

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
		// Copy frame bytes before advancing the buffer.
		payload := append([]byte(nil), frame...)
		s.writeBuf.Next(idx + 1)
		if len(payload) == 0 {
			continue
		}
		if err := s.writeMessageLocked(payload); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (s *WSStream) writeMessageLocked(payload []byte) error {
	var (
		wctx   context.Context
		cancel context.CancelFunc
	)
	if !s.writeDeadline.IsZero() {
		wctx, cancel = context.WithDeadline(s.ctx, s.writeDeadline)
	} else {
		wctx, cancel = context.WithTimeout(s.ctx, defaultWriteWait)
	}
	defer cancel()
	return s.conn.Write(wctx, websocket.MessageText, payload)
}

// SetWriteDeadline sets the deadline for subsequent Write calls, matching the
// hub connection writer's writeDeadliner interface.
func (s *WSStream) SetWriteDeadline(t time.Time) error {
	s.writeMu.Lock()
	s.writeDeadline = t
	s.writeMu.Unlock()
	return nil
}

// Close attempts a graceful WebSocket close handshake so any recently written
// error or response frame (such as an auth failure) is flushed to the peer
// before teardown, falling back to CloseNow if the graceful close fails or
// times out. The stream context is cancelled afterwards to unblock any reader.
func (s *WSStream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		done := make(chan error, 1)
		go func() {
			done <- s.conn.Close(websocket.StatusNormalClosure, "")
		}()
		select {
		case closeErr := <-done:
			if closeErr != nil {
				err = s.conn.CloseNow()
			}
		case <-time.After(250 * time.Millisecond):
			err = s.conn.CloseNow()
		}
		s.cancel()
	})
	return err
}
