package interactive

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/iaia/telegramgw/internal/browserdeps"
)

// Each desktop is an isolated, ephemeral X display. Neither X11 nor RFB
// listens on TCP. Only the worker user can access the temporary directory.
type desktop struct {
	dir, screen, agentSocket string
	clipboard                xClipboard
	done                     <-chan struct{}
	cancel                   context.CancelFunc
	wg                       sync.WaitGroup
	x, node                  *exec.Cmd
	input                    io.WriteCloser
	replies                  chan []byte
	listener                 net.Listener
	seq                      int
	tools                    json.RawMessage
	allowed                  map[string]bool
	canSaveState             bool
	privateFields            privateFields
}

func xAuthority(path string) (string, error) {
	// FamilyWild and empty display: the X server selects a free display using
	// -displayfd. The MIT cookie is generated per display, never in argv.
	buf := []byte{0xff, 0xff}
	var cookie [16]byte
	rand.Read(cookie[:])
	for _, b := range [][]byte{nil, nil, []byte("MIT-MAGIC-COOKIE-1"), cookie[:]} {
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(b)))
		buf = append(buf, b...)
	}
	return hex.EncodeToString(cookie[:]), os.WriteFile(path, buf, 0600)
}

func launchDesktop(parent context.Context, t browserdeps.Tools, r *room) (*desktop, error) {
	if err := checkProxy(parent, r.options.Proxy); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("/tmp", "twarm-display-")
	if err != nil {
		return nil, errors.New("Cannot prepare the private browser directory.")
	}
	ctx, cancel := context.WithCancel(parent)
	d := &desktop{dir: dir, screen: filepath.Join(dir, "screen"), agentSocket: filepath.Join(dir, "agent"), cancel: cancel, done: ctx.Done(), replies: make(chan []byte, 1)}
	success := false
	defer func() {
		if !success {
			d.close()
		}
	}()
	setup, finish := context.WithTimeout(ctx, 90*time.Second)
	defer finish()
	auth := filepath.Join(dir, "Xauthority")
	d.clipboard.cookie, err = xAuthority(auth)
	if err != nil {
		return nil, errors.New("Cannot prepare browser display authentication.")
	}
	// Deliberately omit worker, account and provider secrets. MCP's cwd is the
	// private directory, not a project from which it might load config or JS.
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir, "LANG=C.UTF-8", "XAUTHORITY=" + auth, "XDG_RUNTIME_DIR=" + dir}
	d.x = exec.Command(t.Xvnc, "-displayfd", "1", "-auth", auth, "-nolisten", "tcp", "-geometry", "1280x800", "-depth", "24",
		"-rfbport", "-1", "-rfbunixpath", d.screen, "-rfbunixmode", "0600", "-SecurityTypes", "None", "-localhost", "-AlwaysShared",
		"-SendCutText=0", "-AcceptCutText=0", "-SendPrimary=0", "-SetPrimary=0", "-AcceptSetDesktopSize=0", "-noclipboard")
	xout, err := d.start(d.x, env)
	if err != nil {
		return nil, errors.New("Cannot start TigerVNC. Check the worker’s display dependencies.")
	}
	number := make(chan string, 1)
	d.wg.Go(func() {
		line, _ := bufio.NewReader(io.LimitReader(xout, 12)).ReadString('\n')
		number <- strings.TrimSpace(line)
		_, _ = io.Copy(io.Discard, xout)
	})
	select {
	case <-setup.Done():
		return nil, errors.New("Timed out waiting for the virtual display.")
	case display := <-number:
		n, err := strconv.Atoi(display)
		if err != nil || n < 0 || n > 65535 {
			return nil, errors.New("TigerVNC could not allocate a private display. Check XKB and Unix socket support.")
		}
		env = append(env, "DISPLAY=:"+display)
		d.clipboard.path = "/tmp/.X11-unix/X" + strconv.Itoa(n)
	}
	if st, err := os.Lstat(d.screen); err != nil || st.Mode()&os.ModeSocket == 0 || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("TigerVNC did not create a private screen socket.")
	}
	args := []string{"--window-size=1280,800", "--window-position=0,0", "--disable-dev-shm-usage", "--disable-background-networking"}
	launch := map[string]any{"executablePath": t.Chromium, "headless": false, "chromiumSandbox": true}
	if r.options.Proxy != "" {
		launch["proxy"] = map[string]string{"server": r.options.Proxy}
		args = append(args, "--disable-quic", "--force-webrtc-ip-handling-policy=disable_non_proxied_udp")
	}
	launch["args"] = args
	contextOptions := map[string]any{"viewport": nil}
	if len(r.savedState) != 0 {
		contextOptions["storageState"] = r.savedState
	}
	config := map[string]any{
		"browser": map[string]any{
			"browserName": "chromium", "isolated": true,
			"launchOptions":  launch,
			"contextOptions": contextOptions,
		},
	}
	b, err := json.Marshal(config)
	defer clear(b)
	path := filepath.Join(dir, "browser.json")
	if err != nil || os.WriteFile(path, b, 0600) != nil {
		return nil, errors.New("Cannot configure the isolated browser.")
	}
	defer os.Remove(path)
	d.node = exec.Command(t.Node, t.MCP, "--config", path, "--ignore-roots", "--sandbox", "--no-webmcp", "--caps=storage", "--idle-timeout", "0", "--output-dir", dir,
		"--timeout-action", "10000", "--timeout-navigation", "30000")
	d.input, err = d.node.StdinPipe()
	if err != nil {
		return nil, errors.New("Cannot open the Playwright control pipe.")
	}
	output, err := d.start(d.node, env)
	if err != nil {
		return nil, errors.New("Cannot start the worker’s Playwright MCP server.")
	}
	d.wg.Go(func() {
		defer d.cancel()
		lines := bufio.NewScanner(output)
		lines.Buffer(make([]byte, 64<<10), maxReply)
		for lines.Scan() {
			var reply struct {
				ID int `json:"id"`
			}
			if json.Unmarshal(lines.Bytes(), &reply) != nil {
				return
			}
			if reply.ID == 0 {
				continue
			}
			select {
			case d.replies <- append([]byte(nil), lines.Bytes()...):
			case <-d.done:
				return
			}
		}
	})
	if err := d.initialize(setup, r.manager.vault != nil); err != nil {
		return nil, err
	}
	d.listener, err = net.Listen("unix", d.agentSocket)
	if err != nil {
		return nil, errors.New("Cannot create the session’s browser tool socket.")
	}
	d.wg.Go(func() { d.serveAgent(ctx, r) })
	success = true
	return d, nil
}

func (d *desktop) start(c *exec.Cmd, env []string) (io.ReadCloser, error) {
	c.Dir = d.dir
	c.Env = env
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pipe, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = c.Start(); err != nil {
		pipe.Close()
		return nil, err
	}
	d.wg.Go(func() { _ = c.Wait(); d.cancel() })
	return pipe, nil
}

func (d *desktop) close() {
	d.cancel()
	if d.listener != nil {
		_ = d.listener.Close()
	}
	// Closing stdio lets Playwright reap its browser process and remove
	// Chromium's temporary profile even where it has its own process group.
	if d.input != nil {
		_ = d.input.Close()
	}
	if d.x != nil && d.x.Process != nil {
		_ = d.x.Process.Signal(syscall.SIGTERM)
	}
	kill := time.AfterFunc(2500*time.Millisecond, func() {
		for _, c := range []*exec.Cmd{d.node, d.x} {
			if c != nil && c.Process != nil {
				_ = c.Process.Kill()
			}
		}
	})
	d.wg.Wait()
	d.privateFields.clear()
	kill.Stop()
	_ = os.RemoveAll(d.dir)
}
