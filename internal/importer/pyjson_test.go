package importer

import "testing"

// Expected outputs are Python 3's json.dumps(value, indent=2) of the same
// values (ensure_ascii, Python float spelling kept from the input).
func TestPyIndentMatchesPython(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"a":1,"b":[1,2.0,{}],"c":{},"d":[],"e":null,"f":true}`,
			"{\n  \"a\": 1,\n  \"b\": [\n    1,\n    2.0,\n    {}\n  ],\n  \"c\": {},\n  \"d\": [],\n  \"e\": null,\n  \"f\": true\n}"},
		{`"héllo \"q\" \\ \n\t\u0001\u007f<>&"`, `"h\u00e9llo \"q\" \\ \n\t\u0001\u007f<>&"`},
		{`["😀","ü"]`, "[\n  \"\\ud83d\\ude00\",\n  \"\\u00fc\"\n]"},
		{`{"z":{"y":[{"x":1e-05}]}}`, "{\n  \"z\": {\n    \"y\": [\n      {\n        \"x\": 1e-05\n      }\n    ]\n  }\n}"},
		{"{\"k\":\"\\u003cb\\u003e\",\"b\":\"\\u0008\\u000c\\r\"}", "{\n  \"k\": \"<b>\",\n  \"b\": \"\\b\\f\\r\"\n}"},
	} {
		got, err := PyIndent([]byte(tc.in))
		if err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if string(got) != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
	if _, err := PyIndent([]byte(`{} {}`)); err == nil {
		t.Error("trailing data must be an error")
	}
}
