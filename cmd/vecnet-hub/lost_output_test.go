package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/store"
)

// cutWriter takes left bytes and then fails, like a disk that is full or a pipe whose reader has gone.
type cutWriter struct {
	bytes.Buffer
	left int
}

var errCut = errors.New("no space left")

func (w *cutWriter) Write(p []byte) (int, error) {
	n := min(len(p), w.left)
	w.left -= n
	w.Buffer.Write(p[:n])
	if n < len(p) {
		return n, errCut
	}
	return n, nil
}

// endingWriter takes everything and ends the command's context, so that the commit behind the output fails.
type endingWriter struct {
	bytes.Buffer
	end func()
}

func (w *endingWriter) Write(p []byte) (int, error) {
	defer w.end()
	return w.Buffer.Write(p)
}

var operatorSecretRE = regexp.MustCompile(`vn_operator_\S+`)

// storedOperators counts what init stores (a principal, a peer, a credential and an audit entry), and resolves secret when it is not empty.
func storedOperators(t *testing.T, dir, secret string) (rows int, works bool) {
	t.Helper()
	db, err := store.Open(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM principals) + (SELECT count(*) FROM peers) + (SELECT count(*) FROM credentials) +
		(SELECT count(*) FROM audit WHERE action = 'operator_init')`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		_, err := (&auth.Resolver{DB: db}).Resolve(context.Background(), secret)
		works = err == nil
	}
	return rows, works
}

// The operator's secret is shown once, and nothing makes another one without it. So init stores the
// operator only when the output was written, and can be repeated otherwise.
func TestInitWithoutOutputCreatesNothing(t *testing.T) {
	ctx := context.Background()
	var whole bytes.Buffer
	if err := runInit(ctx, t.TempDir(), "Someone", &whole); err != nil {
		t.Fatal(err)
	}
	secretEnd := operatorSecretRE.FindStringIndex(whole.String())[1]
	dir := t.TempDir()
	for _, taken := range []int{0, 20, secretEnd - 5, secretEnd, whole.Len() - 1} {
		out := &cutWriter{left: taken}
		err := runInit(ctx, dir, "Someone", out)
		if !errors.Is(err, errCut) || !strings.Contains(err.Error(), "the operator was not created") || !strings.Contains(err.Error(), "run init again") {
			t.Fatalf("%d bytes taken: %v", taken, err)
		}
		if out.Len() != taken {
			t.Fatalf("%d bytes taken: got %d", taken, out.Len())
		}
		secret := operatorSecretRE.FindString(out.String())
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Fatalf("%d bytes taken: the message repeats the secret", taken)
		}
		if rows, works := storedOperators(t, dir, secret); rows != 0 || works {
			t.Fatalf("%d bytes taken: %d rows stored, the secret in the output works: %v", taken, rows, works)
		}
	}
	var out bytes.Buffer
	if err := runInit(ctx, dir, "Someone", &out); err != nil {
		t.Fatal(err)
	}
	if rows, works := storedOperators(t, dir, operatorSecretRE.FindString(out.String())); rows != 4 || !works {
		t.Fatalf("init after the lost outputs: %d rows, the secret works: %v\n%s", rows, works, out.String())
	}
	// Nothing is lost with this output, so nothing is said about it.
	if err := runInit(ctx, dir, "Someone", &cutWriter{}); !errors.Is(err, errCut) || strings.Contains(err.Error(), "not created") {
		t.Fatalf("lost output of a repeated init: %v", err)
	}
}

func TestInitNotStoredBehindItsOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	out := &endingWriter{end: cancel}
	err := runInit(ctx, dir, "Someone", out)
	if err == nil || !strings.Contains(err.Error(), "with the same operator peer") {
		t.Fatalf("init whose commit fails: %v", err)
	}
	secret := operatorSecretRE.FindString(out.String())
	if secret == "" || strings.Contains(err.Error(), secret) {
		t.Fatalf("output %q, error %v", out.String(), err)
	}
	if rows, works := storedOperators(t, dir, secret); rows != 0 || works {
		t.Fatalf("%d rows stored, the secret works: %v", rows, works)
	}
}

// Whoever sees an error repeats the command, and a second rotation cuts off the clients that hold the first key.
func TestIdentityRotateWithoutOutputChangesNothing(t *testing.T) {
	dir := t.TempDir()
	show := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := run(context.Background(), []string{"identity", "show", "--data-dir", dir}, &out, noEnv); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	args := []string{"identity", "rotate", "--data-dir", dir, "--yes"}
	before := show()
	for _, taken := range []int{0, 30, 100} {
		err := run(context.Background(), args, &cutWriter{left: taken}, noEnv)
		if !errors.Is(err, errCut) || !strings.Contains(err.Error(), "the identity was not rotated") {
			t.Fatalf("%d bytes taken: %v", taken, err)
		}
		if after := show(); after != before {
			t.Fatalf("%d bytes taken: the identity changed\nbefore %s\nafter %s", taken, before, after)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := run(ctx, args, &endingWriter{end: cancel}, noEnv); err == nil || !strings.Contains(err.Error(), "identity show") {
		t.Fatalf("rotation whose commit fails: %v", err)
	}
	if after := show(); after != before {
		t.Fatalf("a rotation that was not stored changed the identity\nbefore %s\nafter %s", before, after)
	}
	var out bytes.Buffer
	if err := run(context.Background(), args, &out, noEnv); err != nil {
		t.Fatal(err)
	}
	var oldFP, newFP string
	if _, err := fmt.Sscanf(out.String(), "old %s\nnew %s\n", &oldFP, &newFP); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	if after := show(); !strings.Contains(before, "fingerprint "+oldFP+"\n") || !strings.Contains(after, "fingerprint "+newFP+"\n") {
		t.Fatalf("rotated from %s to %s\nbefore %s\nafter %s", oldFP, newFP, before, after)
	}
}
