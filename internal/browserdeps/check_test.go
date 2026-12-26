package browserdeps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testHost(t *testing.T) host {
	t.Helper()
	home := t.TempDir()
	return host{home: home, root: filepath.Join(home, ".local/share/twarm/browser"), probe: probe}
}

func stub(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserCheckCreatesNothingAndIgnoresProjectConfig(t *testing.T) {
	h := testHost(t)
	t.Setenv("HOME", h.home)
	t.Setenv("NODE_OPTIONS", "--require=ambient-untrusted-module")
	t.Setenv("DISPLAY", "other-session")
	t.Setenv("NPM_CONFIG_USERCONFIG", "ambient-untrusted-config")
	if output := probe(t.Context(), "/usr/bin/env"); output == "" || strings.Contains(output, "ambient") || strings.Contains(output, "other-session") {
		t.Fatalf("unexpected probe environment %q", output)
	}
	_, missing, err := Check(t.Context())
	if !errors.Is(err, ErrUnsupported) && (err != nil || !slices.Contains(missing, "Playwright MCP")) {
		t.Fatalf("unexpected clean state %v, %v", missing, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Install(ctx, nil); err == nil {
		t.Fatal("canceled installation succeeded")
	}
	if entries, err := os.ReadDir(h.home); err != nil || len(entries) != 0 {
		t.Fatalf("modified the worker home before installation: %v, %v", entries, err)
	}
}

func TestBrowserCheckRequiresCompatibleTools(t *testing.T) {
	h := testHost(t)
	d := filepath.Join(h.root, bundleVersion)
	want := Tools{Node: filepath.Join(d, "node"), MCP: filepath.Join(d, mcpEntry), Chromium: filepath.Join(d, "chrome/chrome"), Xvnc: filepath.Join(h.home, ".local/bin/Xtigervnc")}
	for _, path := range []string{want.Node, want.MCP, want.Chromium, want.Xvnc} {
		stub(t, path)
	}
	h.probe = func(_ context.Context, path string, args ...string) string {
		switch path {
		case want.Node:
			if args[0] == want.MCP {
				return "Version " + mcpVersion
			}
			return "v24.24.0"
		case want.Chromium:
			return "Google Chrome for Testing " + chromeVersion
		case want.Xvnc:
			return "-displayfd -rfbport -rfbunixpath -rfbunixmode"
		default:
			return "v18.0.0" // incompatible system tool
		}
	}
	if got := h.inspect(t.Context(), d); got.Tools != want {
		t.Fatalf("unexpected tools %+v", got)
	}
	h.probe = func(_ context.Context, _ string, _ ...string) string { return "-rfbport -rfbunixpath" }
	got := h.inspect(t.Context(), d)
	if got.Tools != (Tools{}) || !slices.Contains(got.packages, "tigervnc-standalone-server") {
		t.Fatalf("accepted incompatible dependencies %+v", got)
	}
}

func TestMissingLibraryPackagesAreFixed(t *testing.T) {
	for _, t64 := range []bool{false, true} {
		missing := chromiumPackages("libasound.so.2 (libc6)\n\tlibatk-1.0.so.0 (libc6)", t64)
		expected := "libcups2"
		if t64 {
			expected += "t64"
		}
		if !slices.Contains(missing, expected) || !slices.Contains(missing, "libnss3") {
			t.Fatalf("wrong package mapping %v", missing)
		}
		for _, pkg := range missing {
			if strings.Contains(pkg, "libasound") || strings.Contains(pkg, "libatk1") || strings.ContainsAny(pkg, " /=") {
				t.Fatalf("unexpected package %q", pkg)
			}
		}
	}
}

func TestInstallerSerializationAndCancellation(t *testing.T) {
	h := testHost(t)
	noop := func(string) {}
	first, err := h.lock(t.Context(), noop)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := h.lock(ctx, func(string) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("concurrent setup did not wait for the other installer: %v", err)
	}
	first.Close()
	second, err := h.lock(t.Context(), noop)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
}

func TestStorageRejectsRedirectedRootAndRollsBackOnFailure(t *testing.T) {
	h := testHost(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(h.home, ".local")); err != nil {
		t.Fatal(err)
	}
	for _, create := range []bool{false, true} {
		if err := h.storage(create); !errors.Is(err, errStorage) || strings.Contains(err.Error(), h.home) {
			t.Fatalf("unsafe directory or leaked private path: %v", err)
		}
	}
	h = testHost(t)
	dest := filepath.Join(h.root, bundleVersion)
	old := filepath.Join(dest, "existing")
	stub(t, old)
	if err := publish(filepath.Join(h.root, "absent-stage"), dest); !errors.Is(err, errStorage) {
		t.Fatalf("unexpected publish error: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal("previous version lost on failed activation")
	}
}
