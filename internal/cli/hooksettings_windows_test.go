//go:build windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// hookSetAccess gives path an access list with full access for the user and SYSTEM
// and, if shared, read access for everyone. New files in a directory inherit it.
func hookSetAccess(t *testing.T, path string, shared bool, protection windows.SECURITY_INFORMATION) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	inherit := ""
	if info.IsDir() {
		inherit = "OICI"
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	list := "D:(A;" + inherit + ";FA;;;" + user.User.Sid.String() + ")(A;" + inherit + ";FA;;;SY)"
	if shared {
		list += "(A;" + inherit + ";0x1200a9;;;WD)"
	}
	sd, err := windows.SecurityDescriptorFromString(list)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|protection, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func hookAccess(t *testing.T, path string) (list string, protected bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	return sd.String(), control&windows.SE_DACL_PROTECTED != 0
}

// When the permissions cannot be kept, the file is not replaced.
func TestHookSettingsNeedTheirPermissions(t *testing.T) {
	_, dir := hookLockFixture(t)
	if err := copyHookAccess(filepath.Join(dir, "missing.json"), filepath.Join(dir, "new.json")); err != nil {
		t.Errorf("a new file has no permissions to keep: %v", err)
	}
	path := filepath.Join(dir, "hooks.json")
	if err := os.WriteFile(path, []byte("{}"), 0666); err != nil {
		t.Fatal(err)
	}
	if err := copyHookAccess(path, filepath.Join(dir, "missing.json")); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("permissions that could not be copied: %v", err)
	}
}

// Other accounts can read a shared checkout. Installing hooks is no reason to take
// that from them.
func TestHookInstallKeepsReadersOfTheFile(t *testing.T) {
	for _, client := range []string{"claude", "codex", "agy", "pi"} {
		t.Run(client, func(t *testing.T) {
			home, dir := hookLockFixture(t)
			path, before := filepath.Join(dir, "hooks.json"), "{}"
			if client == "pi" {
				path, before = filepath.Join(dir, "vecnet-p.ts"), piExtensionMarker+"\n"
			}
			if err := os.WriteFile(path, []byte(before), 0666); err != nil {
				t.Fatal(err)
			}
			hookSetAccess(t, path, true, windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
			want, _ := hookAccess(t, path)
			if !strings.Contains(want, ";;;WD)") {
				t.Fatalf("the file has no other reader: %s", want)
			}
			install := func() (string, error) { return hookLockInstall(t.Context(), home, client, "p", path) }
			if client == "codex" {
				install = func() (string, error) {
					_, errs, err := migrationRun(t, "--settings", path, "--write")
					return errs, err
				}
			}
			if said, err := install(); err != nil {
				t.Fatalf("%v\n%s", err, said)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) == before {
				t.Fatalf("not written: %v", err)
			}
			if got, _ := hookAccess(t, path); got != want {
				t.Errorf("access was %s, is %s", want, got)
			}
		})
	}
}

func TestHookSettingsNewFileTakesPermissionsOfTheDirectory(t *testing.T) {
	_, dir := hookLockFixture(t)
	hookSetAccess(t, dir, true, windows.PROTECTED_DACL_SECURITY_INFORMATION)
	ordinary := filepath.Join(dir, "ordinary.json")
	if err := os.WriteFile(ordinary, []byte("{}"), 0666); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hooks.json")
	if err := writeHookSettings(path, []byte("{}"), 0666, nil); err != nil {
		t.Fatal(err)
	}
	want, _ := hookAccess(t, ordinary)
	if got, _ := hookAccess(t, path); got != want || !strings.Contains(got, ";;;WD)") {
		t.Errorf("access is %s, want %s", got, want)
	}
}

// A file that is closed to others in an open directory stays closed, and its
// replacement is closed before it has the name.
func TestHookSettingsKeepProtection(t *testing.T) {
	_, dir := hookLockFixture(t)
	hookSetAccess(t, dir, true, windows.PROTECTED_DACL_SECURITY_INFORMATION)
	path := filepath.Join(dir, "hooks.json")
	if err := os.WriteFile(path, []byte("{}"), 0666); err != nil {
		t.Fatal(err)
	}
	hookSetAccess(t, path, false, windows.PROTECTED_DACL_SECURITY_INFORMATION)
	want, protected := hookAccess(t, path)
	if !protected {
		t.Skip("this system does not report that an access list is protected, as Wine")
	}
	hookBeforeReplace = func() {
		temporary, err := filepath.Glob(filepath.Join(dir, ".hooks.json.*"))
		if err != nil || len(temporary) != 1 {
			t.Errorf("temporary files: %v %v", temporary, err)
			return
		}
		if got, _ := hookAccess(t, temporary[0]); got != want {
			t.Errorf("access of the temporary file is %s, want %s", got, want)
		}
	}
	t.Cleanup(func() { hookBeforeReplace = nil })
	if err := writeHookSettings(path, []byte(`{"new":1}`), 0666, nil); err != nil {
		t.Fatal(err)
	}
	if got, protected := hookAccess(t, path); got != want || !protected {
		t.Errorf("access is %s, want %s", got, want)
	}
}
