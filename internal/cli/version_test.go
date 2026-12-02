package cli

import (
	"runtime/debug"
	"testing"
)

func buildInfo(mainVersion string, ok bool) func() (*debug.BuildInfo, bool) {
	return func() (*debug.BuildInfo, bool) {
		if !ok {
			return nil, false
		}
		return &debug.BuildInfo{Main: debug.Module{Path: "github.com/allanclempe/skein", Version: mainVersion}}, true
	}
}

func TestResolveVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		read    func() (*debug.BuildInfo, bool)
		want    string
	}{
		{"ldflags version wins", "v1.2.3", buildInfo("v9.9.9", true), "v1.2.3"},
		{"go install module version", "dev", buildInfo("v1.2.3", true), "v1.2.3"},
		{"devel build stays dev", "dev", buildInfo("(devel)", true), "dev"},
		{"empty module version stays dev", "dev", buildInfo("", true), "dev"},
		{"no build info stays dev", "dev", buildInfo("", false), "dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveVersion(tt.version, tt.read); got != tt.want {
				t.Errorf("resolveVersion(%q) = %q, want %q", tt.version, got, tt.want)
			}
		})
	}
}

func TestVersionFromBuildInfo(t *testing.T) {
	old := readBuildInfo
	readBuildInfo = buildInfo("v1.2.3", true)
	defer func() { readBuildInfo = old }()

	r := runWith(t, t.TempDir(), "dev", nil, "version")
	if r.code != 0 || r.stdout != "skein v1.2.3\n" {
		t.Errorf("version = %d %q %q", r.code, r.stdout, r.stderr)
	}
}
