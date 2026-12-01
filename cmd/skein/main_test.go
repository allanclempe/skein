package main

import (
	"bytes"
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

func TestRunVersion(t *testing.T) {
	old := version
	version = "v0.1.0"
	defer func() { version = old }()

	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run(version) = %d, stderr %q", code, stderr.String())
	}
	if got, want := stdout.String(), "skein v0.1.0\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}
