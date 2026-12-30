package hubid

import "testing"

func TestUnspecifiedHost(t *testing.T) {
	for raw, want := range map[string]bool{
		"http://0.0.0.0:45752": true, "http://0.0.0.0.:45752": true, "https://0.0.0.0": true, "http://[::]:45752": true, "http://[::ffff:0.0.0.0]": true,
		"http://127.0.0.1:45752": false, "http://[::1]": false, "http://10.0.0.0": false, "https://hub.example": false, "http://0.example": false, "http://[::": false, "": false,
	} {
		if got := UnspecifiedHost(raw); got != want {
			t.Errorf("UnspecifiedHost(%q) = %v", raw, got)
		}
	}
}
