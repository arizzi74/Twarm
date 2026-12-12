package codexadapter

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/coder/websocket"
)

// TranscriptSource is a disposable read-only attachment to an already-owned
// native runtime. It owns only its connection: Close never kills a process,
// deletes a socket, resumes a thread, or changes the durable observer.
type TranscriptSource struct{ client *Client }

func OpenTranscriptSource(ctx context.Context, socket string) (*TranscriptSource, error) {
	return OpenProjectedTranscriptSource(ctx, socket, nil)
}

// OpenProjectedTranscriptSource reads the native response one item at a time
// on a disposable read-only connection. A nil projection retains the original
// small-frame transport. The observer and interactive clients never use this
// reader. The callback must not retain the input buffer.
func OpenProjectedTranscriptSource(ctx context.Context, socket string, project TranscriptProjection) (*TranscriptSource, error) {
	if !filepath.IsAbs(socket) {
		return nil, errors.New("transcript source requires the protected local runtime socket")
	}
	transport := &http.Transport{Proxy: nil, ForceAttemptHTTP2: false, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	ws, _, err := websocket.Dial(ctx, "ws://codex.local/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil, err
	}
	read := ws.Read
	if project == nil {
		ws.SetReadLimit(maxJSONRPCMessageBytes)
	} else {
		ws.SetReadLimit(maxTranscriptSourceBytes)
		read = func(ctx context.Context) (websocket.MessageType, []byte, error) {
			kind, reader, err := ws.Reader(ctx)
			if err != nil {
				return kind, nil, err
			}
			data, err := projectTranscriptFrame(reader, project)
			return kind, data, err
		}
	}
	bridge := newJSONLWSBridgeReader(ws, read)
	client := New(bridge.transport(bridge.Close), Config{ClientInfo: ClientInfo{Name: "telegramgw_transcript"}, RequestTimeout: 15 * time.Second})
	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return &TranscriptSource{client: client}, nil
}

func (s *TranscriptSource) ReadPage(ctx context.Context, thread, cursor, direction string) (TranscriptTurnPage, error) {
	return s.client.ReadTranscriptTurnPage(ctx, thread, cursor, direction, true)
}

func (s *TranscriptSource) Close() error { return s.client.Close() }
