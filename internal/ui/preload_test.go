package ui

import (
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	// Only comments that start a line: a string such as 'image/*' opens none.
	jsComment = regexp.MustCompile(`(?m)^\s*(?:/\*(?s:.*?)\*/|//.*$)`)
	// import x from './a.js', import './a.js' and export … from './a.js',
	// also over several lines. import('./a.js') does not match.
	staticImport = regexp.MustCompile(`(?m)(?:^|;)\s*(?:import|export)\b(?:[^'"();]*?\bfrom)?\s*['"]([^'"]+)['"]`)
	onDemand     = regexp.MustCompile(`\bimport\s*\(\s*['"]([^'"]+)['"]`)
	moduleName   = regexp.MustCompile(`['"](\./[^'"/]+\.js)['"]`)
	entryModule  = regexp.MustCompile(`<script type="module" src="([^"]+)">`)
	preloadLink  = regexp.MustCompile(`<link rel="modulepreload" href="([^"]+)">`)
)

// importsOf returns the modules src imports statically, as written. bad names
// a module that src mentions in a way neither pattern reads.
func importsOf(src string) (static []string, bad string) {
	src = jsComment.ReplaceAllString(src, "")
	known := map[string]bool{}
	for _, m := range staticImport.FindAllStringSubmatch(src, -1) {
		static = append(static, m[1])
		known[m[1]] = true
	}
	for _, m := range onDemand.FindAllStringSubmatch(src, -1) {
		known[m[1]] = true
	}
	for _, m := range moduleName.FindAllStringSubmatch(src, -1) {
		if !known[m[1]] {
			return static, m[1]
		}
	}
	return static, ""
}

func TestImportsOf(t *testing.T) {
	for _, tc := range []struct{ src, want, bad string }{
		{"import { h } from './a.js';\nimport * as b from \"./b.js\";", "./a.js ./b.js", ""},
		{"import {\n  one,\n  two,\n} from './a.js';", "./a.js", ""},
		{"import './a.js';import{b}from'./b.js'", "./a.js ./b.js", ""},
		{"export { x } from './a.js';\nexport * from './b.js';\nexport const c = 'd';", "./a.js ./b.js", ""},
		{"// import { h } from './a.js';\n/*\nimport './b.js';\n*/", "", ""},
		{"const m = await import('./a.js');\nimport ('./b.js');", "", ""},
		{"import('./a.js');\nimport b from './b.js';", "./b.js", ""},
		{"const t = 'image/*';\nimport './a.js';\nconst u = 'text/*/';", "./a.js", ""},
		{"import {\n  one, // it's\n} from './a.js';", "", "./a.js"},
		{"new Worker('./a.js');", "", "./a.js"},
	} {
		got, bad := importsOf(tc.src)
		if strings.Join(got, " ") != tc.want || bad != tc.bad {
			t.Errorf("importsOf(%q) = %q, %q, want %q, %q", tc.src, got, bad, tc.want, tc.bad)
		}
	}
}

// index.html names every module the entry module needs before it can run, so
// a browser asks for all of them at once instead of finding them one import
// level at a time. A module loaded with import() stays out of the list, or
// every load would pay for it.
func TestPageNamesEveryStaticImport(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := fs.ReadFile(Files(), name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	page := read("index.html")
	entry := entryModule.FindStringSubmatch(page)
	if entry == nil {
		t.Fatal("index.html has no entry module")
	}
	want := []string{}
	seen := map[string]bool{entry[1]: true}
	for queue := []string{entry[1]}; len(queue) > 0; queue = queue[1:] {
		imports, bad := importsOf(read(queue[0]))
		if bad != "" {
			t.Errorf("%s names %s in a form this test does not know: teach importsOf whether it is a static import", queue[0], bad)
		}
		for _, spec := range imports {
			name, ok := strings.CutPrefix(spec, "./")
			if !ok || strings.Contains(name, "/") {
				t.Fatalf("%s imports %q, want a file beside it as ./name.js", queue[0], spec)
			}
			if !seen[name] {
				seen[name] = true
				want = append(want, name)
				queue = append(queue, name)
			}
		}
	}
	slices.Sort(want)
	got := []string{}
	for _, m := range preloadLink.FindAllStringSubmatch(page, -1) {
		got = append(got, m[1])
	}
	if len(want) == 0 || strings.Count(page, "modulepreload") != len(got) {
		t.Fatalf("%d static imports, %d modulepreload links read of %d", len(want), len(got), strings.Count(page, "modulepreload"))
	}
	if !slices.Equal(got, want) {
		var b strings.Builder
		for _, name := range want {
			b.WriteString(`<link rel="modulepreload" href="` + name + "\">\n")
		}
		t.Fatalf("the modulepreload links in index.html do not match the static imports of %s.\nReplace them with:\n%s", entry[1], b.String())
	}
}
