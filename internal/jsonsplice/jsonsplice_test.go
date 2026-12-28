package jsonsplice

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

var (
	entry = []byte(`{"hooks":[{"type":"command","command":"exec x local hook"}]}`)
	ours  = func(e []byte) bool { return bytes.Contains(e, []byte("x local hook")) }
)

var roundTripSources = map[string]string{
	"empty":       "{}",
	"spaced":      "{ }\n",
	"compact":     `{"a":[1,2],"hooks":{"Stop":[{"k":1}]}}`,
	"empty array": `{"hooks":{"Stop":[ ]}}`,
	"crlf":        "{\r\n  \"a\": [1, 2],\r\n\r\n  \"hooks\": {\r\n    \"Stop\": []\r\n  }\r\n}\r\n",
	"tabs":        "{\n\t\"hooks\": {}\n}",
	"unicode":     `{"é":"\u00e9<&>","hooks":{}}`,
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func roundTrip(t *testing.T, name, src string) {
	t.Helper()
	out, created, err := AppendElement([]byte(src), []any{"hooks", "Stop"}, entry)
	must(t, err)
	if again, _, _ := AppendElement(out, []any{"hooks", "Stop"}, entry); bytes.Count(again, []byte("x local hook")) != 2 {
		t.Error(name, "append must not deduplicate")
	}
	back, err := RemoveElements(out, []any{"hooks", "Stop"}, ours)
	must(t, err)
	for _, path := range slices.Backward(created) {
		back, err = RemoveMember(back, Split(path))
		must(t, err)
	}
	if string(back) != src {
		t.Errorf("%s:\n%q\n%q", name, src, back)
	}
}

func TestRoundTrip(t *testing.T) {
	for name, src := range roundTripSources {
		roundTrip(t, name, src)
	}
}

func FuzzRoundTrip(f *testing.F) {
	for _, src := range roundTripSources {
		f.Add(src)
	}
	f.Add(`{"a":1,"a":2}`)
	f.Add(`{"hooks":"x"}`)
	f.Add("\ufeff{}")
	f.Fuzz(func(t *testing.T, src string) {
		if ours([]byte(src)) {
			t.Skip("already holds the entry that the round trip removes")
		}
		out, created, err := AppendElement([]byte(src), []any{"hooks", "Stop"}, entry)
		if err == nil {
			roundTrip(t, "fuzz", src)
			return
		}
		if out != nil || created != nil {
			t.Errorf("%q: output %q %q with error %v", src, out, created, err)
		}
		if editable(src) && !strings.Contains(err.Error(), "duplicate key") {
			t.Errorf("%q: refused: %v", src, err)
		}
	})
}

// editable reports whether src is JSON in which hooks.Stop is an array or can be made.
func editable(src string) bool {
	var root any
	if json.Unmarshal([]byte(src), &root) != nil {
		return false
	}
	top, ok := root.(map[string]any)
	if !ok {
		return false
	}
	hooks, found := top["hooks"]
	if !found {
		return true
	}
	events, ok := hooks.(map[string]any)
	if !ok {
		return false
	}
	stop, found := events["Stop"]
	_, ok = stop.([]any)
	return ok || !found
}

func TestInsideAGroup(t *testing.T) {
	src := []byte(`{"hooks":{"Stop":[{"k":1},{"hooks":[{"command":"theirs"}, {"command":"x local hook"}]}]}}`)
	out, err := RemoveElements(src, []any{"hooks", "Stop", 1, "hooks"}, ours)
	must(t, err)
	if want := `{"hooks":{"Stop":[{"k":1},{"hooks":[{"command":"theirs"}]}]}}`; string(out) != want {
		t.Errorf("remove:\n%s\n%s", want, out)
	}
	out, created, err := SetMember(src, []any{"hooks", "Stop", 1, "hooks", 1}, []byte(`{"command":"new"}`))
	must(t, err)
	if want := `{"hooks":{"Stop":[{"k":1},{"hooks":[{"command":"theirs"}, {"command":"new"}]}]}}`; string(out) != want || len(created) != 0 {
		t.Errorf("replace: created %q\n%s\n%s", created, want, out)
	}
	for name, path := range map[string][]any{
		"past the end":       {"hooks", "Stop", 2, "hooks"},
		"negative":           {"hooks", "Stop", -1, "hooks"},
		"names an object":    {"hooks", 0, "hooks"},
		"in a missing array": {"hooks", "Start", 0, "hooks"},
	} {
		refused(t, name, src, path, []byte(`{}`))
	}
	if out, _, err := SetMember(src, []any{"hooks", "Stop", 1, "hooks", 2}, []byte(`{}`)); err == nil || out != nil {
		t.Errorf("set past the end: %q, %v", out, err)
	}
	if out, err := RemoveMember(src, []any{"hooks", "Stop", 0}); err == nil || out != nil {
		t.Errorf("RemoveMember took an index: %q, %v", out, err)
	}
}

// refused checks that no function edits the member or array at path.
func refused(t *testing.T, name string, src []byte, path []any, value []byte) {
	t.Helper()
	member := append(slices.Clone(path), "m")
	set, setCreated, setErr := SetMember(src, member, value)
	added, addCreated, addErr := AppendElement(src, path, value)
	removed, removeErr := RemoveMember(src, member)
	cut, cutErr := RemoveElements(src, path, func([]byte) bool { return true })
	for _, got := range []struct {
		call    string
		out     []byte
		created []string
		err     error
	}{
		{"SetMember", set, setCreated, setErr},
		{"AppendElement", added, addCreated, addErr},
		{"RemoveMember", removed, nil, removeErr},
		{"RemoveElements", cut, nil, cutErr},
	} {
		if got.err == nil || got.out != nil || got.created != nil {
			t.Errorf("%s: %s gave %q, created %q, error %v", name, got.call, got.out, got.created, got.err)
		}
	}
}

func TestRefused(t *testing.T) {
	for name, src := range map[string]string{
		"duplicate key":         `{"a":1,"hooks":{"Stop":[]},"a":2}`,
		"nested duplicate key":  `{"hooks":{"Stop":[]},"b":[{"a":1,"a":1}]}`,
		"escaped duplicate key": `{"hooks":{"Stop":[]},"a":1,"\u0061":2}`,
		"line comment":          "{\n  // mine\n  \"hooks\":{\"Stop\":[]}\n}",
		"block comment":         `{"hooks":{"Stop":[/* mine */]}}`,
		"trailing comma":        `{"hooks":{"Stop":[]},}`,
		"trailing array comma":  `{"hooks":{"Stop":[1,]}}`,
		"byte order mark":       "\ufeff" + `{"hooks":{"Stop":[]}}`,
		"second value":          `{"hooks":{"Stop":[]}} {}`,
		"empty file":            "",
		"path through a string": `{"hooks":"Stop"}`,
		"path through null":     `{"hooks":null}`,
		"path through an array": `{"hooks":[]}`,
		"not an object":         `[]`,
	} {
		refused(t, name, []byte(src), []any{"hooks", "Stop"}, []byte(`1`))
	}
	src := []byte(`{"hooks":{"Stop":[]}}`)
	for name, value := range map[string]string{"nothing": "", "a comment": "1 // one", "two values": "1,2", "a duplicate key": `{"a":1,"a":2}`} {
		if out, _, err := SetMember(src, []any{"b"}, []byte(value)); err == nil || out != nil {
			t.Errorf("SetMember of %s: %q, %v", name, out, err)
		}
		if out, _, err := AppendElement(src, []any{"hooks", "Stop"}, []byte(value)); err == nil || out != nil {
			t.Errorf("AppendElement of %s: %q, %v", name, out, err)
		}
	}
	for name, path := range map[string][]any{"no path": nil, "a step of another type": {"hooks", 1.0}} {
		if out, _, err := SetMember(src, path, []byte(`1`)); err == nil || out != nil {
			t.Errorf("SetMember with %s: %q, %v", name, out, err)
		}
		if out, err := RemoveMember(src, path); err == nil || out != nil {
			t.Errorf("RemoveMember with %s: %q, %v", name, out, err)
		}
	}
}

func TestErrorNamesTheLine(t *testing.T) {
	for src, want := range map[string]string{
		"{\n  \"a\": 1,\n}":               "line 3: ",
		"{\n  \"a\": 1,\n\n  \"a\": 2\n}": `line 4: duplicate key "a"`,
		`{"hooks":{"Stop":"x"}}`:          "hooks.Stop is not an array",
	} {
		if _, _, err := AppendElement([]byte(src), []any{"hooks", "Stop"}, entry); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", src, err, want)
		}
	}
}

func TestNothingToDo(t *testing.T) {
	src := []byte("{\n  \"a\": {\"n\": 1, \"s\": \"\\u00e9\"},\n  \"hooks\": {\"Stop\": [ {\"k\":1} ]}\n}\n")
	same := func(name string, out []byte, created []string, err error) {
		t.Helper()
		must(t, err)
		if !bytes.Equal(out, src) || len(created) != 0 {
			t.Errorf("%s: created %q\n%q\n%q", name, created, src, out)
		}
	}
	out, created, err := SetMember(src, []any{"a"}, []byte(`{"s":"é","n":1}`))
	same("equal member", out, created, err)
	out, created, err = SetMember(src, []any{"hooks", "Stop", 0}, []byte(`{ "k": 1 }`))
	same("equal element", out, created, err)
	for _, path := range [][]any{{"b"}, {"b", "c"}, {"hooks", "Start"}, {"hooks", "Stop", 0, "z"}} {
		out, err = RemoveMember(src, path)
		same("missing member", out, nil, err)
	}
	for _, path := range [][]any{{"hooks", "Stop"}, {"hooks", "Start"}, {"b", "c"}} {
		out, err = RemoveElements(src, path, ours)
		same("no match", out, nil, err)
	}
}

func TestCreated(t *testing.T) {
	for _, tc := range []struct {
		src  string
		path []any
		want []string
	}{
		{`{}`, []any{"hooks", "Stop"}, []string{"hooks", "hooks.Stop"}},
		{`{"hooks":{}}`, []any{"hooks", "Stop"}, []string{"hooks.Stop"}},
		{`{"hooks":{"Stop":[]}}`, []any{"hooks", "Stop"}, nil},
		{`{"hooks":{"Stop":[{"k":1}]}}`, []any{"hooks", "Stop", 0, "hooks"}, []string{"hooks.Stop.0.hooks"}},
	} {
		out, created, err := AppendElement([]byte(tc.src), tc.path, entry)
		must(t, err)
		if !slices.Equal(created, tc.want) {
			t.Errorf("%s: created %q, want %q", tc.src, created, tc.want)
		}
		for _, name := range slices.Backward(created) {
			out, err = RemoveMember(out, Split(name))
			must(t, err)
		}
		if len(created) > 0 && string(out) != tc.src {
			t.Errorf("%s: removing what was created left %s", tc.src, out)
		}
	}
	out, created, err := SetMember([]byte(`{}`), []any{"mcpServers", "vecnet.local"}, []byte(`{}`))
	must(t, err)
	if want := `{"mcpServers":{"vecnet.local":{}}}`; string(out) != want || !slices.Equal(created, []string{"mcpServers"}) {
		t.Errorf("SetMember: created %q\n%s\n%s", created, want, out)
	}
	// Split could not give these paths back, so a caller could not undo them.
	for _, path := range [][]any{{"a.b", "c"}, {"0", "c"}, {"x.y", "b", "c"}} {
		if out, created, err := SetMember([]byte(`{"x.y":{}}`), path, []byte(`1`)); err == nil || out != nil || created != nil {
			t.Errorf("%q: %q, created %q, error %v", path, out, created, err)
		}
	}
}

func TestSplit(t *testing.T) {
	for name, want := range map[string][]any{
		"hooks":              {"hooks"},
		"hooks.Stop":         {"hooks", "Stop"},
		"hooks.Stop.1.hooks": {"hooks", "Stop", 1, "hooks"},
	} {
		if got := Split(name); !slices.Equal(got, want) {
			t.Errorf("Split(%q) = %#v", name, got)
		}
	}
}

func TestWhereAValueGoes(t *testing.T) {
	for src, want := range map[string]string{
		`{"l":[]}`:                               `{"l":[9]}`,
		"{\"l\": [\n  ]}":                        "{\"l\": [9\n  ]}",
		`{"l":[1]}`:                              `{"l":[1,9]}`,
		`{"l":[ 1 ]}`:                            `{"l":[ 1, 9 ]}`,
		"{\"l\": [\r\n\t1\r\n]}":                 "{\"l\": [\r\n\t1,\r\n\t9\r\n]}",
		`{"l":[1,2,  3 ]}`:                       `{"l":[1,2,  3,  9 ]}`,
		"{\"l\":[\n  1\n  , 2\n]}":               "{\"l\":[\n  1\n  , 2\n  , 9\n]}",
		"{\n  \"a\": \"],}\\\"\"\n}\n":           "{\n  \"a\": \"],}\\\"\",\n  \"l\":[9]\n}\n",
		"{\n    \"a\": 1,\n    \"b\": -2.5e3\n}": "{\n    \"a\": 1,\n    \"b\": -2.5e3,\n    \"l\":[9]\n}",
	} {
		before := strings.Clone(src)
		in := []byte(src)
		out, _, err := AppendElement(in, []any{"l"}, []byte(" 9\n"))
		must(t, err)
		if string(out) != want {
			t.Errorf("%q:\n%q\n%q", src, want, out)
		}
		if string(in) != before {
			t.Errorf("%q: the input was changed to %q", before, in)
		}
	}
}

func TestWhatARemovalTakes(t *testing.T) {
	src := []byte("[\n  1 , 2,\n\n  3,4\n]")
	for gone, want := range map[string]string{
		"1":    "[\n  2,\n\n  3,4\n]",
		"2":    "[\n  1,\n\n  3,4\n]",
		"4":    "[\n  1 , 2,\n\n  3\n]",
		"12":   "[\n  3,4\n]",
		"13":   "[\n  2,4\n]",
		"34":   "[\n  1 , 2\n]",
		"1234": "[\n  \n]",
	} {
		out, err := RemoveElements(src, nil, func(e []byte) bool { return strings.Contains(gone, string(e)) })
		must(t, err)
		if string(out) != want {
			t.Errorf("without %s:\n%q\n%q", gone, want, out)
		}
	}
	out, err := RemoveMember([]byte("{ \"\\u0061\" : [1], \"b\":{} }"), []any{"a"})
	must(t, err)
	if want := "{ \"b\":{} }"; string(out) != want {
		t.Errorf("first member:\n%q\n%q", want, out)
	}
}

// No correct edit reaches these refusals, so they are tested directly.
func TestVerify(t *testing.T) {
	src := []byte(`{"n":1,"hooks":{"Stop":[1]}}`)
	add := func(old any) any { return append(old.([]any), json.Number("2")) }
	for out, ok := range map[string]bool{
		`{"n":1,"hooks":{"Stop":[1,2]}}`:       true,
		`{"n":1,"hooks":{"Stop":[1]}}`:         false,
		`{"n":2,"hooks":{"Stop":[1,2]}}`:       false,
		`{"hooks":{"Stop":[1,2]}}`:             false,
		`{"n":1,"hooks":{"Stop":[1,2]},"x":0}`: false,
		`{"n":1,"hooks":{"Stop":[1,2]},"n":1}`: false,
		`{"n":1,"hooks":{"Stop":[1,2]}`:        false,
	} {
		if err := verify(src, []byte(out), []any{"hooks", "Stop"}, add); (err == nil) != ok {
			t.Errorf("%s: %v", out, err)
		}
	}
}

// As float64 the two numbers are equal, and the edit would look like nothing to do.
func TestLargeNumbersDiffer(t *testing.T) {
	src := []byte(`{"n":9007199254740993}`)
	out, _, err := SetMember(src, []any{"n"}, []byte(`9007199254740992`))
	must(t, err)
	if want := `{"n":9007199254740992}`; string(out) != want {
		t.Errorf("got %s, want %s", out, want)
	}
}
