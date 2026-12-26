package interactive

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	rfbFrameLimit   = 64 << 10
	rfbMaxEncodings = 64
	rfbTimeout      = 10 * time.Second
)

var errInvalidRFB = errors.New("invalid or unsupported browser screen message")

// A Screen is paired with exactly one viewer lease. Only its controller gets
// a clipboard handler bound to this display's private X11 credentials.
type Screen struct {
	net.Conn
	control  bool
	transfer func(context.Context, net.Conn, []byte) ([]byte, error)
}

// Relay owns both connections. The gateway authorizes a particular
// viewer, but the worker enforces read-only access on the actual RFB stream.
// Server data flows in bounded chunks without buffering an entire screen.
func (s Screen) Relay(ctx context.Context, ws *websocket.Conn) error {
	ctx, cancel := context.WithCancel(ctx)
	ws.SetReadLimit(rfbFrameLimit)
	ended := make(chan error, 2)
	var group sync.WaitGroup
	group.Go(func() { ended <- s.readClient(ctx, ws) })
	group.Go(func() { ended <- writeRFBScreen(ctx, ws, s.Conn) })
	var err error
	select {
	case err = <-ended:
	case <-ctx.Done():
		err = ctx.Err()
	}
	cancel()
	_ = s.Close()
	_ = ws.CloseNow()
	group.Wait()
	return err
}

func writeRFBScreen(ctx context.Context, ws *websocket.Conn, socket net.Conn) error {
	buf := make([]byte, rfbFrameLimit)
	for {
		n, readErr := socket.Read(buf)
		if n > 0 {
			writeCtx, cancel := context.WithTimeout(ctx, rfbTimeout)
			err := ws.Write(writeCtx, websocket.MessageBinary, buf[:n])
			cancel()
			if err != nil {
				return err
			}
		}
		if readErr != nil {
			return readErr
		}
	}
}

// WebSocket message boundaries have no significance to RFB. Consume exactly
// the requested bytes, keeping the rest for the next field or packet.
type rfbInput struct {
	ws      *websocket.Conn
	pending []byte
}

func (in *rfbInput) read(ctx context.Context, dst []byte) error {
	for len(dst) > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(in.pending) == 0 {
			kind, data, err := in.ws.Read(ctx)
			if err != nil {
				return err
			}
			if kind != websocket.MessageBinary || len(data) == 0 {
				return errInvalidRFB
			}
			in.pending = data
		}
		n := copy(dst, in.pending)
		dst, in.pending = dst[n:], in.pending[n:]
	}
	return nil
}

func writeRFBPacket(socket net.Conn, p []byte) error {
	if err := socket.SetWriteDeadline(time.Now().Add(rfbTimeout)); err != nil {
		return err
	}
	n, err := socket.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

func (s Screen) readClient(ctx context.Context, ws *websocket.Conn) error {
	in := rfbInput{ws: ws}
	socket := s.Conn
	var buf [4 + 4*rfbMaxEncodings]byte
	// The private Unix socket offers RFB 3.8 None. Requiring shared=1
	// prevents a reconnect or a second viewer from evicting other clients.
	initCtx, done := context.WithTimeout(ctx, rfbTimeout)
	defer done()
	for _, expected := range []string{"RFB 003.008\n", "\x01", "\x01"} {
		p := buf[:len(expected)]
		if err := in.read(initCtx, p); err != nil {
			return err
		}
		if string(p) != expected {
			return errInvalidRFB
		}
		if err := writeRFBPacket(socket, p); err != nil {
			return err
		}
	}
	done()
	for {
		// A static display might need no updates for minutes. Once the first
		// byte arrives, limit the entire remaining packet to one deadline.
		if len(in.pending) == 0 {
			kind, data, err := ws.Read(ctx)
			if err != nil {
				return err
			}
			if len(data) == 0 {
				return errInvalidRFB
			}
			// Only between complete packets, after the handshake. A paste
			// and its shortcut must never interleave with other user input.
			if kind == websocket.MessageText {
				if !s.control || s.transfer == nil {
					return errInvalidRFB
				}
				reply, err := s.transfer(ctx, socket, data)
				clear(data)
				if err != nil {
					return err
				}
				writeCtx, done := context.WithTimeout(ctx, rfbTimeout)
				err = ws.Write(writeCtx, websocket.MessageText, reply)
				done()
				if err != nil {
					return err
				}
				continue
			}
			in.pending = data
		}
		buf[0], in.pending = in.pending[0], in.pending[1:]
		packetCtx, cancel := context.WithTimeout(ctx, rfbTimeout)
		p, err := in.packet(packetCtx, buf[:], s.control)
		cancel()
		if err != nil {
			return err
		}
		if len(p) > 0 {
			if err := writeRFBPacket(socket, p); err != nil {
				return err
			}
		}
	}
}

// RFC 6143 section 7.5. Accept only the messages emitted by the bundled
// noVNC viewer. Never pass through unknown or ambiguous packet lengths.
func (in *rfbInput) packet(ctx context.Context, buf []byte, control bool) ([]byte, error) {
	var size int
	switch buf[0] {
	case 0:
		size = 20 // SetPixelFormat
	case 2:
		size = 4 // SetEncodings header
	case 3:
		size = 10 // FramebufferUpdateRequest
	case 4:
		size = 8 // KeyEvent
	case 5:
		size = 6 // PointerEvent
	default:
		return nil, errInvalidRFB
	}
	if err := in.read(ctx, buf[1:size]); err != nil {
		return nil, err
	}
	u16 := binary.BigEndian.Uint16
	switch buf[0] {
	case 0:
		// 32-bit little-endian, depth 24, true colour, RGB shifts 0/8/16.
		if !bytes.Equal(buf[:size], []byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 0, 8, 16, 0, 0, 0}) {
			return nil, errInvalidRFB
		}
	case 2:
		count := int(u16(buf[2:4]))
		if buf[1] != 0 || count > rfbMaxEncodings {
			return nil, errInvalidRFB
		}
		if err := in.read(ctx, buf[4:4+4*count]); err != nil {
			return nil, err
		}
		// Rewrite the list, omitting extensions that alter the client packet
		// grammar (extended keys, pointers, clipboard, fences, etc.).
		for offset := 4; offset < 4+4*count; offset += 4 {
			code := int32(binary.BigEndian.Uint32(buf[offset:]))
			switch {
			case code == 0 || code == 1 || code == 2 || code == 5 || code == 6 || code == 7 || code == 16,
				code == -223 || code == -224 || code == -239,             // size, last rect, cursor
				code >= -32 && code <= -23, code >= -256 && code <= -247: // image quality and compression
				copy(buf[size:size+4], buf[offset:offset+4])
				size += 4
			}
		}
		binary.BigEndian.PutUint16(buf[2:4], uint16((size-4)/4))
	case 3:
		x, y, w, h := int(u16(buf[2:4])), int(u16(buf[4:6])), int(u16(buf[6:8])), int(u16(buf[8:10]))
		if buf[1] > 1 || w == 0 || h == 0 || x+w > 8192 || y+h > 8192 {
			return nil, errInvalidRFB
		}
	case 4:
		if buf[1] > 1 || u16(buf[2:4]) != 0 {
			return nil, errInvalidRFB
		}
		if !control {
			return nil, nil
		}
	case 5:
		if buf[1]&0x80 != 0 || u16(buf[2:4]) >= 8192 || u16(buf[4:6]) >= 8192 {
			return nil, errInvalidRFB
		}
		if !control {
			return nil, nil
		}
	}
	return buf[:size], nil
}
