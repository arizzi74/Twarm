package admin

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/iaia/telegramgw/internal/protocol"
	"github.com/iaia/telegramgw/internal/registry"
)

// Unknown and inaccessible session IDs have the same response, including
// when the caller supplied a deep link instead of using the sidebar.
func visibleSession(w http.ResponseWriter, r *http.Request, user registry.WebAccess, id string) bool {
	if !user.AllowsSession(id) {
		http.NotFound(w, r)
		return false
	}
	return true
}

// New-session permission makes all enabled creation targets available, even
// on a worker with no shared conversations. No other session data is needed.
func scopeWebUIInventory(d *registry.AdminDashboard, user registry.WebAccess) {
	if user.IsAdmin {
		return
	}
	workers, runtimes := map[string]bool{}, map[string]bool{}
	d.Sessions = slices.DeleteFunc(d.Sessions, func(s registry.AdminSession) bool {
		if !user.AllowsSession(s.ID) {
			return true
		}
		workers[s.WorkerID], runtimes[s.RuntimeID] = true, true
		return false
	})
	if !user.AllSessions && !user.CanCreateSessions {
		d.Workers = slices.DeleteFunc(d.Workers, func(w registry.AdminWorker) bool { return !workers[w.ID.String()] })
		d.Runtimes = slices.DeleteFunc(d.Runtimes, func(r protocol.Runtime) bool { return !runtimes[r.ID] })
	}
	for i := range d.Workers {
		w := &d.Workers[i]
		w.Hostname, w.ConnectionID = "", nil
		w.SupportsSessionArchives, w.SupportsSessionEditing, w.SupportsSessionDeletion, w.SupportsWorkerRuntimeSettings = false, false, false, false
		w.SupportsWebUISessionCreation = w.SupportsWebUISessionCreation && user.CanCreateSessions
	}
	for i := range d.Runtimes {
		r := &d.Runtimes[i]
		r.Metadata, r.LocalSocket, r.PID = nil, "", 0
		if !user.CanCreateSessions {
			r.DefaultCWD = ""
		}
	}
}

// A regular account can operate an assigned thread. Thread identity and
// question ownership are additionally checked by the worker. New sessions must
// go through the creation endpoint, which records and grants the creator.
// Use the worker's JSON shapes so mixed-case or duplicate keys cannot make the
// gateway authorize one command and the worker execute another.
func regularWebUIRequest(body []byte) (json.RawMessage, bool) {
	var rpc struct {
		ID     json.RawMessage            `json:"id"`
		Method string                     `json:"method"`
		Params map[string]json.RawMessage `json:"params"`
	}
	if json.Unmarshal(body, &rpc) != nil {
		return nil, false
	}
	switch rpc.Method {
	case "", "thread/resume", "thread/read", "thread/turns/list", "thread/items/list", "thread/goal/get", "thread/status/read",
		"gateway/history/messages", "gateway/tool/read", "gateway/upload", "gateway/questions", "gateway/answer", "model/list", "account/rateLimits/read",
		"turn/start", "turn/steer", "turn/interrupt":
		return rpc.ID, true
	case "gateway/command":
		var name string
		if json.Unmarshal(rpc.Params["name"], &name) != nil {
			return rpc.ID, false
		}
		switch name {
		case "status", "model", "reasoning", "effort", "plan", "goal", "diff", "compact", "review", "init", "skills", "skill",
			"pwd", "cwd", "copy", "ps", "stop", "clean", "personality", "fast", "memories":
			return rpc.ID, true
		}
	}
	return rpc.ID, false
}
