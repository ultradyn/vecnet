// Package localconfig reads and changes local.toml, the settings of this
// machine's local hub. The file belongs to the user: a change touches one line.
package localconfig

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is what the file can switch on.
type Config struct{ UpdatesAuto, WebList bool }

// Load reads the file at path. A missing file or key counts as false, and so
// does everything in a file that cannot be read.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, err
	}
	c, _, err := parse(raw)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Set changes key, "updates.auto" or "web.list", and keeps every other byte. It
// refuses a file in which that takes more than one line.
func Set(path, key string, value bool) error {
	table, name, _ := strings.Cut(key, ".")
	if key != "updates.auto" && key != "web.list" {
		return fmt.Errorf("local.toml has no setting %q", key)
	}
	target, mode := path, fs.FileMode(0o600)
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%s is a symlink to a file that does not exist. Create that file or remove the link", path)
		}
	case err != nil:
		return err
	default:
		if target, err = filepath.EvalSymlinks(path); err != nil {
			return err
		}
		st, err := os.Stat(target)
		if err != nil {
			return err
		}
		mode = st.Mode().Perm()
	}
	_, want, err := parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %w. Correct the file and try again", path, err)
	}
	settings, _ := want[table].(map[string]any)
	if old, _ := settings[name].(bool); old == value {
		return nil
	}
	if settings == nil {
		settings = map[string]any{}
		want[table] = settings
	}
	settings[name] = value
	out := edit(string(raw), table, name, value)
	if _, got, err := parse([]byte(out)); err != nil || !reflect.DeepEqual(got, want) {
		return fmt.Errorf("cannot change only %s in %s. Set it to %t there yourself", key, path, value)
	}
	return replace(target, out, mode)
}

func parse(raw []byte) (c Config, all map[string]any, err error) {
	if err := toml.Unmarshal(raw, &all); err != nil {
		return Config{}, nil, err
	}
	if all == nil {
		all = map[string]any{}
	}
	for key, to := range map[string]*bool{"updates.auto": &c.UpdatesAuto, "web.list": &c.WebList} {
		table, name, _ := strings.Cut(key, ".")
		if all[table] == nil {
			continue
		}
		settings, ok := all[table].(map[string]any)
		if !ok {
			return Config{}, nil, fmt.Errorf("%s must be a table", table)
		}
		if settings[name] == nil {
			continue
		}
		if *to, ok = settings[name].(bool); !ok {
			return Config{}, nil, fmt.Errorf("%s must be true or false", key)
		}
	}
	return c, all, nil
}

var header = regexp.MustCompile(`^\s*\[`)

// edit changes the line of the setting, or adds it below the header of its
// table. It does not know every form of TOML, so the caller checks the result.
func edit(text, table, name string, value bool) string {
	newline := "\n"
	if strings.Contains(text, "\r\n") {
		newline = "\r\n"
	}
	own := regexp.MustCompile(`^\s*\[\s*` + table + `\s*\]\s*(#.*)?\s*$`)
	setting := regexp.MustCompile(`^(\s*` + name + `\s*=\s*)(true|false)\b`)
	line := name + " = " + strconv.FormatBool(value) + newline

	lines := strings.SplitAfter(text, newline)
	at := -1 // the header of the table
	for i, l := range lines {
		switch {
		case own.MatchString(l):
			at = i
		case at >= 0 && header.MatchString(l):
			lines[at] = withEnd(lines[at], newline) + line
			return strings.Join(lines, "")
		case at >= 0 && setting.MatchString(l):
			lines[i] = setting.ReplaceAllString(l, "${1}"+strconv.FormatBool(value))
			return strings.Join(lines, "")
		}
	}
	if at >= 0 {
		lines[at] = withEnd(lines[at], newline) + line
		return strings.Join(lines, "")
	}
	if text != "" {
		text = withEnd(text, newline) + newline
	}
	return text + "[" + table + "]" + newline + line
}

func withEnd(text, newline string) string {
	if strings.HasSuffix(text, newline) {
		return text
	}
	return text + newline
}

// replace writes the file in one step, so that an interrupted write leaves the
// old one.
func replace(path, text string, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(text)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
