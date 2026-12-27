// Package interactive owns the optional, temporary browser for a coding session.
// Browser state is worker-local. A Web UI connection only leases a viewer.
package interactive

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/iaia/telegramgw/internal/browserdeps"
	"github.com/iaia/telegramgw/internal/protocol"
)

const (
	idleTimeout = 15 * time.Minute
	maxSessions = 32
)

type Target struct {
	SessionID, RuntimeID, ProfileID, ThreadID, CWD string
	Generation                                     uint64
}

type Manager struct {
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	mu           sync.Mutex
	contexts     map[string]bool
	rooms        map[string]*room
	queue        []*room
	slots, limit int
	install      *installation
	valid        func(context.Context, Target) bool
	check        func(context.Context) (browserdeps.Tools, []string, error)
	installDeps  func(context.Context, func(string)) error
	launch       func(context.Context, browserdeps.Tools, *room) (*desktop, error)
	vault        *browserVault
}

type installation struct {
	done    chan struct{}
	message string
	err     error
}

// All mutable fields except the tool lease are protected by Manager.mu.
// The controller and the MCP dispatcher share a gate even across reconnects.
type room struct {
	manager    *Manager
	target     Target
	ctx        context.Context
	cancel     context.CancelFunc
	status     protocol.BrowserStatus
	desktop    *desktop
	slot       chan struct{}
	lastUse    time.Time
	viewers    int
	lease      chan struct{}
	options    protocol.BrowserOptions
	savedState json.RawMessage
	saving     bool
}

func New(ctx context.Context, valid func(context.Context, Target) bool) *Manager {
	ctx, cancel := context.WithCancel(ctx)
	return &Manager{ctx: ctx, cancel: cancel, rooms: make(map[string]*room), valid: valid, check: browserdeps.Check, installDeps: browserdeps.Install, launch: launchDesktop}
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.cancel()
	for _, r := range m.rooms {
		r.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *Manager) Busy() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.install != nil {
		return true
	}
	for _, r := range m.rooms {
		if r.status.State == "starting" || r.status.State == "waiting" || r.status.State == "running" || r.status.State == "installing" {
			return true
		}
	}
	return false
}

func (m *Manager) remove(r *room) {
	if m.rooms[r.target.SessionID] == r {
		delete(m.rooms, r.target.SessionID)
	}
	r.cancel()
}

// SetLimit updates admission without disconnecting existing browsers.
func (m *Manager) SetLimit(limit int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setLimit(limit)
}

func (m *Manager) setLimit(limit int) {
	if limit >= 1 && limit <= 8 && m.ctx.Err() == nil {
		m.limit = limit
		m.admit()
	}
}

// Command never performs an installation on a probe, session open or start.
// Only the explicit admin-only install action can create the shared job.
func (m *Manager) Command(t Target, q protocol.BrowserRequest) (result protocol.BrowserStatus) {
	if q.Action == "save_state" {
		err := m.saveState(t, nil)
		result := m.Command(t, protocol.BrowserRequest{Action: "status", Limit: q.Limit})
		if err != nil {
			result.SettingsError = err.Error()
		}
		return result
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	normal := protocol.BrowserStatus{State: "default"}
	if m.ctx.Err() != nil {
		return normal
	}
	r := m.rooms[t.SessionID]
	if r != nil && r.target != t {
		m.remove(r)
		r = nil
	}
	m.setLimit(q.Limit)
	if q.Action == "stop" && r != nil {
		m.remove(r)
		r = nil
	}
	record, err := m.vault.read(t)
	if err != nil {
		return protocol.BrowserStatus{State: "error", Message: "Saved browser settings cannot be read. Check the worker's private browser storage."}
	}
	if m.vault != nil {
		defer func() { result.Preferences = &record.BrowserPreferences }()
	}
	defer func() { clear(record.State) }()
	// This internal action is used at turn admission. Recheck the opt-in
	// while holding the same lock used by settings changes.
	if q.Action == "auto_start" {
		if !record.Managed {
			return normal
		}
		if m.limit == 0 {
			m.setLimit(2)
		}
		q.Action, q.Limit = "start", m.limit
	}
	if q.Action == "configure" || q.Action == "clear_state" {
		result := normal
		if r != nil {
			result = r.status
		}
		if m.vault == nil {
			result.SettingsError = "Browser settings are unavailable on this worker."
			return result
		}
		ctx, cancel := context.WithTimeout(m.ctx, 4*time.Second)
		valid := m.valid(ctx, t)
		cancel()
		if !valid {
			result.SettingsError = "The coding session is no longer available."
			return result
		}
		if r != nil && r.saving {
			result.SettingsError = "A browser snapshot is being saved. Try again shortly."
			return result
		}
		if q.Action == "configure" {
			if q.Options == nil || !q.Options.Valid() {
				result.SettingsError = "Enter a valid SOCKS5 address."
				return result
			}
			if r != nil && r.ctx.Err() == nil && (r.status.State == "running" || r.status.State == "starting" || r.status.State == "waiting" || r.status.State == "installing") && r.options.Proxy != q.Options.Proxy {
				result.SettingsError = "Stop the browser before changing its proxy. Save your login first if you need it."
				return result
			}
			record.BrowserOptions = *q.Options
		} else {
			clear(record.State)
			record.State = nil
			record.SavedAt = ""
		}
		if err := m.vault.write(t, record); err != nil {
			result.SettingsError = "Could not save private browser settings on the worker."
			// Return the actual persisted preferences if the write failed.
			if old, e := m.vault.read(t); e == nil {
				clear(record.State)
				record = old
			}
		}
		return result
	}
	if q.Action == "stop" {
		return normal
	}
	if r != nil {
		switch r.status.State {
		case "default", "error", "unsupported":
			if q.Action != "status" {
				m.remove(r)
				r = nil
			}
		}
	}
	if r != nil {
		st := r.status
		if st.State == "installing" && m.install != nil {
			st.Message = m.install.message
		}
		if st.State == "waiting" {
			st.Position = 1 + slices.Index(m.queue, r)
		}
		return st
	}
	if q.Action == "status" {
		return normal
	}
	if q.Action != "start" && q.Action != "install" || q.Limit < 1 || q.Limit > 8 || len(m.rooms) >= maxSessions {
		return protocol.BrowserStatus{State: "error", Message: "Too many browser requests. Stop an unused browser and retry."}
	}
	ctx, cancel := context.WithCancel(m.ctx)
	r = &room{manager: m, target: t, ctx: ctx, cancel: cancel, slot: make(chan struct{}), lease: make(chan struct{}, 1), lastUse: time.Now(), status: protocol.BrowserStatus{State: "starting"}, options: record.BrowserOptions, savedState: append(json.RawMessage(nil), record.State...)}
	m.rooms[t.SessionID] = r
	job := m.install
	if job == nil && q.Action == "install" {
		job = &installation{done: make(chan struct{}), message: "Preparing browser dependencies…"}
		m.install = job
		m.wg.Go(func() { m.runInstaller(job) })
	}
	if job != nil {
		r.status = protocol.BrowserStatus{State: "installing", Message: job.message}
	}
	m.wg.Go(func() { r.run(job) })
	return r.status
}

func (m *Manager) runInstaller(job *installation) {
	ctx, cancel := context.WithTimeout(m.ctx, 20*time.Minute)
	defer cancel()
	err := m.installDeps(ctx, func(message string) {
		m.mu.Lock()
		job.message = message
		m.mu.Unlock()
	})
	m.mu.Lock()
	job.err = err
	m.install = nil
	close(job.done)
	m.mu.Unlock()
}

func (m *Manager) admit() {
	for len(m.queue) > 0 && m.slots < m.limit {
		r := m.queue[0]
		m.queue = m.queue[1:]
		if r.ctx.Err() != nil {
			continue
		}
		m.slots++
		r.status = protocol.BrowserStatus{State: "starting", Message: "Starting the interactive browser…"}
		close(r.slot)
	}
}

func (r *room) acquireSlot() bool {
	m := r.manager
	m.mu.Lock()
	r.status = protocol.BrowserStatus{State: "waiting"}
	m.queue = append(m.queue, r)
	m.admit()
	m.mu.Unlock()
	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	select {
	case <-r.slot:
		return true
	case <-r.ctx.Done():
	case <-timer.C:
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Admission and cancellation can cross. Account for an already granted slot.
	select {
	case <-r.slot:
		return true
	default:
	}
	if i := slices.Index(m.queue, r); i >= 0 {
		m.queue = slices.Delete(m.queue, i, i+1)
	}
	m.remove(r)
	return false
}

func (r *room) current() bool {
	ctx, cancel := context.WithTimeout(r.ctx, 4*time.Second)
	defer cancel()
	return r.ctx.Err() == nil && r.manager.valid(ctx, r.target)
}

func (r *room) run(job *installation) {
	m := r.manager
	defer func() { clear(r.savedState); r.savedState = nil }()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if r.desktop != nil {
			r.desktop = nil
		}
		select {
		case <-r.slot:
			m.slots--
			m.admit()
		default:
		}
		if r.ctx.Err() != nil || r.status.State == "running" {
			m.remove(r)
		}
	}()
	if job != nil {
		select {
		case <-r.ctx.Done():
			return
		case <-job.done:
		}
		if job.err != nil {
			r.failed(job.err)
			return
		}
	}
	check, cancel := context.WithTimeout(r.ctx, 15*time.Second)
	tools, missing, err := m.check(check)
	cancel()
	if err != nil {
		r.failed(err)
		return
	}
	if len(missing) > 0 {
		r.finish(protocol.BrowserStatus{State: "default", Missing: missing, Message: "Install the missing browser components on this worker to continue."})
		return
	}
	if !r.acquireSlot() {
		return
	}
	if !r.current() {
		r.cancel()
		return
	}
	d, err := m.launch(r.ctx, tools, r)
	clear(r.savedState)
	r.savedState = nil
	if err != nil {
		r.failed(err)
		return
	}
	defer d.close()
	if !r.current() {
		r.cancel()
		return
	}
	m.mu.Lock()
	r.desktop = d
	r.status = protocol.BrowserStatus{State: "running", Clipboard: d.clipboard.path != ""}
	r.lastUse = time.Now()
	m.mu.Unlock()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-d.done:
			r.failed(errors.New("The interactive browser closed. Start it again to reconnect."))
			return
		case <-ticker.C:
			m.mu.Lock()
			idle := r.viewers == 0 && time.Since(r.lastUse) > idleTimeout
			m.mu.Unlock()
			if idle || !r.current() {
				return
			}
		}
	}
}

func (r *room) failed(err error) {
	state := "error"
	if errors.Is(err, browserdeps.ErrUnsupported) {
		state = "unsupported"
	}
	r.finish(protocol.BrowserStatus{State: state, Message: err.Error()})
}

func (r *room) finish(status protocol.BrowserStatus) {
	m := r.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	r.status = status
	r.lastUse = time.Now()
	// Keep a short-lived diagnostic for the next status poll, never an
	// unbounded collection of per-session timers or failed browser instances.
	if r.ctx.Err() == nil && m.rooms[r.target.SessionID] == r {
		m.wg.Go(func() {
			select {
			case <-r.ctx.Done():
			case <-time.After(5 * time.Minute):
				m.mu.Lock()
				m.remove(r)
				m.mu.Unlock()
			}
		})
	}
}

// Endpoint returns a private, ephemeral worker socket only for the matching
// native runtime and thread. The gateway and Web UI never see this path.
func (m *Manager) Endpoint(profile, thread string) string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.endpoint(profile, thread)
}

func (m *Manager) endpoint(profile, thread string) string {
	for _, r := range m.rooms {
		if r.target.ThreadID == thread && r.target.ProfileID == profile && r.ctx.Err() == nil && r.status.State == "running" && r.desktop != nil {
			return r.desktop.agentSocket
		}
	}
	return ""
}

func (m *Manager) View(ctx context.Context, t Target, control bool, fn func(context.Context, Screen) error) error {
	m.mu.Lock()
	r := m.rooms[t.SessionID]
	if r == nil || r.target != t || r.status.State != "running" || r.desktop == nil || r.ctx.Err() != nil || r.viewers >= 4 || control && r.status.Human {
		m.mu.Unlock()
		return errors.New("Browser unavailable or already controlled.")
	}
	d := r.desktop
	r.viewers++
	if control {
		r.status.Human = true
	}
	m.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(r.ctx, cancel)
	leased := false
	defer func() {
		stop()
		cancel()
		m.mu.Lock()
		if control {
			r.status.Human = false
		}
		r.viewers--
		r.lastUse = time.Now()
		m.mu.Unlock()
		if leased {
			<-r.lease
		}
	}()
	if control {
		// Wait for a running MCP action to finish before accepting input.
		select {
		case r.lease <- struct{}{}:
			leased = true
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return errors.New("The browser is finishing an agent action.")
		}
	}
	socket, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", d.screen)
	if err != nil {
		return errors.New("The browser display is unavailable.")
	}
	defer socket.Close()
	screen := Screen{Conn: socket, control: control}
	if control && d.clipboard.path != "" {
		screen.transfer = d.clipboard.transfer
	}
	return fn(ctx, screen)
}
