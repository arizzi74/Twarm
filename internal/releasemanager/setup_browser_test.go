package releasemanager

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

func TestSetupBrowserDispatch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errOut bytes.Buffer
	if Execute(ctx, []string{"--help"}, &out, &errOut) != 0 || !strings.Contains(out.String(), "twarm setup browser") {
		t.Fatal("missing browser help")
	}
	out.Reset()
	if Execute(ctx, []string{"setup", "browser", "--config", "arbitrary-file"}, &out, &errOut) != 1 || strings.TrimSpace(errOut.String()) != "usage: twarm setup browser" {
		t.Fatalf("extra arguments allowed: %s", errOut.String())
	}
	errOut.Reset()
	if Execute(ctx, []string{"setup", "browser"}, &out, &errOut) != 1 || errOut.Len() == 0 || strings.Contains(errOut.String(), "usage:") {
		t.Fatalf("canceled setup not dispatched to browser installer: %s", errOut.String())
	}
	if entries, err := os.ReadDir(os.Getenv("HOME")); err != nil || len(entries) != 0 {
		t.Fatalf("setup wrote files after cancellation: %v, %v", entries, err)
	}
}
