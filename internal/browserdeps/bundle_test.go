package browserdeps

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPinnedBrowserInventory(t *testing.T) {
	files, err := bundle(true, true)
	if err != nil || len(files) != 5 {
		t.Fatalf("inventory: %v, %v", files, err)
	}
	for i, item := range files {
		switch i {
		case 0:
			if item.target != "node" || len(item.digest) != sha256.Size || !strings.HasPrefix(item.url, "https://nodejs.org/dist/v"+nodeVersion+"/") {
				t.Fatalf("incorrect Node pin %v", item)
			}
		case 4:
			if item.target != "chrome" || len(item.digest) != sha256.Size || !strings.HasPrefix(item.url, "https://storage.googleapis.com/chrome-for-testing-public/"+chromeVersion+"/") {
				t.Fatalf("incorrect Chrome pin %v", item)
			}
		default:
			if len(item.digest) != sha512.Size || !strings.HasPrefix(item.url, "https://registry.npmjs.org/") {
				t.Fatalf("incorrect npm pin %v", item)
			}
		}
	}
	onlyMCP, err := bundle(false, false)
	if err != nil || len(onlyMCP) != 3 || !strings.HasSuffix(onlyMCP[0].url, "mcp-"+mcpVersion+".tgz") {
		t.Fatalf("unexpected package inventory: %v, %v", onlyMCP, err)
	}
}

func testTar(t *testing.T, name string, kind byte) []byte {
	t.Helper()
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	w := tar.NewWriter(z)
	if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: kind, Mode: 0777}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func TestBrowserArchiveIntegrityAndPaths(t *testing.T) {
	for _, test := range []struct {
		name, path string
		kind       byte
		want       bool
	}{
		{"valid", "package/cli.js", tar.TypeReg, true},
		{"wrong digest", "package/cli.js", tar.TypeReg, false},
		{"traversal", "package/../wrong", tar.TypeReg, false},
		{"link", "package/cli.js", tar.TypeSymlink, false},
		{"other", "different/cli.js", tar.TypeReg, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			data := testTar(t, test.path, test.kind)
			sum := sha512.Sum512(data)
			if test.name == "wrong digest" {
				sum[0] ^= 0xff
			}
			if err := unpack(t.Context(), artifact{target: "mcp", digest: sum[:]}, dir, bytes.NewReader(data)); (err == nil) != test.want {
				t.Fatalf("unexpected archive status: %v", err)
			}
			if !test.want {
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Fatalf("wrote data from invalid archive: %v", entries)
				}
			} else if info, err := os.Stat(filepath.Join(dir, "mcp/cli.js")); err != nil || info.Mode().Perm() != 0700 {
				t.Fatalf("unexpected private entry permissions: %v, %v", info, err)
			}
		})
	}
}

func TestBrowserRuntimeExtraction(t *testing.T) {
	dir := t.TempDir()
	node := testTar(t, "release/bin/node", tar.TypeReg)
	sum := sha256.Sum256(node)
	if err := unpack(t.Context(), artifact{"release.tar.gz", "node", sum[:]}, dir, bytes.NewReader(node)); err != nil || !executable(filepath.Join(dir, "node")) {
		t.Fatalf("node: %v", err)
	}
	var chrome bytes.Buffer
	z := zip.NewWriter(&chrome)
	header := zip.FileHeader{Name: "chrome-" + chromeArch() + "/chrome"}
	header.SetMode(0755)
	if _, err := z.CreateHeader(&header); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	sum = sha256.Sum256(chrome.Bytes())
	if err := unpack(t.Context(), artifact{target: "chrome", digest: sum[:]}, dir, &chrome); err != nil || !executable(filepath.Join(dir, "chrome/chrome")) {
		t.Fatalf("chrome: %v", err)
	}
}
