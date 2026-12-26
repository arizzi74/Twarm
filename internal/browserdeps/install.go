package browserdeps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Install is for the authenticated administrator's explicit Install and start
// request. Do not connect its child processes to the agent's terminal.
func Install(ctx context.Context, progress func(string)) error {
	return install(ctx, progress, false)
}

// Setup is the local CLI fallback, run as the worker owner. Only the system
// package step may ask for a sudo password, directly on the administrator's TTY.
func Setup(ctx context.Context, progress func(string)) error {
	return install(ctx, progress, true)
}

// Keep every host operation explicit. Tests can exercise the entire setup
// transaction without access to sudo, system packages or the network.
type installer struct {
	host
	detect   func(context.Context, string) plan
	system   func(context.Context, []string, bool, func(string)) error
	download func(context.Context, artifact, string) error
}

func install(ctx context.Context, progress func(string), terminal bool) error {
	h, err := localHost()
	if err != nil {
		return err
	}
	if progress == nil {
		progress = func(string) {}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	i := installer{host: h, detect: h.inspect, system: installPackages, download: fetch}
	if err := i.prepare(ctx, progress, terminal); ctx.Err() == nil {
		return err
	}
	return errors.New("Browser setup timed out or was cancelled. Retry when the worker is ready.")
}

var errStorage = errors.New("Could not prepare private browser storage. Check worker home ownership, permissions and free space.")

// Reject redirected install paths and require the browser root to be private.
// With create=false discovery does not create even the parent directories.
func (h host) storage(create bool) error {
	path := h.home
	for _, part := range []string{".local", "share", "twarm", "browser"} {
		path = filepath.Join(path, part)
		if create {
			if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
				return errStorage
			}
		}
		info, err := os.Lstat(path)
		if !create && os.IsNotExist(err) {
			return nil
		}
		if err != nil || !info.IsDir() || info.Mode()&0002 != 0 || (path == h.root &&
			(info.Mode()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid())) {
			return errStorage
		}
	}
	path = filepath.Join(h.root, bundleVersion)
	if info, err := os.Lstat(path); !os.IsNotExist(err) && (err != nil || !info.IsDir() ||
		info.Mode()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid()) {
		return errStorage
	}
	return nil
}

// Workers under one Linux account can share the immutable dependencies. A
// simultaneous request waits for the current installer and probes again.
func (h host) lock(ctx context.Context, progress func(string)) (*os.File, error) {
	if err := h.storage(true); err != nil {
		return nil, err
	}
	dir, err := os.Open(h.root)
	if err != nil {
		return nil, errStorage
	}
	waiting := false
	for {
		err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			dir.Close()
			return nil, errStorage
		}
		if !waiting {
			progress("Waiting for another browser installation…")
			waiting = true
		}
		select {
		case <-ctx.Done():
			dir.Close()
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (i installer) prepare(ctx context.Context, progress func(string), terminal bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	lock, err := i.lock(ctx, progress)
	if err != nil {
		return err
	}
	defer lock.Close()
	dest := filepath.Join(i.root, bundleVersion)
	progress("Checking browser dependencies…")
	needed := i.detect(ctx, dest)
	if len(needed.packages) != 0 {
		if err := i.system(ctx, needed.packages, terminal, progress); err != nil {
			return err
		}
		needed = i.detect(ctx, dest)
		if len(needed.packages) != 0 {
			return errors.New("System packages are still unavailable. Check TigerVNC Unix socket support, fonts and Chromium libraries, then run twarm setup browser.")
		}
	}
	if len(needed.missing) == 0 {
		return ctx.Err()
	}

	stage, err := os.MkdirTemp(i.root, ".setup-")
	if err != nil {
		return errStorage
	}
	defer os.RemoveAll(stage)
	artifacts, err := bundle(needed.Node == "" || filepath.Dir(needed.Node) == dest, needed.Chromium == "" || strings.HasPrefix(needed.Chromium, dest+"/"))
	if err != nil {
		return errors.New("Invalid bundled dependency manifest. Update Twarm and retry.")
	}
	for _, a := range artifacts {
		switch a.target {
		case "node":
			progress("Installing a private Node.js runtime…")
		case "node_modules/@playwright/mcp":
			progress("Installing Playwright MCP…")
		case "chrome":
			progress("Installing Chrome for Testing…")
		}
		if err := i.download(ctx, a, stage); err != nil {
			return errors.New("Could not download, verify or unpack a browser dependency. Check the worker’s network and free space, then retry.")
		}
	}
	progress("Verifying browser dependencies…")
	if p := i.detect(ctx, stage); len(p.missing) != 0 {
		return errors.New("Browser setup could not verify " + strings.Join(p.missing, ", ") + ". Run twarm setup browser on the worker.")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publish(stage, dest)
}

// Do not replace any tools until the full staging directory passes its probes.
// Leave a damaged same-version installation available for manual recovery.
func publish(stage, dest string) error {
	old := ""
	if _, err := os.Lstat(dest); err == nil {
		old = stage + ".previous"
		if os.Rename(dest, old) != nil {
			return errStorage
		}
	}
	if err := os.Rename(stage, dest); err != nil {
		if old != "" {
			_ = os.Rename(old, dest)
		}
		return errStorage
	}
	return nil
}
