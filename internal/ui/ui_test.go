package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyAddsOnlyExactHTTPSOrigins(t *testing.T) {
	const r2 = "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com"
	got := Policy(r2, r2)
	want := "connect-src 'self' " + r2 + ";"
	if !strings.Contains(got, want) || strings.Count(got, r2) != 1 {
		t.Fatalf("Policy(r2) = %q, want one %q", got, want)
	}
	if strings.Replace(got, " "+r2, "", 1) != CSP {
		t.Fatalf("Policy changed more than connect-src: %q", got)
	}
	for _, bad := range []string{
		"", "*", "https://*.r2.cloudflarestorage.com", "http://acct.r2.cloudflarestorage.com",
		"https://acct.r2.cloudflarestorage.com/", "https://acct.r2.cloudflarestorage.com/bucket",
		"https://acct.r2.cloudflarestorage.com?x=1", "https://user@acct.r2.cloudflarestorage.com",
		"https://acct.r2.cloudflarestorage.com; script-src *", "https://a.example https://b.example",
		"'unsafe-inline'", "data:", "blob:", "javascript:alert(1)", "https://acct.r2.cloudflarestorage.com#x",
		"HTTPS://acct.r2.cloudflarestorage.com",
	} {
		if p := Policy(bad); p != CSP {
			t.Fatalf("Policy(%q) widened the policy: %q", bad, p)
		}
	}
	if Policy() != CSP {
		t.Fatal("no origins must leave the policy unchanged")
	}
}

func TestHandlerServesThePolicy(t *testing.T) {
	const r2 = "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com"
	for _, tc := range []struct {
		connect []string
		want    string
	}{{nil, CSP}, {[]string{r2}, Policy(r2)}} {
		rec := httptest.NewRecorder()
		Handler("", tc.connect...).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /ui/ = %d", rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != tc.want {
			t.Fatalf("CSP = %q, want %q", got, tc.want)
		}
		if strings.Contains(rec.Header().Get("Content-Security-Policy"), "*") {
			t.Fatal("CSP carries a wildcard")
		}
	}
}

// get sends one request to h, with If-None-Match when inm is not empty.
func get(h http.Handler, method, path, inm string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if inm != "" {
		req.Header.Set("If-None-Match", inm)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// mustSecure fails unless rec carries the three headers every answer has.
func mustSecure(t *testing.T, rec *httptest.ResponseRecorder, what string) {
	t.Helper()
	for k, want := range map[string]string{
		"Content-Security-Policy": CSP, "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("%s: %s = %q, want %q", what, k, got, want)
		}
	}
}

// mustNotStore fails when a browser could keep rec or revalidate it.
func mustNotStore(t *testing.T, rec *httptest.ResponseRecorder, what string) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("%s: Cache-Control = %q, want no-store", what, got)
	}
	if got := rec.Header().Get("ETag"); got != "" {
		t.Errorf("%s: ETag = %q, want none", what, got)
	}
}

// Every embedded file but the page is stored by the browser and revalidated on
// each load: its ETag is the content's hash, so a new handler (a restarted hub)
// answers 304 for an unchanged file, and a changed one never matches.
func TestEmbeddedFilesRevalidate(t *testing.T) {
	first, restarted := Handler(""), Handler("")
	names, err := fs.Glob(Files(), "*")
	if err != nil || len(names) < 2 {
		t.Fatalf("embedded files: %v, %v", names, err)
	}
	for _, name := range names {
		if name == "index.html" {
			continue // TestPageIsNotStored
		}
		path := "/ui/" + name
		rec := get(first, http.MethodGet, path, "")
		sum := sha256.Sum256(rec.Body.Bytes())
		tag := `"` + hex.EncodeToString(sum[:]) + `"`
		if rec.Code != http.StatusOK || rec.Header().Get("ETag") != tag {
			t.Errorf("GET %s = %d, ETag %q, want 200 with %s", path, rec.Code, rec.Header().Get("ETag"), tag)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("GET %s: Cache-Control = %q, want no-cache", path, got)
		}
		mustSecure(t, rec, "GET "+path)

		// A proxy that compresses on the way out weakens the tag, and a
		// browser may send several.
		for _, inm := range []string{tag, "W/" + tag, `"other", W/` + tag} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				what := method + " " + path + " If-None-Match " + inm
				rec := get(restarted, method, path, inm)
				if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
					t.Errorf("%s = %d with %d bytes, want an empty 304", what, rec.Code, rec.Body.Len())
				}
				if rec.Header().Get("ETag") != tag || rec.Header().Get("Cache-Control") != "no-cache" {
					t.Errorf("%s: ETag %q, Cache-Control %q", what, rec.Header().Get("ETag"), rec.Header().Get("Cache-Control"))
				}
				mustSecure(t, rec, what)
			}
		}
		if rec := get(restarted, http.MethodGet, path, `"`+strings.Repeat("0", 64)+`"`); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("GET %s with another version's ETag = %d with %d bytes, want the file", path, rec.Code, rec.Body.Len())
		}
	}
}

// The page is never stored: a browser that may keep it brings the running page
// back on Back, still signed in after Sign out. It answers in full even to a
// browser that names its hash.
func TestPageIsNotStored(t *testing.T) {
	h := Handler("")
	page, err := fs.ReadFile(Files(), "index.html")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(page)
	tag := `"` + hex.EncodeToString(sum[:]) + `"`
	for _, path := range []string{"/ui/", "/ui/?from=mail"} {
		for _, inm := range []string{"", tag, "W/" + tag} {
			for method, size := range map[string]int{http.MethodGet: len(page), http.MethodHead: 0} {
				what := method + " " + path + " If-None-Match " + inm
				rec := get(h, method, path, inm)
				if rec.Code != http.StatusOK || rec.Body.Len() != size {
					t.Errorf("%s = %d with %d bytes, want 200 with %d", what, rec.Code, rec.Body.Len(), size)
				}
				mustNotStore(t, rec, what)
				mustSecure(t, rec, what)
			}
		}
	}
}

// Redirects and 404s say nothing about a file's content, so they are never
// stored, whatever the request claims to hold.
func TestRedirectsAndNotFoundAreNotStored(t *testing.T) {
	h := Handler("")
	tag := get(h, http.MethodGet, "/ui/app.js", "").Header().Get("ETag")
	for path, code := range map[string]int{
		"/ui": http.StatusMovedPermanently, "/ui/index.html": http.StatusMovedPermanently,
		"/ui/nope.js": http.StatusNotFound, "/ui/sub/app.js": http.StatusNotFound,
		"/ui/.hidden": http.StatusNotFound, "/ui/app.js/": http.StatusNotFound,
	} {
		for _, inm := range []string{"", "*", tag} {
			what := "GET " + path + " If-None-Match " + inm
			rec := get(h, http.MethodGet, path, inm)
			if rec.Code != code {
				t.Errorf("%s = %d, want %d", what, rec.Code, code)
			}
			mustNotStore(t, rec, what)
			mustSecure(t, rec, what)
		}
	}
}

// The dev directory is read on every request and never stored, so an edit
// shows on refresh.
func TestDevDirIsNotStored(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"index.html", "app.js"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("// v1 of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := Handler(dir)
	embedded := get(Handler(""), http.MethodGet, "/ui/app.js", "").Header().Get("ETag")
	for path, code := range map[string]int{
		"/ui/": http.StatusOK, "/ui/app.js": http.StatusOK, "/ui/index.html": http.StatusMovedPermanently, "/ui/base.css": http.StatusNotFound,
	} {
		rec := get(h, http.MethodGet, path, embedded)
		if rec.Code != code {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, code)
		}
		mustNotStore(t, rec, "dev dir GET "+path)
		mustSecure(t, rec, "dev dir GET "+path)
	}
}
