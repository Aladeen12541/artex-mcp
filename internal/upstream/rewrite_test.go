package upstream

import (
	"bytes"
	"encoding/json"
	"testing"
)

// rewriteModel changes the model value only: every other byte (order,
// whitespace, number spelling, escapes, unknown members, invalid UTF-8 in
// strings) is kept.
func TestRewriteModelPreservesBytes(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{
			name: "large numbers unicode unknown fields whitespace",
			in: "{\n  \"stream\" : true,\n\t\"model\"  :\t\"agent:claude-code\" ,\n  \"max_tokens\": 123456789012345678901234567890,\n" +
				"  \"temperature\": 1.0E+2, \"seed\": -0.0, \"tiny\": 1e-400,\n" +
				"  \"messages\": [{\"role\":\"user\",\"content\":\"<b>&amp;</b> caf\\u00e9 \u00e9t\u00e9 \u6f22\u5b57 \U0001F600 \u2028 \\\"q\\\" \\/\"}],\n" +
				"  \"artex_extra\": {\"model\": \"nested-stays\", \"k\": [1, 2.50, 3e3]},\n  \"zeta\": null\n}\n",
			want: "{\n  \"stream\" : true,\n\t\"model\"  :\t\"synthetic\" ,\n  \"max_tokens\": 123456789012345678901234567890,\n" +
				"  \"temperature\": 1.0E+2, \"seed\": -0.0, \"tiny\": 1e-400,\n" +
				"  \"messages\": [{\"role\":\"user\",\"content\":\"<b>&amp;</b> caf\\u00e9 \u00e9t\u00e9 \u6f22\u5b57 \U0001F600 \u2028 \\\"q\\\" \\/\"}],\n" +
				"  \"artex_extra\": {\"model\": \"nested-stays\", \"k\": [1, 2.50, 3e3]},\n  \"zeta\": null\n}\n",
		},
		{"model last", `{"a":1,"model":"agent"}`, `{"a":1,"model":"synthetic"}`},
		{"non-string model", `{"model":{"x":[1,2]},"b":"c"}`, `{"model":"synthetic","b":"c"}`},
		{"escaped key", `{"mod\u0065l":"agent","b":2}`, `{"mod\u0065l":"synthetic","b":2}`},
		{"duplicate keys", `{"model":"agent:a","x":0,"model":"agent:b"}`, `{"model":"synthetic","x":0,"model":"synthetic"}`},
		{"missing model", `{"messages":[] }`, `{"model":"synthetic","messages":[] }`},
		{"empty object", `{}`, `{"model":"synthetic"}`},
		{"empty object with space", " { \n} ", ` {"model":"synthetic" ` + "\n} "},
		{"invalid utf-8 in another member", "{\"model\":\"agent\",\"c\":\"\xff\xfe ok\"}", "{\"model\":\"synthetic\",\"c\":\"\xff\xfe ok\"}"},
	}
	for _, tc := range cases {
		got := rewriteModel([]byte(tc.in), "synthetic")
		if string(got) != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// Anything but one JSON object passes through unchanged.
func TestRewriteModelLeavesNonObjectsAlone(t *testing.T) {
	for _, in := range []string{
		``, `[]`, `"model"`, `null`, `{"model":"a"`, `{"model":"a"} x`, `{"model":"a"}{"model":"b"}`,
		`{"model" "a"}`, `{"model":"a",}`, `{model:"a"}`, `{"a":01}`,
	} {
		if got := rewriteModel([]byte(in), "synthetic"); !bytes.Equal(got, []byte(in)) {
			t.Errorf("rewriteModel(%q) = %q, want it unchanged", in, got)
		}
	}
}

// The configured model is JSON-encoded, so any name stays a valid string.
func TestRewriteModelEncodesModelName(t *testing.T) {
	got := rewriteModel([]byte(`{"model":"agent"}`), `deep"seek/v3 <x>`)
	var m struct{ Model string }
	if err := json.Unmarshal(got, &m); err != nil || m.Model != `deep"seek/v3 <x>` {
		t.Fatalf("rewritten body %q: %v, model %q", got, err, m.Model)
	}
}
