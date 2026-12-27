package interactive

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iaia/telegramgw/internal/protocol"
)

func TestBrowserVaultEncryptsAndFencesSnapshots(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	v := &browserVault{dir: dir}
	a, b := target("a"), target("b")
	state := json.RawMessage(`{"cookies":[{"name":"session","value":"dummy-sensitive-cookie"}],"origins":[]}`)
	record := savedBrowser{BrowserPreferences: protocol.BrowserPreferences{BrowserOptions: protocol.BrowserOptions{Managed: true, Proxy: "socks5://127.0.0.1:1080"}, SavedAt: time.Now().UTC().Format(time.RFC3339)}, State: state}
	if err := v.write(a, record); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, browserRecordName(a)+".enc")
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("dummy-sensitive-cookie")) {
		t.Fatal("snapshot was not encrypted")
	}
	for _, path := range []string{path, filepath.Join(dir, "key")} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("state file is not private")
		}
	}
	got, err := (&browserVault{dir: dir}).read(a)
	if err != nil || !bytes.Equal(got.State, state) || got.BrowserPreferences != record.BrowserPreferences {
		t.Fatal("snapshot did not survive reopen", err)
	}
	if other, err := v.read(b); err != nil || len(other.State) != 0 {
		t.Fatal("session isolation failed", err)
	}
	if err := os.WriteFile(filepath.Join(dir, browserRecordName(b)+".enc"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := v.read(b); err == nil {
		t.Fatal("snapshot accepted under another session identity")
	}
	data[len(data)-1] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := v.read(a); err == nil {
		t.Fatal("tampered snapshot accepted")
	}
}

func TestBrowserSettingsAndManagedAdmission(t *testing.T) {
	m := testManager(t)
	m.SetStateDirectory(filepath.Join(t.TempDir(), "private"))
	m.SetLimit(1)
	a := target("alpha")
	opts := protocol.BrowserOptions{Managed: true, Proxy: "socks5://127.0.0.1:12345"}
	if got := m.Command(a, protocol.BrowserRequest{Action: "configure", Limit: 1, Options: &opts}); got.SettingsError != "" || got.Preferences == nil || got.Preferences.BrowserOptions != opts {
		t.Fatal(got)
	}
	if err := m.Prepare(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if m.Endpoint(a.ProfileID, a.ThreadID) == "" {
		t.Fatal("configured agent browser did not open")
	}
	changed := protocol.BrowserOptions{Managed: true, Proxy: "socks5://127.0.0.1:12346"}
	if st := m.Command(a, protocol.BrowserRequest{Action: "configure", Limit: 1, Options: &changed}); st.SettingsError == "" || st.Preferences.Proxy != opts.Proxy {
		t.Fatal("changed proxy while running", st)
	}
	if st := m.Command(a, action("stop")); st.Preferences == nil || st.Preferences.Proxy != opts.Proxy {
		t.Fatal(st)
	}
	if err := m.Forget(a); err != nil {
		t.Fatal(err)
	}
	if st := m.Command(a, action("status")); st.Preferences.Managed || st.Preferences.Proxy != "" {
		t.Fatal("deleted session settings retained", st)
	}
}

// A local SOCKS5 fixture routes only the synthetic domain to the local HTTP
// server. Direct browser navigation to that domain cannot reach the fixture.
func testSOCKS(t *testing.T, destination string) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	count := new(atomic.Int32)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(20 * time.Second))
				var hello [2]byte
				if _, err := io.ReadFull(c, hello[:]); err != nil || hello[0] != 5 {
					return
				}
				methods := make([]byte, int(hello[1]))
				if _, err := io.ReadFull(c, methods); err != nil {
					return
				}
				if _, err := c.Write([]byte{5, 0}); err != nil {
					return
				}
				var request [4]byte
				if _, err := io.ReadFull(c, request[:]); err != nil || request[0] != 5 || request[1] != 1 {
					return
				}
				var address []byte
				switch request[3] {
				case 1:
					address = make([]byte, 4)
				case 4:
					address = make([]byte, 16)
				case 3:
					var n [1]byte
					if _, err := io.ReadFull(c, n[:]); err != nil {
						return
					}
					address = make([]byte, int(n[0]))
				default:
					return
				}
				if _, err := io.ReadFull(c, address); err != nil {
					return
				}
				var port [2]byte
				if _, err := io.ReadFull(c, port[:]); err != nil {
					return
				}
				if request[3] != 3 || (string(address) != "twarm-cookie-fixture.test" && string(address) != "twarm-cookie-second.test") || int(binary.BigEndian.Uint16(port[:])) != 80 {
					_, _ = c.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
					return
				}
				upstream, err := net.DialTimeout("tcp", destination, time.Second)
				if err != nil {
					return
				}
				defer upstream.Close()
				count.Add(1)
				if _, err := c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
					return
				}
				_ = c.SetDeadline(time.Time{})
				go func() { _, _ = io.Copy(upstream, c); _ = upstream.Close() }()
				_, _ = io.Copy(c, upstream)
			}(conn)
		}
	}()
	return "socks5://" + listener.Addr().String(), count
}

func TestBrowserRealSaveRestoreThroughSOCKS(t *testing.T) {
	home := os.Getenv("TWARM_TEST_BROWSER_HOME")
	if home == "" {
		t.Skip("set TWARM_TEST_BROWSER_HOME to an isolated worker with browser components")
	}
	t.Setenv("HOME", home)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "test_login", Value: "dummy-session-cookie-42", Path: "/", HttpOnly: true})
			fmt.Fprint(w, `<h1>Signed in</h1><script>localStorage.setItem('test','restored-local-storage')</script>`)
			return
		}
		cookie, err := r.Cookie("test_login")
		if err == nil && cookie.Value == "dummy-session-cookie-42" {
			fmt.Fprint(w, "<h1>Authenticated</h1>")
		} else {
			fmt.Fprint(w, "<h1>Signed out</h1>")
		}
		fmt.Fprint(w, `<p id="status"></p><script>document.getElementById('status').textContent=localStorage.getItem('test')||'empty-storage'</script>`)
	}))
	defer httpServer.Close()
	proxy, count := testSOCKS(t, httpServer.Listener.Addr().String())
	dir := filepath.Join(t.TempDir(), "state")
	newManager := func() *Manager {
		m := New(t.Context(), func(context.Context, Target) bool { return true })
		m.SetStateDirectory(dir)
		m.SetLimit(2)
		t.Cleanup(m.Close)
		return m
	}
	m := newManager()
	a, b := target("a"), target("b")
	options := protocol.BrowserOptions{Managed: true, Proxy: proxy}
	config := func(m *Manager, tgt Target) {
		t.Helper()
		st := m.Command(tgt, protocol.BrowserRequest{Action: "configure", Limit: 2, Options: &options})
		if st.SettingsError != "" {
			t.Fatal(st.SettingsError)
		}
	}
	prepare := func(m *Manager, tgt Target) {
		t.Helper()
		if err := m.Prepare(t.Context(), tgt); err != nil {
			t.Fatal(err)
		}
	}
	tool := func(m *Manager, tgt Target, name, args string) string {
		t.Helper()
		var buf bytes.Buffer
		err := BrowserTool([]string{m.Endpoint(tgt.ProfileID, tgt.ThreadID), name, args}, strings.NewReader(""), &buf)
		if err != nil {
			t.Fatalf("%s: %v %.150s", name, err, buf.String())
		}
		return buf.String()
	}
	navigateHost := func(m *Manager, tgt Target, host, route string) string {
		tool(m, tgt, "browser_navigate", fmt.Sprintf(`{"url":%q}`, "http://"+host+route))
		return tool(m, tgt, "browser_evaluate", `{"function":"() => document.body.innerText"}`)
	}
	navigate := func(m *Manager, tgt Target, route string) string {
		return navigateHost(m, tgt, "twarm-cookie-fixture.test", route)
	}
	config(m, a)
	prepare(m, a)
	if strings.Contains(tool(m, a, "list", "{}"), "browser_storage_state") {
		t.Fatal("private storage tools exposed to agent")
	}
	if got := navigate(m, a, "/login"); !strings.Contains(got, "Signed in") {
		t.Fatal(got)
	}
	if got := navigateHost(m, a, "twarm-cookie-second.test", "/login"); !strings.Contains(got, "Signed in") {
		t.Fatal(got)
	}
	if st := m.Command(a, action("save_state")); st.SettingsError != "" || st.Preferences.SavedAt == "" {
		t.Fatal(st)
	}
	if got := tool(m, a, "browser_save_login", "{}"); !strings.Contains(got, "saved securely") || strings.Contains(got, "dummy-session-cookie") {
		t.Fatal("agent did not receive a safe save confirmation", got)
	}
	m.Close() // worker restart closes the live browser and all its temporary files
	m = newManager()
	prepare(m, a)
	if got := navigate(m, a, "/check"); !strings.Contains(got, "Authenticated") || !strings.Contains(got, "restored-local-storage") {
		t.Fatal("authentication not restored", got)
	}
	if got := navigateHost(m, a, "twarm-cookie-second.test", "/check"); !strings.Contains(got, "Authenticated") || !strings.Contains(got, "restored-local-storage") {
		t.Fatal("second site's authentication missing", got)
	}
	config(m, b)
	prepare(m, b)
	if got := navigate(m, b, "/check"); !strings.Contains(got, "Signed out") || !strings.Contains(got, "empty-storage") {
		t.Fatal("session isolation lost", got)
	}
	if count.Load() < 2 {
		t.Fatal("browser did not use SOCKS")
	}
	if st := m.Command(a, action("clear_state")); st.SettingsError != "" || st.Preferences.SavedAt != "" {
		t.Fatal(st)
	}
	m.Close()
	m = newManager()
	prepare(m, a)
	if got := navigate(m, a, "/check"); !strings.Contains(got, "Signed out") || !strings.Contains(got, "empty-storage") {
		t.Fatal("cleared cookie restored", got)
	}
}

func TestBrowserProxyUnavailableFailsClosed(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "socks5://" + listener.Addr().String()
	listener.Close()
	if err := checkProxy(t.Context(), address); err == nil {
		t.Fatal("unavailable proxy accepted")
	}
}
