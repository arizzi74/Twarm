package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/interactive"
	"github.com/iaia/telegramgw/internal/protocol"
)

func browserTarget(runtime protocol.Runtime, session protocol.Session) interactive.Target {
	return interactive.Target{SessionID: session.ID, RuntimeID: runtime.ID, ProfileID: runtime.ProfileID, ThreadID: session.ThreadID, Generation: runtime.Generation, CWD: session.CWD}
}

func (a *Agent) browserTargetCurrent(ctx context.Context, t interactive.Target) bool {
	_, runtime, ok := a.manager.Client(t.RuntimeID)
	if !ok || runtime.Generation != t.Generation || runtime.State != "running" {
		return false
	}
	sessions, err := a.store.ListSessionsContext(ctx, runtime.ID)
	if err != nil {
		return false
	}
	for _, session := range sessions {
		if session.ID == t.SessionID && session.WorkerID == a.cfg.WorkerID && !session.Deleted && !session.Archived && browserTarget(runtime, session) == t {
			_, err := auth.CanonicalWorkspace(session.CWD, a.cfg.AllowedWorkspaceRoots)
			return err == nil
		}
	}
	return false
}

func (a *Agent) browserCommand(t interactive.Target, q protocol.BrowserRequest) protocol.BrowserStatus {
	a.updateMu.RLock()
	defer a.updateMu.RUnlock()
	if q.Action == "start" || q.Action == "install" || q.Action == "configure" || q.Action == "save_state" || q.Action == "clear_state" {
		if a.update != nil {
			return protocol.BrowserStatus{State: "error", Message: "Worker maintenance is running. Please retry after the update."}
		}
		for _, job := range a.archiveAdmissions {
			if job.ThreadID == t.ThreadID {
				return protocol.BrowserStatus{State: "error", Message: "The session is being archived."}
			}
		}
	}
	return a.manager.browsers.Command(t, q)
}

func (p *webUIRelays) closeBrowser(f protocol.WebUIFrame) bool {
	p.mu.Lock()
	cancel := p.browsers[f.ID]
	p.mu.Unlock()
	if cancel == nil {
		return false
	}
	// RFB input is never accepted on the JSON relay.
	cancel()
	if f.Action != "close" {
		p.fail(f.ID, "Unexpected browser input.")
	}
	return true
}

func (p *webUIRelays) openBrowser(f protocol.WebUIFrame) {
	q, err := protocol.DecodeBrowserRequest(f.Data)
	if err != nil || p.c.browsers == nil || p.c.browserCommand == nil {
		p.fail(f.ID, "Interactive Browser is unavailable on this worker.")
		return
	}
	p.mu.Lock()
	if p.clients[f.ID] != nil || p.files[f.ID] != nil || p.browsers[f.ID] != nil || len(p.browsers) >= maxBrowserStreams {
		p.mu.Unlock()
		p.fail(f.ID, "Too many browser connections.")
		return
	}
	if p.browsers == nil {
		p.browsers = make(map[string]context.CancelFunc)
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.browsers[f.ID] = cancel
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		defer func() { cancel(); p.mu.Lock(); delete(p.browsers, f.ID); p.mu.Unlock() }()
		check, stop := context.WithTimeout(ctx, 5*time.Second)
		rt, session, err := p.targetContext(check, f)
		stop()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			p.fail(f.ID, "The browser target is unavailable.")
			return
		}
		target := browserTarget(rt, session)
		if !q.Screen() {
			status := p.c.browserCommand(target, q)
			data, _ := json.Marshal(status)
			_ = p.send(ctx, protocol.WebUIFrame{ID: f.ID, Action: "ready", Data: data})
			return
		}
		control := q.Action == "control"
		paired := false
		_ = p.c.browsers.View(ctx, target, control, func(ctx context.Context, socket interactive.Screen) error {
			token, err := readEnrollmentToken(p.c.cfg.TokenFile)
			if err != nil {
				return err
			}
			dialCtx, stop := context.WithTimeout(ctx, 8*time.Second)
			screen, _, err := p.c.dialGateway(dialCtx, &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": {"Bearer " + token}, protocol.BrowserChannelHeader: {f.ID}}, CompressionMode: websocket.CompressionDisabled})
			stop()
			if err != nil {
				return err
			}
			paired = true
			return socket.Relay(ctx, screen)
		})
		if !paired && ctx.Err() == nil {
			p.fail(f.ID, "Browser unavailable or already controlled.")
		}
	}()
}

// Viewers and short-lived controls share a separate budget. Saturating it
// cannot prevent a user from attaching to a coding session or downloading.
const maxBrowserStreams = 16

// Native turn callbacks resolve the same durable session ID used by the Web
// UI. This also covers queued Claude turns and Telegram-initiated work.
func (m *RuntimeManager) prepareBrowser(ctx context.Context, profile, thread string) error {
	if m.browsers == nil {
		return nil
	}
	runtime, found, err := m.store.RuntimeForProfile(profile)
	if err != nil || !found {
		return err
	}
	if _, live, ok := m.Client(runtime.ID); ok {
		runtime = live
	}
	session, found, err := m.store.browserSession(ctx, runtime.ID, thread)
	if err != nil {
		return err
	}
	if found && !session.Deleted && !session.Archived {
		return m.browsers.Prepare(ctx, browserTarget(runtime, session))
	}
	return nil
}
