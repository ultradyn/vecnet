package envelope_test

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// Every CLI start and hook run links this package, and almost none validates.
func TestSchemasAreNotCompiledAtInit(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "GODEBUG=inittrace=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %.500s", err, out)
	}
	if !regexp.MustCompile(`(?m)^init \S+ @`).Match(out) {
		t.Fatalf("no init trace in %.500s", out)
	}
	m := regexp.MustCompile(`(?m)^init \S*/internal/envelope @.* (\d+) bytes`).FindSubmatch(out)
	if m == nil {
		return // too little work to be listed
	}
	if n, err := strconv.Atoi(string(m[1])); err != nil || n > 1<<20 {
		t.Fatalf("package init allocates %s bytes", m[1])
	}
}

func TestBrokenSchemaStopsHubStart(t *testing.T) {
	env := testhub.Start(t)
	if _, err := hub.New(env.Hub.DB, env.Hub.Cfg, env.Now.Now); err != nil {
		t.Fatalf("hub.New with the real schema: %v", err)
	}
	envelope.BreakSchema(t)
	if h, err := hub.New(env.Hub.DB, env.Hub.Cfg, env.Now.Now); err == nil || h != nil {
		t.Fatalf("hub.New with a broken schema: hub %t, error %v", h != nil, err)
	}
	// It is a fault of the hub, never of the body being checked.
	var se *envelope.SchemaError
	if err := envelope.Validate("sendRequest", []byte(`{}`)); err == nil || errors.As(err, &se) {
		t.Fatalf("Validate with a broken schema = %v", err)
	}
}
