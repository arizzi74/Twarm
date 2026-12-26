package browserdeps

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Only these pinned artifacts can be installed. No npm executable, project
// config, lifecycle scripts, external tar/unzip or shell are involved.
//
//go:embed mcp-lock.json
var mcpLock []byte

// A Twarm rollback must never reuse an incompatible helper, even if only
// a transitive package changed in the lock or the home spans architectures.
var bundleVersion = bundleID(mcpLock)

func bundleID(lock []byte) string {
	digest := sha256.Sum256(lock)
	return fmt.Sprintf("%s-mcp-%s-%x-node-%s-chrome-%s", runtime.GOARCH, mcpVersion, digest[:12], nodeVersion, chromeVersion)
}

type artifact struct {
	url, target string
	digest      []byte
}

func chromeArch() string {
	if runtime.GOARCH == "arm64" {
		return "linux-arm64"
	}
	return "linux64"
}

func bundle(wantNode, wantChrome bool) ([]artifact, error) {
	var files []artifact
	if wantNode {
		arch, checksum := "x64", "dde10a3a9dc4b3a942ecd0aef322dd9ed3ad869eebe7988cfba8101efd6ea937"
		if runtime.GOARCH == "arm64" {
			arch, checksum = "arm64", "b6f6681e3560e4d61ffbcd6686e25640624276f4b6b28015647bbeee0fb9a5a8"
		}
		digest, _ := hex.DecodeString(checksum)
		files = append(files, artifact{"https://nodejs.org/dist/v" + nodeVersion + "/node-v" + nodeVersion + "-linux-" + arch + ".tar.gz", "node", digest})
	}
	var lock struct {
		Packages map[string]struct{ Resolved, Integrity, Version string }
	}
	if err := json.Unmarshal(mcpLock, &lock); err != nil {
		return nil, err
	}
	if len(lock.Packages) != 4 || lock.Packages["node_modules/@playwright/mcp"].Version != mcpVersion {
		return nil, errors.New("unexpected Playwright package inventory")
	}
	for _, name := range []string{"@playwright/mcp", "playwright", "playwright-core"} {
		target := "node_modules/" + name
		p := lock.Packages[target]
		digest, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(p.Integrity, "sha512-"))
		if err != nil || len(digest) != sha512.Size || !strings.HasPrefix(p.Integrity, "sha512-") ||
			p.Resolved != "https://registry.npmjs.org/"+name+"/-/"+filepath.Base(name)+"-"+p.Version+".tgz" {
			return nil, errors.New("invalid Playwright lock")
		}
		files = append(files, artifact{p.Resolved, target, digest})
	}
	if wantChrome {
		checksum := "6b10f4a9d82f26bff4c2ad4884f3ff955245de7cd8c9ec0745eee485fdd2f4eb"
		if runtime.GOARCH == "arm64" {
			checksum = "e843c235a8544e90d5db31d8113d49b3cffc40e57e3701280791a455c2994b5d"
		}
		digest, _ := hex.DecodeString(checksum)
		files = append(files, artifact{"https://storage.googleapis.com/chrome-for-testing-public/" + chromeVersion + "/" + chromeArch() + "/chrome-" + chromeArch() + ".zip", "chrome", digest})
	}
	return files, nil
}

const downloadLimit = 256 << 20

func fetch(ctx context.Context, a artifact, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, nil)
	if err != nil {
		return err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > downloadLimit {
		return errors.New("browser package download failed")
	}
	return unpack(ctx, a, dest, resp.Body)
}

func unpack(ctx context.Context, a artifact, dest string, data io.Reader) error {
	f, err := os.CreateTemp(dest, ".archive-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var sum hash.Hash = sha256.New()
	if len(a.digest) == sha512.Size {
		sum = sha512.New()
	}
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(data, downloadLimit+1))
	if err != nil || n > downloadLimit || !bytes.Equal(sum.Sum(nil), a.digest) {
		return errors.New("browser package checksum mismatch")
	}
	if a.target == "chrome" {
		archive, err := zip.NewReader(f, n)
		if err != nil {
			return err
		}
		for _, file := range archive.File {
			if err := ctx.Err(); err != nil {
				return err
			}
			if file.FileInfo().IsDir() {
				continue
			}
			name, ok := strings.CutPrefix(file.Name, "chrome-"+chromeArch()+"/")
			if !ok || !file.Mode().IsRegular() {
				return errors.New("invalid Chrome archive")
			}
			body, err := file.Open()
			if err != nil {
				return err
			}
			err = extractFile(filepath.Join(dest, "chrome"), name, file.Mode(), body)
			body.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if a.target == "node" {
			// The official Node distribution includes npm and its own symlinks.
			// Extract just the runtime, without installing npm globally.
			if entry.Name == strings.TrimSuffix(filepath.Base(a.url), ".tar.gz")+"/bin/node" && entry.Typeflag == tar.TypeReg {
				return extractFile(dest, "node", 0700, reader)
			}
			continue
		}
		name, ok := strings.CutPrefix(entry.Name, "package/")
		if !ok || entry.Typeflag != tar.TypeReg {
			return errors.New("invalid npm package")
		}
		if err := extractFile(filepath.Join(dest, a.target), name, entry.FileInfo().Mode(), reader); err != nil {
			return err
		}
	}
}

// The staging directory is newly created and private. Never create archive
// links or special files, and never carry through group, other or setuid bits.
func extractFile(dir, name string, mode os.FileMode, r io.Reader) error {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return errors.New("invalid package path")
	}
	dest := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|mode&0100)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}
