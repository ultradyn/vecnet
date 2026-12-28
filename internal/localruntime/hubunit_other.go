//go:build !linux

package localruntime

import (
	"context"
	"errors"

	"github.com/XertroV/vecnet/internal/localapi"
)

// The declarations are those of hubunit_linux.go.
const HubUnitName = "vecnet-local.service"

type HubOptions struct {
	Home, Hub, Version, Path string
	Getenv                   func(string) string
	Run                      func(context.Context, string, ...string) ([]byte, error)
	NoRestart                bool
}

type HubResult struct {
	Unit, UnitSHA256 string
	Changed          bool
}

var errHubNeedsLinux = errors.New(localapi.TextNeedsLinux)

func EnsureHub(context.Context, HubOptions) (HubResult, error) {
	return HubResult{}, errHubNeedsLinux
}
func PreviewHub(context.Context, HubOptions) (HubResult, error) {
	return HubResult{}, errHubNeedsLinux
}
func RestartHub(context.Context, HubOptions) error { return errHubNeedsLinux }
func RemoveHub(context.Context, HubOptions) error  { return errHubNeedsLinux }
