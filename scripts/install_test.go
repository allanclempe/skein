// Package scripts holds tests for the shell scripts in this directory.
package scripts

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testVersion = "v0.0.1-test"

// release builds skein for the host and returns the release archive name, its
// contents and a checksums.txt laid out like GoReleaser's.
func release(t *testing.T) (name string, archive []byte) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-trimpath", "-ldflags", "-X main.version="+testVersion, "-o", bin, "../cmd/skein")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{
		{"LICENSE", 0o644, []byte("MIT\n")},
		{"skein", 0o755, data},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("skein_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH), []byte(buf.String())
}

func serve(t *testing.T, name string, archive []byte, checksums string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/download/"+testVersion+"/"+name, func(w http.ResponseWriter, _ *http.Request) { w.Write(archive) })
	mux.HandleFunc("/download/"+testVersion+"/checksums.txt", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(checksums)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func runInstall(t *testing.T, releasesURL, installDir string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "install.sh")
	cmd.Env = append(os.Environ(),
		"SKEIN_VERSION="+testVersion,
		"SKEIN_INSTALL_DIR="+installDir,
		"SKEIN_RELEASES_URL="+releasesURL,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func skipUnsupported(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("install.sh supports macOS and Linux only")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		if _, err := exec.LookPath("wget"); err != nil {
			t.Skip("needs curl or wget")
		}
	}
}

func TestInstallInstallsWorkingBinary(t *testing.T) {
	skipUnsupported(t)
	name, archive := release(t)
	sum := sha256.Sum256(archive)
	checksums := fmt.Sprintf("%s  skein_other_arch.tar.gz\n%s  %s\n", strings.Repeat("0", 64), hex.EncodeToString(sum[:]), name)
	dir := filepath.Join(t.TempDir(), "nested", "bin")

	out, err := runInstall(t, serve(t, name, archive, checksums), dir)
	if err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
	got, err := exec.Command(filepath.Join(dir, "skein"), "version").Output()
	if err != nil {
		t.Fatalf("installed skein: %v", err)
	}
	if want := "skein " + testVersion + "\n"; string(got) != want {
		t.Errorf("skein version = %q, want %q", got, want)
	}
}

func TestInstallFailsOnChecksumMismatch(t *testing.T) {
	skipUnsupported(t)
	name, archive := release(t)
	checksums := fmt.Sprintf("%s  %s\n", strings.Repeat("ab", 32), name)
	dir := t.TempDir()

	out, err := runInstall(t, serve(t, name, archive, checksums), dir)
	if err == nil {
		t.Fatalf("install.sh succeeded despite checksum mismatch:\n%s", out)
	}
	if !strings.Contains(out, "checksum mismatch") {
		t.Errorf("output does not mention checksum mismatch:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "skein")); !os.IsNotExist(err) {
		t.Errorf("skein was installed despite checksum mismatch (stat err %v)", err)
	}
}

func TestInstallFailsWithoutChecksum(t *testing.T) {
	skipUnsupported(t)
	name, archive := release(t)
	out, err := runInstall(t, serve(t, name, archive, ""), t.TempDir())
	if err == nil || !strings.Contains(out, "no checksum") {
		t.Fatalf("install.sh err = %v, want missing-checksum failure:\n%s", err, out)
	}
}
