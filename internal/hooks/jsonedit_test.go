package hooks

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseObjectRoundTrip(t *testing.T) {
	in := `{
  "zeta": 1.50,
  "alpha": {
    "b": [1, "x <&>", true, null, {}],
    "a": []
  },
  "big": 12345678901234567890
}
`
	obj, err := ParseObject([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(obj.Keys(), ","); got != "zeta,alpha,big" {
		t.Errorf("keys = %s, want file order", got)
	}
	out, err := obj.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "zeta": 1.50,
  "alpha": {
    "b": [
      1,
      "x <&>",
      true,
      null,
      {}
    ],
    "a": []
  },
  "big": 12345678901234567890
}
`
	if string(out) != want {
		t.Errorf("Marshal =\n%s\nwant\n%s", out, want)
	}
}

func TestParseObjectRejects(t *testing.T) {
	for _, in := range []string{`{`, `[]`, `"x"`, `{"a":1} {}`, `{"a":1,}`, `{a:1}`} {
		if _, err := ParseObject([]byte(in)); err == nil {
			t.Errorf("ParseObject(%q) succeeded", in)
		}
	}
	obj, err := ParseObject([]byte(" \n"))
	if err != nil || obj.Len() != 0 {
		t.Errorf("blank = %v, %v; want an empty object", obj, err)
	}
}

func TestObjectSetDelete(t *testing.T) {
	o := NewObject()
	o.Set("a", "1")
	o.Set("b", "2")
	o.Set("a", "3")
	o.Delete("missing")
	if got := strings.Join(o.Keys(), ","); got != "a,b" {
		t.Errorf("keys = %s", got)
	}
	o.Delete("a")
	if v, ok := o.Get("a"); ok || v != nil || o.Len() != 1 {
		t.Errorf("after delete: %v %v %d", v, ok, o.Len())
	}
}

func setKey(k, v string) func(*Object) (bool, error) {
	return func(o *Object) (bool, error) {
		if cur, _ := o.Get(k); cur == v {
			return false, nil
		}
		o.Set(k, v)
		return true, nil
	}
}

func TestPatchJSONFileKeepsModeAndKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"b": 1, "a": {"x": 2}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := PatchJSONFile(path, false, setKey("c", "new"))
	if err != nil || !res.Changed || res.Created {
		t.Fatalf("PatchJSONFile = %+v, %v", res, err)
	}
	got, _ := os.ReadFile(path)
	want := "{\n  \"b\": 1,\n  \"a\": {\n    \"x\": 2\n  },\n  \"c\": \"new\"\n}\n"
	if string(got) != want {
		t.Errorf("file =\n%s\nwant\n%s", got, want)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %v, want 0600", info.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("directory holds %d entries, want no temporary file left", len(entries))
	}
}

func TestPatchJSONFileUnchangedAndDryRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	orig := `{"c":"new"}`
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := PatchJSONFile(path, false, setKey("c", "new"))
	if err != nil || res.Changed {
		t.Fatalf("unchanged patch = %+v, %v", res, err)
	}
	res, err = PatchJSONFile(path, true, setKey("c", "other"))
	if err != nil || !res.Changed || !strings.Contains(string(res.Content), `"other"`) {
		t.Fatalf("dry run = %+v, %v", res, err)
	}
	if got, _ := os.ReadFile(path); string(got) != orig {
		t.Errorf("file = %s, want it untouched", got)
	}
}

func TestPatchJSONFileCreates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "settings.json")
	res, err := PatchJSONFile(path, false, setKey("a", "b"))
	if err != nil || !res.Created || !res.Changed {
		t.Fatalf("PatchJSONFile = %+v, %v", res, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "{\n  \"a\": \"b\"\n}\n" {
		t.Errorf("file = %q", got)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o644 {
			t.Errorf("mode = %v, want 0644", info.Mode().Perm())
		}
	}
}

func TestPatchJSONFileRefusesInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	bad := `{"a": 1,, }`
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	_, err := PatchJSONFile(path, false, func(*Object) (bool, error) { called = true; return true, nil })
	if err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("err = %v, want invalid JSON", err)
	}
	if called {
		t.Error("patch ran on an invalid file")
	}
	if got, _ := os.ReadFile(path); string(got) != bad {
		t.Errorf("file = %s, want it untouched", got)
	}
}

func TestPatchJSONFileFollowsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles.json")
	link := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchJSONFile(link, false, setKey("a", "b")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("link replaced: %v %v", info, err)
	}
	if got, _ := os.ReadFile(target); !strings.Contains(string(got), `"a": "b"`) {
		t.Errorf("target = %s", got)
	}
}
