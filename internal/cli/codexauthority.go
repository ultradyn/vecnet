package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/XertroV/vecnet/internal/platform"
)

// Delivery requires the complete authority to be well formed and free of
// conflicts; no invalid row may be skipped in favor of a seemingly valid owner.
// Whether a row's own paths still exist matters to that row only (codexOwner
// checks it): with its paths gone it still reserves its recipient here.
func readCodexAuthority(path string) (codexBindingsFile, error) {
	var file codexBindingsFile
	raw, err := readPrivateCodexStatus(path)
	if err != nil {
		return file, err
	}
	node, err := parseJSONNode(raw)
	if err != nil {
		return file, err
	}
	if !codexAuthorityShape(node) {
		return file, usageErr("invalid Codex ownership schema")
	}
	if json.Unmarshal(raw, &file) != nil || file.Version != 1 || file.Bindings == nil || len(file.Bindings) > 1024 {
		return file, usageErr("invalid Codex ownership file")
	}
	taken := map[string]string{}
	for i, b := range file.Bindings {
		u, err := url.Parse(b.Hub)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
			!codexGeneration.MatchString(b.Generation) || !codexThreadID.MatchString(b.ThreadID) ||
			strings.TrimSpace(b.Profile) == "" || len(b.Profile) > 4096 || strings.ContainsAny(b.Profile, "\x00\r\n") || !hookID.MatchString(b.Caller) || (b.As != "" && !hookID.MatchString(b.As)) ||
			!filepath.IsAbs(b.ConfigPath) || !filepath.IsAbs(b.CodexHome) || b.CreatedAt.IsZero() || !b.ExpiresAt.After(b.CreatedAt) || b.IdleDormantHours < 0 {
			return file, usageErr(fmt.Sprintf("legacy or invalid Codex binding in row %d; see `vecnet codex bindings`, then unbind it and bind again", i+1))
		}
		for _, key := range []string{
			"recipient\n" + normalizeHub(b.Hub) + "\n" + codexRecipient(b),
			// A path that was moved can lead to the one of another row by now.
			"thread\n" + codexResolvedPath(b.CodexHome) + "\n" + b.ThreadID,
			// State remains keyed by config directory/profile/as for compatibility.
			"state\n" + codexResolvedPath(filepath.Dir(b.ConfigPath)) + "\n" + b.Profile + "\n" + b.As,
		} {
			if other, ok := taken[key]; ok {
				return file, usageErr(fmt.Sprintf("conflicting Codex ownership: profiles %s and %s are bound to one %s; see `vecnet codex bindings`, then unbind one of them", other, b.Profile, key[:strings.Index(key, "\n")]))
			}
			taken[key] = b.Profile
		}
	}
	return file, nil
}

// codexPathProblem says why a stored path is no longer the one that was bound,
// or "".
func codexPathProblem(what, path string, dir bool) string {
	switch {
	case path == "": // Releases before v0.2.2 wrote no config path.
		return "the binding has no " + what
	case !filepath.IsAbs(path):
		return what + " " + path + " is not an absolute path"
	}
	resolved, err := canonicalCodexPath(path)
	var info os.FileInfo
	if err == nil {
		info, err = os.Stat(path)
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return what + " " + path + " is missing"
	case err != nil:
		return what + " " + path + " cannot be read"
	case resolved != path:
		return what + " " + path + " now leads to " + resolved
	case dir && !info.IsDir():
		return what + " " + path + " is not a directory"
	case !dir && !info.Mode().IsRegular():
		return what + " " + path + " is not a regular file"
	}
	return ""
}

func codexConfigProblem(b codexBinding) string {
	if b.ConfigPath == "" {
		return codexPathProblem("config path", "", false)
	}
	return codexPathProblem("config file", b.ConfigPath, false)
}

// codexRowProblem names what is wrong with a binding's paths, or is "".
func codexRowProblem(b codexBinding) string {
	if problem := codexConfigProblem(b); problem != "" {
		return problem
	}
	return codexPathProblem("Codex home", b.CodexHome, true)
}

// codexRowHint is codexRowProblem with the command that clears the binding.
// config is the caller's own, authority the bindings file.
func codexRowHint(b codexBinding, config, authority string) string {
	problem := codexRowProblem(b)
	if problem == "" {
		return ""
	}
	if codexHasPending(authority, b) {
		return problem + "; restore it: `vecnet codex unbind` is refused while its last send is unresolved"
	}
	home, note := pathWord(b.CodexHome, "DIR")
	command := fmt.Sprintf("`vecnet codex unbind --thread %s --codex-home %s`%s", b.ThreadID, home, note)
	if b.ConfigPath != config && codexConfigProblem(b) == "" { // Only its own config may unbind a row whose config still works.
		command += " with VECNET_CONFIG set to " + b.ConfigPath
	}
	if !filepath.IsAbs(b.ConfigPath) || !filepath.IsAbs(b.CodexHome) { // No path that could be restored.
		return problem + "; remove the binding with " + command
	}
	return problem + "; restore it, or remove the binding with " + command
}

// codexRowError marks a binding whose own config or Codex home is gone. It
// admits no delivery, but its identity did not change: it works again once the
// path is back.
type codexRowError struct{ error }

func (e codexRowError) Unwrap() error { return e.error }

func codexRowUsable(b codexBinding, config, authority string) error {
	if hint := codexRowHint(b, config, authority); hint != "" {
		return codexRowError{usageErr(fmt.Sprintf("Codex binding of profile %s to thread %s cannot be used: %s", b.Profile, b.ThreadID, hint))}
	}
	return nil
}

// codexResolvedPath resolves what exists of a path, so that a deleted config or
// home can still be compared. Unlike canonicalLocalSetupPath it has an answer for
// every path, such as one that ends in a dangling symlink.
func codexResolvedPath(path string) string {
	path, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	tail := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if resolved, err := platform.Canonical(dir); err == nil {
			return filepath.Join(resolved, tail)
		}
		if filepath.Dir(dir) == dir {
			return path
		}
		tail = filepath.Join(filepath.Base(dir), tail)
	}
}

// codexSamePath compares a stored path with one that the caller gave. A stored
// path that is empty or relative names no place, least of all the current directory.
func codexSamePath(stored, given string) bool {
	return stored == given || filepath.IsAbs(stored) && codexResolvedPath(stored) == codexResolvedPath(given)
}

// encoding/json accepts case-insensitive struct keys and null scalars. Reject
// those before decoding so Go and the connector cannot read different owners.
func codexAuthorityShape(n *jsonNode) bool {
	if n == nil || n.kind != '{' || n.member("version") == nil {
		return false
	}
	for _, raw := range n.keys {
		var key string
		if json.Unmarshal(raw, &key) != nil || (key != "version" && key != "bindings") {
			return false
		}
	}
	rows := n.member("bindings")
	if rows == nil || rows.kind != '[' || len(rows.vals) > 1024 {
		return false
	}
	for _, row := range rows.vals {
		if row.kind != '{' {
			return false
		}
		for _, key := range []string{"config_path", "generation", "profile", "hub", "caller", "codex_home", "thread_id", "created_at", "expires_at"} {
			v := row.member(key)
			if v == nil || v.kind != 's' || len(v.raw) == 0 || v.raw[0] != '"' {
				return false
			}
		}
		for i, raw := range row.keys {
			var key string
			if json.Unmarshal(raw, &key) != nil {
				return false
			}
			v := row.vals[i]
			switch key {
			case "config_path", "generation", "profile", "hub", "caller", "codex_home", "thread_id", "created_at", "expires_at", "as":
				if v.kind != 's' || len(v.raw) == 0 || v.raw[0] != '"' {
					return false
				}
			case "attended":
				if !bytes.Equal(v.raw, []byte("true")) && !bytes.Equal(v.raw, []byte("false")) {
					return false
				}
			case "idle_dormant_hours":
				var value float64
				if bytes.Equal(v.raw, []byte("null")) || json.Unmarshal(v.raw, &value) != nil {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}
