package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/XertroV/vecnet/internal/platform"
)

// The managed launcher file is replaced only while it is what the repair read.
func TestLauncherRenameIfAsksCheck(t *testing.T) {
	edited := errors.New("edited")
	for name, tc := range map[string]struct {
		answers []error // of the check, the last one from then on
		want    error
	}{
		"unchanged":             {[]error{nil}, nil},
		"edited":                {[]error{edited}, edited},
		"changing, then not":    {[]error{platform.ErrChanging, platform.ErrChanging, nil}, nil},
		"changing, then edited": {[]error{platform.ErrChanging, edited}, edited},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, file := range []string{"next", "target"} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			root := &launcherRoot{Root: raw}
			defer root.Close()
			asked := 0
			err = root.RenameIf("next", "target", func() error {
				asked++
				return tc.answers[min(asked, len(tc.answers))-1]
			})
			if !errors.Is(err, tc.want) || asked < len(tc.answers) {
				t.Fatalf("asked %d times: %v, want %v", asked, err, tc.want)
			}
			want := "target"
			if tc.want == nil {
				want = "next"
			}
			if got := string(launcherTestRead(t, filepath.Join(dir, "target"))); got != want {
				t.Fatalf("the file holds %q, want %q", got, want)
			}
		})
	}
}
