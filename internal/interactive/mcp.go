package interactive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"
)

// Exactly one worker-owned MCP client drives the browser. The agent gets a
// filtered, local endpoint, never a CDP port or direct access to the display.
const (
	maxReply   = 8 << 20
	maxRequest = 256 << 10
)

type toolCall struct {
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
	PrivateFill bool            `json:"twarmPrivateFill,omitempty"`
}

func allowedTool(name string) bool {
	// Do not export Playwright's arbitrary Node.js execution, file upload,
	// browser installation, window resize or process lifecycle tools.
	switch name {
	case "browser_navigate", "browser_navigate_back", "browser_snapshot", "browser_find", "browser_click", "browser_drag", "browser_fill_form", "browser_type", "browser_hover", "browser_select_option", "browser_handle_dialog", "browser_press_key", "browser_wait_for", "browser_tabs", "browser_take_screenshot", "browser_console_messages", "browser_network_requests", "browser_network_request", "browser_evaluate", "browser_emulate_media":
		return true
	}
	return false
}

func (d *desktop) initialize(ctx context.Context) error {
	_, err := d.rpc(ctx, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "twarm", "version": "1"}})
	if err != nil {
		return errors.New("Playwright MCP failed to initialize. Check Node.js and the browser installation.")
	}
	if _, err := d.input.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")); err != nil {
		return errors.New("Playwright MCP disconnected during setup.")
	}
	list, err := d.rpc(ctx, "tools/list", struct{}{})
	var tools struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err != nil || json.Unmarshal(list, &tools) != nil {
		return errors.New("Playwright MCP did not provide its tools.")
	}
	public := make([]json.RawMessage, 0, len(tools.Tools))
	d.allowed = make(map[string]bool)
	for _, raw := range tools.Tools {
		var item struct{ Name string }
		if json.Unmarshal(raw, &item) == nil && allowedTool(item.Name) {
			public = append(public, raw)
			d.allowed[item.Name] = true
		}
	}
	if !d.allowed["browser_navigate"] || !d.allowed["browser_snapshot"] {
		return errors.New("Playwright MCP is incompatible with Interactive Browser.")
	}
	d.tools, _ = json.Marshal(map[string]any{"tools": public})
	// Open the process here so the first viewer sees a real, blank browser.
	reply, err := d.rpc(ctx, "tools/call", toolCall{Name: "browser_navigate", Arguments: json.RawMessage(`{"url":"about:blank"}`)})
	var result struct {
		IsError bool
		Content []json.RawMessage
	}
	if err != nil || json.Unmarshal(reply, &result) != nil || result.IsError || len(result.Content) == 0 {
		return errors.New("Chromium failed to start. Check the display and shared libraries. If the host restricts the sandbox, install a system Chrome or Chromium build allowed by the host policy.")
	}
	return nil
}

// Requests are serialized by the session lease. A timeout ends this instance,
// so a delayed result can never be attributed to another request.
func (d *desktop) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	d.seq++
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": d.seq, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if _, err = d.input.Write(append(req, '\n')); err != nil {
		d.cancel()
		return nil, err
	}
	select {
	case <-ctx.Done():
		d.cancel()
		return nil, ctx.Err()
	case <-d.done:
		return nil, errors.New("browser closed")
	case b := <-d.replies:
		var reply struct {
			ID     int
			Result json.RawMessage
		}
		if json.Unmarshal(b, &reply) != nil || reply.ID != d.seq || len(reply.Result) == 0 {
			return nil, errors.New("browser tool failed")
		}
		return reply.Result, nil
	}
}

func (d *desktop) serveAgent(ctx context.Context, r *room) {
	slots := make(chan struct{}, 8)
	for {
		c, err := d.listener.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			d.wg.Go(func() {
				defer func() { <-slots }()
				defer c.Close()
				stop := context.AfterFunc(ctx, func() { c.Close() })
				defer stop()
				d.serveMCP(ctx, r, c)
			})
		default:
			c.Close()
		}
	}
}

func (d *desktop) serveMCP(ctx context.Context, r *room, c net.Conn) {
	lines := bufio.NewScanner(c)
	lines.Buffer(make([]byte, 16<<10), maxRequest)
	for lines.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(lines.Bytes(), &request) != nil || len(request.ID) > 256 {
			return
		}
		if len(request.ID) == 0 {
			continue
		}
		response := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		switch request.Method {
		case "initialize":
			var init struct{ ProtocolVersion string }
			if json.Unmarshal(request.Params, &init) != nil {
				return
			}
			switch init.ProtocolVersion {
			case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
			default:
				init.ProtocolVersion = "2025-06-18"
			}
			response["result"] = map[string]any{"protocolVersion": init.ProtocolVersion, "serverInfo": map[string]string{"name": "twarm_browser", "version": "1"}, "capabilities": map[string]any{"tools": struct{}{}}}
		case "ping":
			response["result"] = struct{}{}
		case "tools/list":
			response["result"] = d.tools
		case "tools/call":
			var call toolCall
			if json.Unmarshal(request.Params, &call) != nil || !d.allowed[call.Name] {
				response["error"] = map[string]any{"code": -32602, "message": "Unsupported browser tool."}
			} else {
				result, err := d.call(ctx, r, call)
				if err != nil {
					response["result"] = map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": err.Error()}}}
				} else {
					response["result"] = result
				}
			}
		default:
			response["error"] = map[string]any{"code": -32601, "message": "Unknown browser method."}
		}
		_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if json.NewEncoder(c).Encode(response) != nil {
			return
		}
	}
}

func (d *desktop) call(ctx context.Context, r *room, call toolCall) (json.RawMessage, error) {
	m := r.manager
	m.mu.Lock()
	if r.status.Human {
		m.mu.Unlock()
		return nil, errors.New("The user has browser control. Wait until the user returns control. Do not start another browser.")
	}
	if r.ctx.Err() != nil || r.desktop != d || r.status.State != "running" {
		m.mu.Unlock()
		return nil, errors.New("The interactive browser is no longer available.")
	}
	select {
	case r.lease <- struct{}{}:
		r.lastUse = time.Now()
	default:
		m.mu.Unlock()
		return nil, errors.New("A browser action is already running. Wait for it to finish.")
	}
	m.mu.Unlock()
	defer func() { <-r.lease }()
	if !r.current() {
		r.cancel()
		return nil, errors.New("The coding session changed.")
	}
	if call.PrivateFill {
		if call.Name != "browser_fill_form" || !d.privateFields.add(call.Arguments) {
			return nil, errors.New("Invalid private form or too many sensitive fields for this browser.")
		}
		call.PrivateFill = false
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	result, err := d.rpc(ctx, "tools/call", call)
	if err != nil {
		return nil, errors.New("Playwright could not complete the requested browser action.")
	}
	return d.privateFields.filter(result)
}
