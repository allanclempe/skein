package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestResolveHome(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	env := filepath.Join(t.TempDir(), "env")
	flag := filepath.Join(t.TempDir(), "flag")

	t.Setenv(EnvHome, "")
	if got, _ := ResolveHome(""); got != filepath.Join(userHome, DirName) {
		t.Errorf("default = %q, want %q", got, filepath.Join(userHome, DirName))
	}
	t.Setenv(EnvHome, env)
	if got, _ := ResolveHome(""); got != env {
		t.Errorf("with %s = %q, want %q", EnvHome, got, env)
	}
	if got, _ := ResolveHome(flag); got != flag {
		t.Errorf("with flag = %q, want %q", got, flag)
	}
	got, err := ResolveHome("relative")
	if err != nil || !filepath.IsAbs(got) {
		t.Errorf("relative flag = %q, %v; want an absolute path", got, err)
	}
}

func TestLoadNotInitialized(t *testing.T) {
	_, err := Load(t.TempDir())
	if !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("Load = %v, want ErrNotInitialized", err)
	}
}

func TestSaveLoad(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	if err := Save(home, &Config{Device: Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Device.ID != "laptop-7f3a" {
		t.Errorf("device id = %q", cfg.Device.ID)
	}
	if runtime.GOOS != "windows" {
		assertMode(t, home, 0o700)
		assertMode(t, Path(home), 0o600)
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 1 {
		t.Errorf("data directory holds %d entries, want only %s", len(entries), FileName)
	}
}

func TestSaveRejectsInvalidDevice(t *testing.T) {
	home := t.TempDir()
	if err := Save(home, &Config{Device: Device{ID: "Bad_ID"}}); err == nil {
		t.Fatal("Save accepted an invalid device id")
	}
	if _, err := os.Stat(Path(home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("config written despite invalid device id: %v", err)
	}
}

func TestLoadRejectsInvalidDevice(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(Path(home), []byte("[device]\nid = \"-bad\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home); err == nil || errors.Is(err, ErrNotInitialized) {
		t.Fatalf("Load = %v, want a validation error", err)
	}
}

func TestLoadIgnoresUnknownKeys(t *testing.T) {
	home := t.TempDir()
	data := "future = true\n[device]\nid = \"desk-0001\"\nname = \"x\"\n"
	if err := os.WriteFile(Path(home), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil || cfg.Device.ID != "desk-0001" {
		t.Fatalf("Load = %+v, %v", cfg, err)
	}
}

func TestValidateDeviceID(t *testing.T) {
	valid := []string{"a", "0", "laptop-7f3a", "a-b-c", strings.Repeat("a", 63)}
	for _, id := range valid {
		if err := ValidateDeviceID(id); err != nil {
			t.Errorf("ValidateDeviceID(%q) = %v, want nil", id, err)
		}
	}
	invalid := []string{"", "-a", "a-", "Laptop", "lap.top", "lap_top", "lap top", "é", strings.Repeat("a", 64)}
	for _, id := range invalid {
		if err := ValidateDeviceID(id); err == nil {
			t.Errorf("ValidateDeviceID(%q) = nil, want an error", id)
		}
	}
}

func TestDeviceID(t *testing.T) {
	tests := []struct{ host, want string }{
		{"laptop", "laptop-7f3a"},
		{"Allans-MacBook-Pro.local", "allans-macbook-pro-7f3a"},
		{"my_host name", "my-host-name-7f3a"},
		{"--odd--", "odd-7f3a"},
		{"", "device-7f3a"},
		{"...", "device-7f3a"},
		{"ÉÉÉ", "device-7f3a"},
		{strings.Repeat("h", 80), strings.Repeat("h", 58) + "-7f3a"},
		{strings.Repeat("h", 57) + "-xyz", strings.Repeat("h", 57) + "-7f3a"},
	}
	for _, tt := range tests {
		got := deviceID(tt.host, "7f3a")
		if got != tt.want {
			t.Errorf("deviceID(%q) = %q, want %q", tt.host, got, tt.want)
		}
		if err := ValidateDeviceID(got); err != nil {
			t.Errorf("deviceID(%q) = %q is invalid: %v", tt.host, got, err)
		}
	}
}

func TestGenerateDeviceID(t *testing.T) {
	id, err := GenerateDeviceID()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateDeviceID(id); err != nil {
		t.Fatal(err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", path, got, want)
	}
}
