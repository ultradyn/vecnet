package envelope_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/XertroV/vecnet/internal/envelope"
)

// sendBody is a valid SendRequest with extra members spliced in.
func sendBody(extra string) string {
	return `{"idempotency_key":"k","priority":"wake","content":{"text":"hi"},` +
		`"thread_id":"thr_01JD3Q5H0X2Z4B6D8F0H2K4M6P",` + extra + `}`
}

func compileSchema(t *testing.T, src string) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	const uri = "urn:vecnet:test:limits"
	if err := c.AddResource(uri, doc); err != nil {
		t.Fatal(err)
	}
	sch, err := c.Compile(uri)
	if err != nil {
		t.Fatal(err)
	}
	return sch
}

func validateText(t *testing.T, sch *jsonschema.Schema, src string) error {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	return envelope.ValidateValue(sch, v)
}

// wantPath fails unless err is a SchemaError at path, and returns its message.
func wantPath(t *testing.T, err error, path string) string {
	t.Helper()
	var se *envelope.SchemaError
	if !errors.As(err, &se) {
		t.Fatalf("got %v, want a SchemaError at %q", err, path)
	}
	if se.Path != path {
		t.Fatalf("path %q (%s), want %q", se.Path, se.Message, path)
	}
	return se.Message
}

// allocated is how many bytes fn allocates in total. The schema library's
// cost shows there without a wall-clock limit that a busy machine would miss.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestValidateNumberLimits(t *testing.T) {
	for _, num := range []string{
		"0", "-1", "1.5", "9007199254740993", "1e308", "-1.7e308", "1e-400", "1E+0000300",
		"0." + strings.Repeat("0", 397) + "1",
	} {
		if err := envelope.Validate("sendRequest", []byte(sendBody(`"metadata":{"n":`+num+`}`))); err != nil {
			t.Errorf("%.40s refused: %v", num, err)
		}
	}
	for _, num := range []string{
		"1e309", "-1e309", "1.8e308", "1e400", "1e401", "1e-401", "0e401", "1e999999", "1e-999999",
		"1e9999999", "1e99999999999999999999", strings.Repeat("9", 310),
		"0." + strings.Repeat("0", 398) + "1",
	} {
		for _, tc := range []struct{ extra, path string }{
			{`"metadata":{"private-key":` + num + `}`, "/metadata/<unknown>"},
			{`"metadata":{"private-key":[{"x":[` + num + `]}]}`, "/metadata/<unknown>"},
			{`"attachments":[{"size":` + num + `}]`, "/attachments/0/size"},
			{`"max_depth":` + num, "/max_depth"},
		} {
			msg := wantPath(t, envelope.Validate("sendRequest", []byte(sendBody(tc.extra))), tc.path)
			if strings.Contains(msg, num) || strings.Contains(msg, "private-key") {
				t.Errorf("message echoes the caller's value: %.80s", msg)
			}
		}
	}
}

func TestValidateArrayLimits(t *testing.T) {
	for _, tc := range []struct{ def, body, path string }{
		{"sendRequest", sendBody(`"recipients":[` + strings.Repeat("0,", 32) + `0]`), "/recipients"},
		{"sendRequest", sendBody(`"attachments":[` + strings.Repeat("{},", 16) + `{}]`), "/attachments"},
		{"sendRequest", sendBody(`"approval_request":{"options":[` + strings.Repeat("0,", 8) + `0]}`), "/approval_request/options"},
		{"presence", `{"capabilities":[` + strings.Repeat("0,", 64) + `0]}`, "/capabilities"},
	} {
		msg := wantPath(t, envelope.Validate(tc.def, []byte(tc.body)), tc.path)
		if !strings.Contains(msg, "maxItems") {
			t.Errorf("%s: message %q does not name maxItems", tc.path, msg)
		}
	}
}

func TestValidateNestingLimit(t *testing.T) {
	nested := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	for _, tc := range []struct {
		def, body, path string
		levels          int // of the document around the nested arrays
	}{
		{"sendRequest", sendBody(`"metadata":{"private-key":%s}`), "/metadata/<unknown>", 2},
		{"sendRequest", sendBody(`"job_request":{"version":1,"job_key":"k","operation":"o","instructions":"i","input":{"x":%s}}`), "/job_request/input/<unknown>", 3},
		{"sendRequest", sendBody(`"kind":"job_status","job_status":{"job_id":"job_01JD3Q5H0X2Z4B6D8F0H2K4M6P","sequence":1,"state":"running","output":{"x":%s}}`), "/job_status/output/<unknown>", 3},
		{"presence", `{"peer_id":"peer_01JD3Q5H0X2Z4B6D8F0H2K4M6P","state":"idle","at":"2026-01-01T00:00:00.000Z","quota":{"x":%s}}`, "/quota/<unknown>", 2},
	} {
		most := envelope.MaxNesting - tc.levels
		if err := envelope.Validate(tc.def, []byte(fmt.Sprintf(tc.body, nested(most)))); err != nil {
			t.Errorf("%s: %d levels refused: %v", tc.path, envelope.MaxNesting, err)
		}
		for _, n := range []int{most + 1, 1100, 9000, 40_000} {
			err := envelope.Validate(tc.def, []byte(fmt.Sprintf(tc.body, nested(n))))
			if n == 40_000 { // the decoder stops at 10,000 levels, before any path is known
				wantPath(t, err, "")
				continue
			}
			wantPath(t, err, tc.path)
		}
	}
}

func TestValidateRefusalIsCheap(t *testing.T) {
	big := func(n int) string {
		return strings.TrimSuffix(strings.Repeat(`{"size":1e999999},`, n), ",")
	}
	for name, body := range map[string]string{
		"exponents":          sendBody(`"attachments":[` + big(16) + `]`),
		"exponents too many": sendBody(`"attachments":[` + big(400) + `]`),
		"negative exponents": sendBody(`"attachments":[` + strings.ReplaceAll(big(16), "1e", "1e-") + `]`),
		"attachments":        sendBody(`"attachments":[` + strings.Repeat("{},", 80_000) + `{}]`),
		"recipients":         sendBody(`"recipients":[` + strings.Repeat("0,", 100_000) + `0]`),
		"options":            sendBody(`"approval_request":{"options":[` + strings.Repeat("0,", 80_000) + `0]}`),
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			n := allocated(func() { err = envelope.Validate("sendRequest", []byte(body)) })
			if err == nil {
				t.Fatal("accepted")
			}
			// Decoding 80,000 empty objects takes about 10 MB on its own.
			if n > 32<<20 {
				t.Errorf("refusing a %d-byte body allocated %d MB", len(body), n>>20)
			}
		})
	}
}

// The library hashes the items of a uniqueItems array longer than 20 and
// panics there on an exponent math/big refuses.
func TestValidateUniqueItemsHugeExponent(t *testing.T) {
	sch := compileSchema(t, `{"type":"object","properties":{"types":{"type":"array","uniqueItems":true}}}`)
	for _, n := range []int{20, 21} {
		items := strings.TrimSuffix(strings.Repeat("1e9999999,", n), ",")
		wantPath(t, validateText(t, sch, `{"types":[`+items+`]}`), "/types/0")
	}
}

func TestArrayLimitFollowsOnlyUnconditionalSchemas(t *testing.T) {
	sch := compileSchema(t, `{
		"$defs":{"short":{"type":"array","maxItems":1},"viaAll":{"allOf":[{"$ref":"#/$defs/short"}]}},
		"type":"object",
		"properties":{
			"ref":{"$ref":"#/$defs/short"},
			"all":{"$ref":"#/$defs/viaAll"},
			"any":{"anyOf":[{"maxItems":1},{"maxItems":3}]},
			"one":{"oneOf":[{"maxItems":1},{"minItems":2,"maxItems":3}]},
			"cond":{"if":{"minItems":9},"then":{"maxItems":1},"else":{"maxItems":3}},
			"rows":{"type":"array","items":{"$ref":"#/$defs/short"}},
			"tuple":{"type":"array","prefixItems":[{"maxItems":3}],"items":{"maxItems":1}}
		}
	}`)
	if err := validateText(t, sch, `{"ref":[1],"all":[1],"any":[1,2],"one":[1,2],"cond":[1,2],"rows":[[1],[1]],"tuple":[[1,2,3],[1]]}`); err != nil {
		t.Fatalf("arrays within their limits refused: %v", err)
	}
	for body, path := range map[string]string{
		`{"ref":[1e999,2]}`:         "/ref",
		`{"all":[1e999,2]}`:         "/all",
		`{"rows":[[1],[1e999,2]]}`:  "/rows/1",
		`{"tuple":[[1],[1e999,2]]}`: "/tuple/1",
		`{"any":[1e999,2]}`:         "/any/0",
	} {
		wantPath(t, validateText(t, sch, body), path)
	}
}

func TestLimitViolationIsDeterministic(t *testing.T) {
	var b strings.Builder
	for i := 19; i >= 0; i-- {
		fmt.Fprintf(&b, `"p%02d":1e999,`, i)
	}
	props := strings.ReplaceAll(strings.TrimSuffix(b.String(), ","), "1e999", "{}")
	sch := compileSchema(t, `{"type":"object","properties":{`+props+`}}`)
	for range 50 {
		wantPath(t, validateText(t, sch, `{`+strings.TrimSuffix(b.String(), ",")+`}`), "/p00")
	}
}
