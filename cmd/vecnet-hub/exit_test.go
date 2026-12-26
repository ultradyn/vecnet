package main

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestHelpIsNoFailure(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"init", "--help"}, {"identity", "show", "--help"}} {
		var out, errs bytes.Buffer
		err := run(context.Background(), args, &out, noEnv)
		if code := exitCode(err, &errs); code != 0 || errs.Len() != 0 {
			t.Errorf("%q: exit %d, stderr %q", args, code, errs.String())
		}
	}
	var errs bytes.Buffer
	if code := exitCode(errors.New("no such thing"), &errs); code != 1 || errs.String() != "vecnet-hub: no such thing\n" {
		t.Errorf("a failure: exit %d, stderr %q", code, errs.String())
	}
	if code := exitCode(nil, &errs); code != 0 {
		t.Errorf("success: exit %d", code)
	}
}
