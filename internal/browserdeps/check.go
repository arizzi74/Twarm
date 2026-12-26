// Package browserdeps prepares the optional, per-user Linux browser runtime.
// Discovery never fetches a package, starts a display or updates a profile.
package browserdeps

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Tools struct {
	Node, MCP, Chromium, Xvnc string
}

var ErrUnsupported = errors.New("Interactive Browser requires a non-root Linux worker on amd64 or arm64 with Chromium sandbox support.")

const (
	mcpVersion    = "0.0.88"
	nodeVersion   = "24.24.0"
	chromeVersion = "159.0.8154.112"
	mcpEntry      = "node_modules/@playwright/mcp/cli.js"
	systemPath    = "/usr/local/bin:/usr/bin:/bin"
)

type host struct {
	home, root string
	probe      func(context.Context, string, ...string) string
}

func supported(platform, arch string, uid int) bool {
	return platform == "linux" && (arch == "amd64" || arch == "arm64") && uid > 0
}

func localHost() (host, error) {
	if !supported(runtime.GOOS, runtime.GOARCH, os.Geteuid()) {
		return host{}, ErrUnsupported
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return host{}, errors.New("Interactive Browser requires a home directory for the worker account.")
	}
	return host{home: home, root: filepath.Join(home, ".local/share/twarm/browser"), probe: probe}, nil
}

type plan struct {
	Tools
	missing, packages []string
}

// Check reports tools and missing component names, with no installation side effects.
func Check(ctx context.Context) (Tools, []string, error) {
	h, err := localHost()
	if err != nil {
		return Tools{}, nil, err
	}
	if err := h.storage(false); err != nil {
		return Tools{}, nil, err
	}
	p := h.inspect(ctx, filepath.Join(h.root, bundleVersion))
	return p.Tools, p.missing, ctx.Err()
}

// Keep all commands away from project-local configuration and parent credentials.
func probe(ctx context.Context, path string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=" + systemPath, "HOME=/nonexistent", "LANG=C"}
	cmd.WaitDelay = time.Second
	var out probeOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	if cmd.Run() != nil {
		return ""
	}
	return strings.TrimSpace(out.buf.String())
}

type probeOutput struct{ buf bytes.Buffer }

func (b *probeOutput) Write(p []byte) (int, error) {
	_, _ = b.buf.Write(p[:min(len(p), (2<<20)-b.buf.Len())])
	return len(p), nil
}

func executable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 || info.Mode()&0002 != 0 {
		return false
	}
	owner := info.Sys().(*syscall.Stat_t).Uid
	return owner == 0 || int(owner) == os.Geteuid()
}

// Prefer the distribution's browser (including its security updates). Snap
// wrappers cannot reach the worker's private display and authentication files.
func (h host) inspect(ctx context.Context, bundle string) plan {
	var p plan
	for _, path := range []string{"/usr/bin/node", "/usr/local/bin/node", filepath.Join(bundle, "node")} {
		if executable(path) {
			first, _, _ := strings.Cut(strings.TrimPrefix(h.probe(ctx, path, "--version"), "v"), ".")
			if major, err := strconv.Atoi(first); err == nil && major >= 20 {
				p.Node = path
				break
			}
		}
	}
	if p.Node == "" {
		p.missing = append(p.missing, "Node.js 20+")
	}
	entry := filepath.Join(bundle, mcpEntry)
	if info, err := os.Lstat(entry); err == nil && info.Mode().IsRegular() && p.Node != "" && h.probe(ctx, p.Node, entry, "--version") == "Version "+mcpVersion {
		p.MCP = entry
	} else {
		p.missing = append(p.missing, "Playwright MCP")
	}

	for _, path := range []string{"/usr/bin/Xtigervnc", "/usr/bin/Xvnc", "/usr/local/bin/Xtigervnc", "/usr/local/bin/Xvnc", filepath.Join(h.home, ".local/bin/Xtigervnc")} {
		if executable(path) {
			help := strings.ToLower(h.probe(ctx, path, "-help"))
			if strings.Contains(help, "-displayfd") && strings.Contains(help, "rfbport") &&
				strings.Contains(help, "rfbunixpath") && strings.Contains(help, "rfbunixmode") {
				p.Xvnc = path
				break
			}
		}
	}
	if p.Xvnc == "" {
		p.missing = append(p.missing, "TigerVNC (Xvnc)")
		p.packages = append(p.packages, "tigervnc-standalone-server")
	}
	if !executable("/usr/bin/xkbcomp") {
		p.missing = append(p.missing, "X11 keyboard compiler")
		p.packages = append(p.packages, "x11-xkb-utils")
	}
	if _, err := os.Stat("/usr/share/X11/xkb/rules/evdev"); err != nil {
		p.missing = append(p.missing, "X11 keyboard data")
		p.packages = append(p.packages, "xkb-data")
	}
	if !hasFonts("/usr/share/fonts") && !hasFonts("/usr/local/share/fonts") {
		p.missing = append(p.missing, "Browser fonts")
		p.packages = append(p.packages, "fonts-dejavu-core")
	}
	// The cache revision corresponds to the pinned Playwright MCP package.
	cache := filepath.Join(h.home, ".cache/ms-playwright/chromium-1259", "chrome-"+chromeArch(), "chrome")
	for _, path := range []string{"/usr/lib/chromium/chromium", "/opt/google/chrome/chrome", "/usr/bin/chromium", "/usr/local/bin/chromium", cache, filepath.Join(bundle, "chrome/chrome")} {
		if !executable(path) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || strings.HasPrefix(resolved, "/snap/") || resolved == "/usr/bin/snap" {
			continue
		}
		if result := h.probe(ctx, path, "--version"); strings.HasPrefix(result, "Chromium ") || strings.HasPrefix(result, "Google Chrome ") {
			p.Chromium = path
			break
		}
	}
	if p.Chromium == "" {
		p.missing = append(p.missing, "Chromium")
		libs := h.probe(ctx, "/sbin/ldconfig", "-p")
		_, t64 := debianFamily()
		if packages := chromiumPackages(libs, t64); len(packages) > 0 {
			p.missing = append(p.missing, "Chromium system libraries")
			p.packages = append(p.packages, packages...)
		}
	}
	return p
}

func hasFonts(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			switch strings.ToLower(filepath.Ext(path)) {
			case ".otf", ".ttf", ".ttc":
				found = true
				return fs.SkipAll
			}
		}
		return nil
	})
	return found
}
