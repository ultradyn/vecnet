package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/XertroV/vecnet/internal/platform"
)

type codexOptOut struct {
	Config  string `json:"config"`
	Profile string `json:"profile"`
	As      string `json:"as"`
}
type codexOptOuts struct {
	Version  int           `json:"version"`
	Disabled []codexOptOut `json:"disabled"`
}

// valid is what readCodexOptOuts takes. disable() writes nothing else, so that no
// damaged binding can leave a file that stops every later bind and unbind.
func (r codexOptOut) valid() bool {
	return filepath.IsAbs(r.Config) && r.Profile != "" && !strings.ContainsAny(r.Profile, "\x00\r\n") && (r.As == "" || hookID.MatchString(r.As))
}

// All readers/writers hold bindings.json.lock. This is intentionally separate
// from the strict cross-language authority schema: opt-out grants no ownership.
func readCodexOptOuts(authority string) (codexOptOuts, error) {
	file := codexOptOuts{Version: 1, Disabled: []codexOptOut{}}
	raw, err := readPrivateCodexStatus(authority + ".optout")
	if errors.Is(err, os.ErrNotExist) {
		return file, nil
	}
	if err != nil {
		return file, fmt.Errorf("Codex opt-out file %s: %w", authority+".optout", err)
	}
	file = codexOptOuts{} // existing files must supply both version and disabled
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if validateCodexStateJSON(raw) != nil || decoder.Decode(&file) != nil || file.Version != 1 || file.Disabled == nil || len(file.Disabled) > 1024 ||
		slices.ContainsFunc(file.Disabled, func(row codexOptOut) bool { return !row.valid() }) {
		return file, usageErr("invalid Codex opt-out file " + authority + ".optout; move it away, then run `vecnet codex unbind` again for each profile that must stay unbound")
	}
	return file, nil
}
func (f codexOptOuts) disabled(config, profile, as string) bool {
	return slices.Contains(f.Disabled, codexOptOut{config, profile, as})
}
func (f *codexOptOuts) disable(config, profile, as string) {
	if row := (codexOptOut{config, profile, as}); row.valid() && !slices.Contains(f.Disabled, row) {
		f.Disabled = append(f.Disabled, row)
	}
}
func (f *codexOptOuts) enable(config, profile, as string) {
	f.Disabled = slices.DeleteFunc(f.Disabled, func(row codexOptOut) bool { return row == (codexOptOut{config, profile, as}) })
}
func (f codexOptOuts) write(authority string) error {
	if len(f.Disabled) > 1024 {
		return usageErr("Codex opt-out limit reached")
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return writeCodexDurable(authority+".optout", raw)
}

func (a *app) checkCodexEnrollmentOptOut(config, profile, as string) error {
	path, err := codexBindingsPath(a.getenv)
	if err != nil {
		return err
	}
	if err := platform.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	unlock, err := lockCodexAuthority(a.ctx, path, lockPath)
	if err != nil {
		return err
	}
	defer unlock()
	file, err := readCodexOptOuts(path)
	if err != nil {
		return err
	}
	if file.disabled(config, profile, as) {
		return errCodexOptOut
	}
	return nil
}

var errCodexOptOut = errors.New("Codex enrollment disabled by unbind; use explicit addressed codex bind/setup to re-enable")
