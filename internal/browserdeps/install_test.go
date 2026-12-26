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

func TestInstallerSupportsOnlyLinuxWorkers(t *testing.T) {
	for _, got := range []struct {
		system, arch string
		uid          int
		want         bool
	}{
		{"linux", "amd64", 1000, true},
		{"linux", "arm64", 1000, true},
		{"linux", "arm64", 0, false},
		{"linux", "386", 1000, false},
		{"darwin", "arm64", 1000, false},
		{"darwin", "amd64", 1000, false},
	} {
		if supported(got.system, got.arch, got.uid) != got.want {
			t.Fatalf("unexpected platform support for %+v", got)
		}
	}
}

func TestRemoteSystemSetupNoTerminalOrAmbientOptions(t *testing.T) {
	t.Setenv("APT_CONFIG", "project.conf")
	t.Setenv("PATH", ".")
	cmd := aptCommand(t.Context(), false, "install", "tigervnc-standalone-server")
	want := []string{"/usr/bin/sudo", "-n", "--", "/usr/bin/apt-get", "install", "tigervnc-standalone-server"}
	if !slices.Equal(cmd.Args, want) || cmd.Dir != "/" || cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil ||
		strings.Contains(strings.Join(cmd.Env, " "), "project.conf") {
		t.Fatalf("unsafe remote setup: %v, %v", cmd.Args, cmd.Env)
	}
	local := aptCommand(t.Context(), true, "install", "tigervnc-standalone-server")
	if slices.Contains(local.Args, "-n") || local.Stdin != os.Stdin || local.Args[2] != "/usr/bin/apt-get" {
		t.Fatal("local CLI cannot prompt for sudo")
	}
}

func TestBrowserInstallerTransaction(t *testing.T) {
	h := testHost(t)
	prior := filepath.Join(h.root, bundleID([]byte("previous lock")), "node")
	stub(t, prior)
	current := filepath.Join(h.root, bundleVersion)
	if filepath.Dir(prior) == current {
		t.Fatal("a transitive dependency update reused the old installation")
	}

	var systemReady, failDownload, failChecks bool
	var downloads, systemChanges int
	i := installer{
		host: h,
		detect: func(_ context.Context, dir string) plan {
			if !systemReady {
				return plan{missing: []string{"TigerVNC"}, packages: []string{"tigervnc-standalone-server"}}
			}
			if !failChecks && executable(filepath.Join(dir, "chrome")) {
				return plan{}
			}
			return plan{missing: []string{"Playwright MCP", "Node.js", "Chromium"}}
		},
		system: func(_ context.Context, packages []string, terminal bool, _ func(string)) error {
			if terminal || !slices.Equal(packages, []string{"tigervnc-standalone-server"}) {
				t.Fatalf("unexpected system setup %v, terminal %v", packages, terminal)
			}
			systemReady = true
			systemChanges++
			return nil
		},
		download: func(_ context.Context, a artifact, dir string) error {
			if !systemReady || dir == current {
				t.Fatal("started download before preflight, or wrote into an active installation")
			}
			downloads++
			stub(t, filepath.Join(dir, a.target))
			if failDownload && a.target == "node_modules/playwright" {
				return errors.New("private.internal/download?credential=redact")
			}
			return nil
		},
	}
	var messages []string
	run := func() error {
		return i.prepare(t.Context(), func(text string) { messages = append(messages, text) }, false)
	}

	for _, phase := range []string{"download", "checks"} {
		failDownload, failChecks = phase == "download", phase == "checks"
		if err := run(); err == nil || strings.Contains(err.Error(), "credential") || strings.Contains(err.Error(), h.root) {
			t.Fatalf("unexpected public %s error %v", phase, err)
		}
		entries, err := os.ReadDir(h.root)
		if err != nil || len(entries) != 1 || !executable(prior) {
			t.Fatalf("failed %s left partial files or removed prior install: %v", phase, entries)
		}
	}
	failChecks = false
	if err := run(); err != nil || !executable(filepath.Join(current, "chrome")) || !executable(prior) {
		t.Fatalf("install: %v", err)
	}
	before := downloads
	if err := run(); err != nil || downloads != before || systemChanges != 1 || len(messages) == 0 {
		t.Fatalf("setup repeated work or failed to report progress: %v", err)
	}
}
