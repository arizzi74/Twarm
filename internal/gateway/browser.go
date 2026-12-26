package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/protocol"
	"github.com/iaia/telegramgw/internal/registry"
)

type browserChannel struct {
	conn    chan *websocket.Conn
	claimed bool // guarded by Hub.mu
}

func newBrowserChannel() *browserChannel {
	return &browserChannel{conn: make(chan *websocket.Conn)}
}

func (h *Hub) OpenBrowser(ctx context.Context, session registry.AdminSession, request protocol.BrowserRequest) (*WebUIStream, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	return h.openWebUI(ctx, session, "browser_open", data)
}

func (s *WebUIStream) BrowserChannel() <-chan *websocket.Conn {
	if s.screen == nil {
		return nil
	}
	return s.screen.conn
}

// Only the currently enrolled peer that received this single-use request
// can attach. A screen socket neither replaces the worker nor accepts RPCs.
func (h *Hub) serveBrowserChannel(w http.ResponseWriter, r *http.Request, worker uuid.UUID, id string) {
	h.mu.Lock()
	s := h.webuis[id]
	if s == nil || s.screen == nil || s.screen.claimed || s.peer != h.peers[worker.String()] || s.ctx.Err() != nil {
		h.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	s.screen.claimed = true
	h.mu.Unlock()
	if err := s.Check(r.Context()); err != nil {
		http.NotFound(w, r)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(128 << 10)
	select {
	case s.screen.conn <- conn:
	case <-s.Done():
		return
	case <-r.Context().Done():
		return
	}
	// The authenticated viewer handler owns both directions until detach.
	select {
	case <-s.Done():
	case <-r.Context().Done():
	}
}

// NotifyBrowserLimit applies an admission change even if all viewers have
// detached. A reconnect also receives the saved value in hello_ack.
func (h *Hub) NotifyBrowserLimit(id uuid.UUID, limit int) {
	h.mu.RLock()
	p := h.peers[id.String()]
	h.mu.RUnlock()
	if p == nil || !p.supportsInteractiveBrowser {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, 3*time.Second)
	defer cancel()
	if err := p.send(ctx, "worker_browser_limit", protocol.WorkerBrowserLimit{WorkerID: id.String(), Limit: limit}); err != nil && p.ctx.Err() == nil {
		h.log.Warn("browser limit saved but could not notify worker", "worker_id", id)
	}
}
