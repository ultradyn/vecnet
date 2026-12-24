// Package ui serves the operator's web inbox (plan Task 19): a plain
// HTML/JS/CSS page with no build step, embedded in the hub binary and
// mounted under /ui/. The page itself is public; it asks the operator for
// their secret and sends it only as a bearer header to /v1/*.
package ui

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
)

//go:embed static
var static embed.FS

// CSP confines the page to the hub's own origin and forbids inline script
// and style, so every script and stylesheet is a file under static/. Image
// thumbnails are fetched with the bearer and shown from blob object URLs.
const CSP = "default-src 'self'; connect-src 'self'; script-src 'self'; style-src 'self'; " +
	"img-src 'self' data: blob:; font-src 'self'; object-src 'none'; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'"

// Policy is CSP with connect-src widened by exactly the given origins: the
// hub's configured R2 S3 endpoint, which the page PUTs to and GETs from with
// short signed URLs (R2 blobs plan, Task 7). Only a bare https origin is
// accepted, scheme and host with no path, query, credentials or wildcard;
// anything else is dropped, so the policy can never widen past one host.
func Policy(connect ...string) string {
	var extra []string
	seen := map[string]bool{}
	for _, origin := range connect {
		if exactOrigin(origin) && !seen[origin] {
			seen[origin] = true
			extra = append(extra, origin)
		}
	}
	if len(extra) == 0 {
		return CSP
	}
	return strings.Replace(CSP, "connect-src 'self';", "connect-src 'self' "+strings.Join(extra, " ")+";", 1)
}

func exactOrigin(s string) bool {
	if s == "" || strings.ContainsAny(s, "*'\";, \t\r\n") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Opaque == "" &&
		u.Path == "" && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery && u.Scheme+"://"+u.Host == s
}

// Files returns the embedded UI files, rooted at the directory holding
// index.html.
func Files() fs.FS {
	sub, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // the embed pattern guarantees the directory exists
	}
	return sub
}

// notFound writes 404 with the §2 error envelope. The body is fixed, so it
// is written directly (httpapi, which owns writeError, imports this package).
func notFound(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"no such file","details":{}}}` + "\n"))
}

// etags returns the strong ETag of every file in files, by name: the SHA-256
// of its content, so it survives a hub restart and changes with the file.
func etags(files fs.FS) map[string]string {
	names, err := fs.Glob(files, "*")
	if err != nil {
		panic(err) // the pattern is valid
	}
	tags := make(map[string]string, len(names))
	for _, name := range names {
		b, err := fs.ReadFile(files, name)
		if err != nil {
			panic(err) // an embedded file is always readable
		}
		sum := sha256.Sum256(b)
		tags[name] = `"` + hex.EncodeToString(sum[:]) + `"`
	}
	return tags
}

// Handler serves the UI for requests whose path starts with /ui/. devDir ""
// serves the embedded files. A browser may keep all but the page itself, and
// revalidates them on each load or reload (ETag and no-cache), so an unchanged
// file costs a 304 and an updated hub shows. The page is no-store, which also
// keeps it out of the browser's back/forward cache: Back after Sign out must
// not bring a signed-in page back. Back does not revalidate, so after a hub
// update it shows the new page with the scripts and styles the browser kept,
// until the next reload. With a devDir, files are read from it on every request
// and never stored, so edits show on refresh. Redirects and 404s are never
// stored either. Every response, a 304 included, carries the CSP (with connect,
// the exact direct-transfer origins; see Policy); directory listings are never
// served.
func Handler(devDir string, connect ...string) http.Handler {
	csp := Policy(connect...)
	files := Files()
	var tags map[string]string // nil for devDir: nothing is stored
	if devDir != "" {
		files = os.DirFS(devDir)
	} else {
		tags = etags(files)
	}
	fileServer := http.StripPrefix("/ui", http.FileServerFS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if r.URL.Path == "/ui" {
			http.Redirect(w, r, "/ui/", http.StatusMovedPermanently)
			return
		}
		// Only the page and its flat assets: no subdirectories, no listings,
		// no dotfiles. Anything else, or a name with no file, is the §2
		// error envelope (R01) like every other non-2xx.
		rest := strings.TrimPrefix(r.URL.Path, "/ui/")
		name := rest
		if name == "" {
			name = "index.html"
		}
		if strings.Contains(rest, "/") || strings.HasPrefix(rest, ".") {
			notFound(w)
			return
		}
		if st, err := fs.Stat(files, name); err != nil || st.IsDir() {
			notFound(w)
			return
		}
		if strings.HasSuffix(rest, ".js") {
			h.Set("Content-Type", "text/javascript; charset=utf-8")
		}
		// The file server answers If-None-Match itself, weak or strong, from
		// the ETag set here. The page keeps no-store under both its names.
		if tag := tags[name]; tag != "" && name != "index.html" {
			h.Set("ETag", tag)
			h.Set("Cache-Control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})
}
