package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Object is a JSON object that keeps its keys in file order, so a patched
// settings file differs from the original only where it was changed. Its
// values are *Object, []any, string, json.Number, bool or nil.
type Object struct {
	keys []string
	vals map[string]any
}

// NewObject returns an empty object.
func NewObject() *Object { return &Object{vals: map[string]any{}} }

// Keys returns the keys in order.
func (o *Object) Keys() []string { return append([]string(nil), o.keys...) }

// Get returns the value of key and whether it is set.
func (o *Object) Get(key string) (any, bool) {
	v, ok := o.vals[key]
	return v, ok
}

// Set sets key, keeping its position when it is already set and appending
// it otherwise.
func (o *Object) Set(key string, v any) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

// Delete removes key.
func (o *Object) Delete(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

// Len returns the number of keys.
func (o *Object) Len() int { return len(o.keys) }

// ParseObject parses data, which must hold exactly one JSON object. Data
// holding only whitespace is an empty object.
func ParseObject(data []byte) (*Object, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return NewObject(), nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected content after the top-level value")
	}
	obj, ok := v.(*Object)
	if !ok {
		return nil, errors.New("the top-level value is not an object")
	}
	return obj, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := NewObject()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, fmt.Errorf("object key %v is not a string", kt)
				}
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				// A duplicate key keeps its first position and its last
				// value, as JSON parsers commonly do.
				obj.Set(key, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return obj, nil
		case '[':
			arr := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return arr, nil
		}
		return nil, fmt.Errorf("unexpected %v", t)
	default:
		return tok, nil
	}
}

// Marshal encodes o with two-space indentation and a final newline,
// without escaping <, > and &.
func (o *Object) Marshal() ([]byte, error) {
	var b bytes.Buffer
	if err := encodeValue(&b, o, ""); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

func encodeValue(b *bytes.Buffer, v any, indent string) error {
	const step = "  "
	switch t := v.(type) {
	case *Object:
		if t.Len() == 0 {
			b.WriteString("{}")
			return nil
		}
		b.WriteString("{\n")
		for i, k := range t.keys {
			b.WriteString(indent + step)
			if err := encodeScalar(b, k); err != nil {
				return err
			}
			b.WriteString(": ")
			if err := encodeValue(b, t.vals[k], indent+step); err != nil {
				return err
			}
			if i < len(t.keys)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString(indent + "}")
	case []any:
		if len(t) == 0 {
			b.WriteString("[]")
			return nil
		}
		b.WriteString("[\n")
		for i, e := range t {
			b.WriteString(indent + step)
			if err := encodeValue(b, e, indent+step); err != nil {
				return err
			}
			if i < len(t)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString(indent + "]")
	default:
		return encodeScalar(b, v)
	}
	return nil
}

func encodeScalar(b *bytes.Buffer, v any) error {
	var s bytes.Buffer
	enc := json.NewEncoder(&s)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	b.Write(bytes.TrimRight(s.Bytes(), "\n"))
	return nil
}

// PatchResult is what PatchJSONFile did.
type PatchResult struct {
	// Path is the file written, after following symbolic links.
	Path string
	// Changed is true when the patch changed the content; with DryRun
	// nothing was written all the same.
	Changed bool
	// Created is true when the file did not exist.
	Created bool
	// Content is the patched content (the original one when unchanged).
	Content []byte
}

// PatchJSONFile reads the JSON object in path (an empty object when the file
// is missing or blank), applies patch to it and, when patch reports a
// change and dryRun is false, replaces the file atomically: it writes a
// temporary file in the same directory with the original permissions (0644
// for a new file) and renames it over the original. A symbolic link is
// followed, so its target is replaced and the link kept. Keys patch does
// not touch keep their order and values. A file that is not a JSON object
// fails without being modified.
func PatchJSONFile(path string, dryRun bool, patch func(*Object) (bool, error)) (PatchResult, error) {
	res := PatchResult{Path: path}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		res.Path = target
	}
	mode := fs.FileMode(0o644)
	data, err := os.ReadFile(res.Path)
	switch {
	case err == nil:
		info, err := os.Stat(res.Path)
		if err != nil {
			return res, err
		}
		mode = info.Mode().Perm()
	case errors.Is(err, fs.ErrNotExist):
		res.Created = true
	default:
		return res, err
	}
	root, err := ParseObject(data)
	if err != nil {
		return res, fmt.Errorf("%s is not valid JSON (%v); fix or move it, it was left unchanged", path, err)
	}
	changed, err := patch(root)
	if err != nil {
		return res, err
	}
	res.Content = data
	if !changed {
		return res, nil
	}
	out, err := root.Marshal()
	if err != nil {
		return res, err
	}
	res.Changed, res.Content = true, out
	if dryRun {
		return res, nil
	}
	return res, writeAtomic(res.Path, out, mode)
}

// writeAtomic replaces path with data through a temporary file in the
// same directory, created with mode.
func writeAtomic(path string, data []byte, mode fs.FileMode) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+strings.TrimPrefix(filepath.Base(path), ".")+".skein-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
