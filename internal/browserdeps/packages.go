package browserdeps

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Debian 13 and Ubuntu 24.04 renamed several runtime libraries during
// the time_t transition. Only fixed package names enter the apt command.
func debianFamily() (supported, t64 bool) {
	data, _ := os.ReadFile("/etc/os-release")
	var distro string
	var major int
	for _, line := range strings.Split(string(data), "\n") {
		key, value, _ := strings.Cut(line, "=")
		value = strings.Trim(value, `"'`)
		switch key {
		case "ID":
			distro = value
		case "VERSION_ID":
			version, _, _ := strings.Cut(value, ".")
			major, _ = strconv.Atoi(version)
		}
	}
	switch distro {
	case "ubuntu":
		return true, major >= 24
	case "debian", "raspbian":
		return true, major >= 13
	}
	return false, false
}

// Shared objects needed by the pinned Linux Chrome for Testing builds.
func chromiumPackages(cache string, t64 bool) []string {
	var packages []string
	for _, lib := range []struct {
		soname, pkg string
		renamed     bool
	}{
		{"libglib-2.0.so.0", "libglib2.0-0", true},
		{"libnspr4.so", "libnspr4", false},
		{"libnss3.so", "libnss3", false},
		{"libatk-1.0.so.0", "libatk1.0-0", true},
		{"libatk-bridge-2.0.so.0", "libatk-bridge2.0-0", true},
		{"libdbus-1.so.3", "libdbus-1-3", false},
		{"libcups.so.2", "libcups2", true},
		{"libexpat.so.1", "libexpat1", false},
		{"libxcb.so.1", "libxcb1", false},
		{"libxkbcommon.so.0", "libxkbcommon0", false},
		{"libasound.so.2", "libasound2", true},
		{"libgbm.so.1", "libgbm1", false},
		{"libX11.so.6", "libx11-6", false},
		{"libXext.so.6", "libxext6", false},
		{"libcairo.so.2", "libcairo2", false},
		{"libpango-1.0.so.0", "libpango-1.0-0", false},
		{"libudev.so.1", "libudev1", false},
		{"libXcomposite.so.1", "libxcomposite1", false},
		{"libXdamage.so.1", "libxdamage1", false},
		{"libXfixes.so.3", "libxfixes3", false},
		{"libXrandr.so.2", "libxrandr2", false},
		{"libatspi.so.0", "libatspi2.0-0", true},
	} {
		if !strings.Contains(cache, lib.soname+" ") {
			name := lib.pkg
			if lib.renamed && t64 {
				name += "t64"
			}
			packages = append(packages, name)
		}
	}
	return packages
}

// The gateway cannot supply arguments or paths, and no credentials, apt
// settings or working directory are inherited from an agent or project.
func aptCommand(ctx context.Context, terminal bool, args ...string) *exec.Cmd {
	prefix := []string{"-n"}
	if terminal {
		prefix = nil
	}
	prefix = append(prefix, "--", "/usr/bin/apt-get")
	cmd := exec.CommandContext(ctx, "/usr/bin/sudo", append(prefix, args...)...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "DEBIAN_FRONTEND=noninteractive"}
	if terminal {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	}
	// Give sudo time to relay cancellation to apt before terminating it.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second
	return cmd
}

func installPackages(ctx context.Context, packages []string, terminal bool, progress func(string)) error {
	if ok, _ := debianFamily(); !ok || !executable("/usr/bin/apt-get") {
		return errors.New("Install TigerVNC, X11 keyboard support, fonts and Chromium libraries locally on this Linux distribution, then run twarm setup browser as the worker user.")
	}
	if !executable("/usr/bin/sudo") {
		return errors.New("Ask the host administrator to install these system packages, then run twarm setup browser as the worker user. Missing packages: " + strings.Join(packages, " "))
	}
	run := func(args ...string) error {
		if err := aptCommand(ctx, terminal, args...).Run(); err != nil {
			return errors.New("System packages require administrator access or updated apt metadata. Run twarm setup browser on the host as the worker user. Missing packages: " + strings.Join(packages, " "))
		}
		return nil
	}
	progress("Installing system packages: " + strings.Join(packages, " "))
	// Minimal containers commonly ship with an empty apt index.
	if entries, _ := filepath.Glob("/var/lib/apt/lists/*_Packages*"); len(entries) == 0 {
		if err := run("update"); err != nil {
			return err
		}
	}
	return run(append([]string{"install", "--no-install-recommends", "--no-remove", "--no-upgrade", "-y"}, packages...)...)
}
