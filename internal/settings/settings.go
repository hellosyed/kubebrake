// Package settings adds the hook to a Claude Code settings file, and takes it
// out again. Everything else in the file stays as it is.
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	name    = "kubebrake"
	event   = "PreToolUse"
	matcher = "Bash|Monitor|PowerShell"
)

// Path returns the user's settings file.
func Path(env map[string]string) string {
	dir := env["CLAUDE_CONFIG_DIR"]
	if dir == "" {
		dir = filepath.Join(env["HOME"], ".claude")
	}
	return filepath.Join(dir, "settings.json")
}

// object is a JSON object that keeps the order of its fields.
type object []field

type field struct {
	key   string
	value json.RawMessage
}

func (o *object) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("expected a JSON object")
	}
	*o = nil
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return err
		}
		*o = append(*o, field{key, v})
	}
	return nil
}

func (o object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		key, err := encode(f.key)
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(f.value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// encode is json.Marshal without turning && into \u0026\u0026.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

func (o object) get(key string, into any) error {
	for _, f := range o {
		if f.key == key {
			if err := json.Unmarshal(f.value, into); err != nil {
				return fmt.Errorf("%q: %w", key, err)
			}
		}
	}
	return nil
}

// set changes a field, or removes it if the value is nil.
func (o object) set(key string, value any) (object, error) {
	i := slices.IndexFunc(o, func(f field) bool { return f.key == key })
	if value == nil {
		if i >= 0 {
			o = slices.Delete(o, i, i+1)
		}
		return o, nil
	}
	raw, err := encode(value)
	if err != nil {
		return nil, err
	}
	if i >= 0 {
		o[i].value = raw
		return o, nil
	}
	return append(o, field{key, raw}), nil
}

type handler struct {
	Type      string   `json:"type"`
	Command   string   `json:"command"`
	Args      []string `json:"args"`
	Timeout   int      `json:"timeout"`
	OnFailure string   `json:"onFailure"`
}

// Install adds the hook, or updates it if it is there already. It tells whether
// the file changed.
func Install(file, program string) (bool, error) {
	return edit(file, func(groups []object) ([]object, error) {
		groups, err := without(groups)
		if err != nil {
			return nil, err
		}
		var group object
		if group, err = group.set("matcher", matcher); err != nil {
			return nil, err
		}
		// Claude Code lets a command run if a hook fails. "block" turns that around.
		h := handler{Type: "command", Command: program, Args: []string{"hook"}, Timeout: 10, OnFailure: "block"}
		if group, err = group.set("hooks", []handler{h}); err != nil {
			return nil, err
		}
		return append(groups, group), nil
	})
}

// Uninstall removes the hook.
func Uninstall(file string) (bool, error) {
	return edit(file, without)
}

// without removes this program's handlers, and the groups that are empty then.
func without(groups []object) ([]object, error) {
	var out []object
	for _, group := range groups {
		var handlers []json.RawMessage
		if err := group.get("hooks", &handlers); err != nil {
			return nil, err
		}
		kept := slices.DeleteFunc(slices.Clone(handlers), ours)
		if len(kept) == len(handlers) {
			out = append(out, group)
			continue
		}
		if len(kept) == 0 {
			continue
		}
		group, err := group.set("hooks", kept)
		if err != nil {
			return nil, err
		}
		out = append(out, group)
	}
	return out, nil
}

func ours(raw json.RawMessage) bool {
	var h handler
	if err := json.Unmarshal(raw, &h); err != nil {
		return false
	}
	return strings.TrimSuffix(filepath.Base(h.Command), ".exe") == name && slices.Equal(h.Args, []string{"hook"})
}

func edit(file string, change func([]object) ([]object, error)) (bool, error) {
	// Settings are often a link into a dotfiles folder. Keep the link.
	if real, err := filepath.EvalSymlinks(file); err == nil {
		file = real
	}
	mode := fs.FileMode(0o600)
	data, err := os.ReadFile(file) //nolint:gosec // the user chose the file
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	default:
		info, err := os.Stat(file)
		if err != nil {
			return false, err
		}
		mode = info.Mode().Perm()
	}

	var root, hooks object
	var groups []object
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &root); err != nil {
			return false, fmt.Errorf("%s: %w. Nothing was changed", file, err)
		}
	}
	if err := errors.Join(root.get("hooks", &hooks), hooks.get(event, &groups)); err != nil {
		return false, fmt.Errorf("%s: %w. Nothing was changed", file, err)
	}
	before, err := encode(groups)
	if err != nil {
		return false, err
	}
	if groups, err = change(groups); err != nil {
		return false, fmt.Errorf("%s: %w. Nothing was changed", file, err)
	}
	after, err := encode(groups)
	if err != nil {
		return false, err
	}
	if bytes.Equal(before, after) {
		return false, nil
	}

	if hooks, err = hooks.set(event, orNil(groups)); err != nil {
		return false, err
	}
	if root, err = root.set("hooks", orNil(hooks)); err != nil {
		return false, err
	}
	compact, err := encode(root)
	if err != nil {
		return false, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		return false, err
	}
	pretty.WriteByte('\n')
	return true, replace(file, pretty.Bytes(), mode)
}

// orNil turns an empty list into nil, so that the field goes away.
func orNil[S ~[]E, E any](s S) any {
	if len(s) == 0 {
		return nil
	}
	return s
}

// replace writes a file in one step, so that a crash can't leave half of it.
func replace(file string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".settings-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}
