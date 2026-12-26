package interactive

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func testScreen(t *testing.T, ctx context.Context, control bool) (*websocket.Conn, net.Conn, <-chan error) {
	t.Helper()
	return testScreenWith(t, ctx, Screen{control: control})
}

func testScreenWith(t *testing.T, ctx context.Context, screen Screen) (*websocket.Conn, net.Conn, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	worker, desktop := net.Pipe()
	screen.Conn = worker
	done := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			err = screen.Relay(ctx, conn)
		}
		done <- err
	}))
	t.Cleanup(func() {
		cancel()
		desktop.Close()
		server.Close()
	})
	if err := desktop.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client.SetReadLimit(64 << 10)
	t.Cleanup(func() { client.CloseNow() })
	return client, desktop, done
}

const (
	rfbInit    = "RFB 003.008\n\x01\x01"
	rfbPixel   = "\x00\x00\x00\x00\x20\x18\x00\x01\x00\xff\x00\xff\x00\xff\x00\x08\x10\x00\x00\x00"
	rfbRequest = "\x03\x01\x00\x00\x00\x00\x05\x00\x03\x00"
	rfbKey     = "\x04\x01\x00\x00\x00\x00\x00\x61"
	rfbPointer = "\x05\x01\x00\x03\x00\x07"
)

func encodings(codes ...int32) string {
	p := []byte{2, 0, 0, byte(len(codes))}
	for _, code := range codes {
		p = binary.BigEndian.AppendUint32(p, uint32(code))
	}
	return string(p)
}

func TestRelayScreenFiltersClientStream(t *testing.T) {
	// Advertise both normal encodings and extensions that could change the
	// packet grammar. Include encoding bytes resembling keyboard input.
	offers := encodings(1, -258, 7, -261, 16, -309, -312, -313, 0x04010000, 0, -26, -254, -223, -224, -239)
	allowed := encodings(1, 7, 16, 0, -26, -254, -223, -224, -239)
	input := rfbInit + rfbPixel + offers + rfbKey + rfbPointer + rfbRequest
	for _, tc := range []struct {
		name      string
		control   bool
		fragments int
	}{
		{"viewer/combined", false, len(input)},
		{"viewer/fragmented", false, 1},
		{"controller/combined", true, len(input)},
		{"controller/fragmented", true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, desktop, _ := testScreen(t, ctx, tc.control)
			for i := 0; i < len(input); i += tc.fragments {
				if err := client.Write(ctx, websocket.MessageBinary, []byte(input[i:min(i+tc.fragments, len(input))])); err != nil {
					t.Fatal(err)
				}
			}
			want := rfbInit + rfbPixel + allowed
			if tc.control {
				want += rfbKey + rfbPointer
			}
			want += rfbRequest
			got := make([]byte, len(want))
			if _, err := io.ReadFull(desktop, got); err != nil || string(got) != want {
				t.Fatalf("desktop received %x, want %x, err %v", got, want, err)
			}
		})
	}
}

func TestRelayScreenRejectsInvalidClientData(t *testing.T) {
	for name, tc := range map[string]struct{ valid, invalid string }{
		"version":                  {"", "RFB 003.003\n"},
		"security":                 {rfbInit[:12], "\x02"},
		"exclusive":                {rfbInit[:13], "\x00"},
		"clipboard":                {rfbInit, "\x06\x00\x00\x00\x00\x00\x00\x01x"},
		"extended key":             {rfbInit, "\xff"},
		"invalid pixel":            {rfbInit, rfbPixel[:4] + "\x18" + rfbPixel[5:]},
		"large encoding count":     {rfbInit, "\x02\x00\xff\xff"},
		"invalid encoding padding": {rfbInit, "\x02\x01\x00\x00"},
		"request overflow":         {rfbInit, "\x03\x01\xff\xff" + rfbRequest[4:]},
		"invalid key":              {rfbInit, "\x04\x02" + rfbKey[2:]},
		"extended pointer":         {rfbInit, "\x05\x80" + rfbPointer[2:]},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, desktop, done := testScreen(t, ctx, true)
			if err := client.Write(ctx, websocket.MessageBinary, []byte(tc.valid+tc.invalid+rfbKey)); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(desktop)
			if err != nil || string(got) != tc.valid {
				t.Fatalf("desktop received %x, want valid prefix %x, err %v", got, tc.valid, err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, errInvalidRFB) {
					t.Fatalf("unexpected error %v", err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestRelayScreenClipboard(t *testing.T) {
	for _, tc := range []struct {
		name    string
		control bool
		prefix  string
		want    string
		allowed bool
	}{
		{"controller", true, rfbInit + rfbKey, rfbInit + rfbKey, true},
		{"viewer", false, rfbInit, rfbInit, false},
		{"no handshake", true, "", "", false},
		{"partial packet", true, rfbInit + rfbPointer[:2], rfbInit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			const request = "paste\nQ &\t🚀"
			screen := Screen{control: tc.control, transfer: func(_ context.Context, _ net.Conn, data []byte) ([]byte, error) {
				if !tc.allowed || string(data) != request {
					t.Error("unexpected clipboard transfer")
				}
				return []byte("pasted"), nil
			}}
			client, desktop, done := testScreenWith(t, ctx, screen)
			if tc.prefix != "" {
				if err := client.Write(ctx, websocket.MessageBinary, []byte(tc.prefix)); err != nil {
					t.Fatal(err)
				}
			}
			if err := client.Write(ctx, websocket.MessageText, []byte(request)); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(tc.want))
			if _, err := io.ReadFull(desktop, got); err != nil || string(got) != tc.want {
				t.Fatalf("invalid RFB prefix, err %v", err)
			}
			if !tc.allowed {
				if err := <-done; !errors.Is(err, errInvalidRFB) {
					t.Fatalf("unexpected error %v", err)
				}
				return
			}
			kind, reply, err := client.Read(ctx)
			if err != nil || kind != websocket.MessageText || string(reply) != "pasted" {
				t.Fatalf("missing clipboard reply: %v", err)
			}
			if err := client.Write(ctx, websocket.MessageBinary, []byte(rfbRequest)); err != nil {
				t.Fatal(err)
			}
			got = make([]byte, len(rfbRequest))
			if _, err := io.ReadFull(desktop, got); err != nil || string(got) != rfbRequest {
				t.Fatal("clipboard text entered the RFB stream")
			}
		})
	}
}

func TestRelayScreenRejectsNonBinaryHandshakeAndOversized(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind websocket.MessageType
		data []byte
	}{
		{"text", websocket.MessageText, []byte(rfbInit)},
		{"empty", websocket.MessageBinary, nil},
		{"oversized", websocket.MessageBinary, append([]byte(rfbInit), make([]byte, 65536)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, desktop, _ := testScreen(t, ctx, true)
			if err := client.Write(ctx, tc.kind, tc.data); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(desktop)
			if err != nil || len(got) != 0 {
				t.Fatalf("unexpected desktop bytes %x, err %v", got, err)
			}
		})
	}
}

func TestRelayScreenStreamsBoundedBinaryChunks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, desktop, _ := testScreen(t, ctx, false)
	want := bytes.Repeat([]byte{0, 255, 1}, 50000)
	go func() { _, _ = desktop.Write(want) }()
	var got []byte
	for len(got) < len(want) {
		kind, data, err := client.Read(ctx)
		if err != nil || kind != websocket.MessageBinary || len(data) == 0 || len(data) > 65536 {
			t.Fatalf("frame type %v, size %d, err %v", kind, len(data), err)
		}
		got = append(got, data...)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("corrupt screen stream")
	}
}

func TestRelayScreenCancelsBlockedConnections(t *testing.T) {
	for name, input := range map[string]string{
		"waiting for input": "", "partial handshake": "RFB", "blocked socket write": rfbInit,
		"partial encoding list": rfbInit + "\x02\x00\x00\x40",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client, desktop, done := testScreen(t, ctx, true)
			if input != "" {
				if err := client.Write(ctx, websocket.MessageBinary, []byte(input)); err != nil {
					t.Fatal(err)
				}
			}
			if len(input) > len(rfbInit) {
				if _, err := io.ReadFull(desktop, make([]byte, len(rfbInit))); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("relay failed to close both directions on cancellation")
			}
		})
	}
}
