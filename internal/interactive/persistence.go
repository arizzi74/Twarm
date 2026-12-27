package interactive

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/iaia/telegramgw/internal/protocol"
)

const maxSavedState = 8 << 20

// Saved authentication data is outside every project and browser's temporary
// directory. The private key belongs to this worker installation; a different
// session or worker cannot accidentally decrypt another session's snapshot.
type savedBrowser struct {
	protocol.BrowserPreferences
	State json.RawMessage `json:"state,omitempty"`
}

type browserVault struct{ dir string }

func (m *Manager) SetStateDirectory(dir string) { m.vault = &browserVault{dir: dir} }

func browserRecordName(t Target) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(t.SessionID+"\x00"+t.ProfileID+"\x00"+t.ThreadID)))
}

func (v *browserVault) read(t Target) (savedBrowser, error) {
	var result savedBrowser
	if v == nil {
		return result, nil
	}
	name := browserRecordName(t)
	data, err := readPrivate(filepath.Join(v.dir, name+".enc"), maxSavedState+4096)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	box, err := v.cipher(false)
	if err != nil {
		return result, err
	}
	plain, err := box.Open(nil, nil, data, []byte(name))
	if err != nil {
		return result, err
	}
	defer clear(plain)
	if err := json.Unmarshal(plain, &result); err != nil || !result.BrowserOptions.Valid() || len(result.State) > maxSavedState || (len(result.State) > 0 && !validStorage(result.State)) {
		return savedBrowser{}, errors.New("invalid saved browser state")
	}
	return result, nil
}

func (v *browserVault) write(t Target, record savedBrowser) error {
	if v == nil {
		return errors.New("browser storage unavailable")
	}
	name := browserRecordName(t)
	box, err := v.cipher(true)
	if err != nil {
		return err
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(record); err != nil {
		return err
	}
	plain := buffer.Bytes()
	defer clear(plain)
	if len(plain) > maxSavedState+4096-box.Overhead() {
		return errors.New("saved browser state exceeds the size limit")
	}
	return atomicPrivateFile(v.dir, name+".enc", box.Seal(nil, nil, plain, []byte(name)))
}

func (v *browserVault) cipher(create bool) (cipher.AEAD, error) {
	if err := os.MkdirAll(v.dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(v.dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("browser state directory must be private")
	}
	path := filepath.Join(v.dir, "key")
	key, err := readPrivate(path, 32)
	if errors.Is(err, os.ErrNotExist) && create {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(key)
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	} else if err != nil {
		return nil, err
	}
	defer clear(key)
	if len(key) != 32 {
		return nil, errors.New("invalid browser encryption key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func readPrivate(path string, limit int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > int64(limit) {
		return nil, errors.New("invalid private browser file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, errors.New("could not read private browser state")
	}
	return data, nil
}

func atomicPrivateFile(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

func validStorage(state json.RawMessage) bool {
	var data struct{ Cookies, Origins []json.RawMessage }
	return len(state) <= maxSavedState && json.Unmarshal(state, &data) == nil && data.Cookies != nil && data.Origins != nil
}

// The SOCKS connection is tested without reaching any destination. Chromium
// subsequently uses exactly this endpoint (no direct fallback). SSH -D
// supplies SOCKS5 with no username/password authentication.
func checkProxy(ctx context.Context, proxy string) error {
	if proxy == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(proxy, "socks5://"))
	if err != nil {
		return errors.New("The configured SOCKS5 proxy is unreachable on this worker. Check the SSH tunnel.")
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	if _, err = c.Write([]byte{5, 1, 0}); err == nil {
		var reply [2]byte
		if _, err = io.ReadFull(c, reply[:]); err == nil && reply == [2]byte{5, 0} {
			return nil
		}
	}
	return errors.New("The configured endpoint did not accept a SOCKS5 connection without authentication.")
}

func (m *Manager) saveState(t Target, expected *room) error {
	m.mu.Lock()
	r := m.rooms[t.SessionID]
	if m.vault == nil || r == nil || r.target != t || r.status.State != "running" || r.desktop == nil || r.saving || expected != nil && expected != r {
		m.mu.Unlock()
		return errors.New("Start the browser before saving its login.")
	}
	if expected != nil && r.status.Human {
		m.mu.Unlock()
		return errors.New("The user has browser control. Return control before saving login.")
	}
	d := r.desktop
	r.saving = true
	m.mu.Unlock()
	defer func() { m.mu.Lock(); r.saving = false; m.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(r.ctx, 14*time.Second)
	defer cancel()
	select {
	case r.lease <- struct{}{}:
		defer func() { <-r.lease }()
	case <-ctx.Done():
		return errors.New("Return the browser to the agent or wait for its current action to finish, then save again.")
	}
	m.mu.Lock()
	current := m.rooms[t.SessionID] == r && r.desktop == d && !r.status.Human && r.ctx.Err() == nil
	r.lastUse = time.Now()
	m.mu.Unlock()
	if !current || !r.current() {
		return errors.New("The browser or session changed. Try again.")
	}
	data, err := d.snapshotState(ctx)
	if err != nil {
		return err
	}
	defer clear(data)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rooms[t.SessionID] != r || r.desktop != d || r.ctx.Err() != nil {
		return errors.New("The browser stopped before the snapshot was saved.")
	}
	record, err := m.vault.read(t)
	if err != nil {
		return errors.New("Cannot read the existing saved browser settings.")
	}
	clear(record.State)
	record.State = data
	record.SavedAt = time.Now().UTC().Format(time.RFC3339)
	record.Managed = true
	if err := m.vault.write(t, record); err != nil {
		return errors.New("Could not encrypt and save the browser login on the worker.")
	}
	return nil
}

// Prepare is used at coding turn admission. Opt-in sessions open the same
// browser whether the viewer is present or hidden. An unavailable configured
// proxy must never silently select the agent's unrelated native browser.
func (m *Manager) Prepare(ctx context.Context, t Target) error {
	if m == nil || m.vault == nil {
		return nil
	}
	m.mu.Lock()
	record, err := m.vault.read(t)
	m.mu.Unlock()
	if err != nil {
		return errors.New("Cannot read the saved browser settings. Check the worker.")
	}
	clear(record.State)
	if !record.Managed {
		return nil
	}
	check, done := context.WithTimeout(ctx, 4*time.Second)
	valid := m.valid(check, t)
	done()
	if !valid {
		return errors.New("The configured browser session is no longer available.")
	}
	status := m.Command(t, protocol.BrowserRequest{Action: "auto_start"})
	if status.Preferences != nil && !status.Preferences.Managed {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for {
		switch status.State {
		case "running":
			return nil
		case "default", "error", "unsupported":
			if status.Message != "" {
				return errors.New(status.Message)
			}
			return errors.New("Start the configured browser from the browser panel first.")
		case "waiting":
			if status.Position > 0 {
				return errors.New("The configured browser is waiting for a worker slot. Free a browser slot and retry.")
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("The configured browser is still starting. Check its status and retry the prompt.")
		case <-timer.C:
		}
		status = m.Command(t, protocol.BrowserRequest{Action: "status"})
	}
}

// Forget removes the encrypted login after permanent session deletion. It
// never operates on a project directory or another session's file.
func (m *Manager) Forget(t Target) error {
	if m == nil || m.vault == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.rooms[t.SessionID]; r != nil {
		m.remove(r)
	}
	err := os.Remove(filepath.Join(m.vault.dir, browserRecordName(t)+".enc"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
