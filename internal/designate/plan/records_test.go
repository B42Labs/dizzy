package plan

import (
	"net/netip"
	"strings"
	"testing"
)

// TestParseRecord asserts ParseRecord reads every type, in every spelling the
// Designate API may answer with, and refuses a value that does not fit its type.
func TestParseRecord(t *testing.T) {
	longest := strings.Repeat("x", 255)
	for _, tc := range []struct {
		typ, value string
		want       Record
	}{
		{"A", "192.0.2.1", Record{Addr: netip.MustParseAddr("192.0.2.1")}},
		{"AAAA", "2001:db8::1", Record{Addr: netip.MustParseAddr("2001:db8::1")}},
		{"AAAA", "2001:0DB8:0:0:0:0:0:1", Record{Addr: netip.MustParseAddr("2001:db8::1")}},
		{"CNAME", "Host-0001.Example.com.", Record{Host: "host-0001.example.com."}},
		{"TXT", `"dizzy-0123456789ab"`, Record{Text: "dizzy-0123456789ab"}},
		{"TXT", `"two words"`, Record{Text: "two words"}},
		{"TXT", `""`, Record{}},
		{"TXT", `"` + longest + `"`, Record{Text: longest}},
		{"MX", "10 mail-0001.example.com.", Record{Priority: 10, Host: "mail-0001.example.com."}},
		{"MX", "0  Mail.example.com.", Record{Host: "mail.example.com."}},
		{"SRV", "10 5 5060 sip-0001.example.com.", Record{Priority: 10, Weight: 5, Port: 5060, Host: "sip-0001.example.com."}},
		{"SRV", "65535 65535 65535 a.", Record{Priority: 65535, Weight: 65535, Port: 65535, Host: "a."}},
	} {
		got, err := ParseRecord(tc.typ, tc.value)
		if err != nil || got != tc.want {
			t.Errorf("ParseRecord(%q, %q) = %+v, %v, want %+v", tc.typ, tc.value, got, err, tc.want)
		}
	}

	for _, tc := range []struct{ typ, value string }{
		{"A", "2001:db8::1"},
		{"A", "::ffff:192.0.2.1"},
		{"A", "192.0.2"},
		{"A", "192.0.2.256"},
		{"A", " 192.0.2.1"},
		{"AAAA", "192.0.2.1"},
		{"AAAA", "::ffff:192.0.2.1"},
		{"AAAA", "fe80::1%eth0"},
		{"CNAME", "host-0001.example.com"},
		{"CNAME", "host-0001.example.com. x."},
		{"CNAME", "."},
		{"TXT", "dizzy-0123456789ab"},
		{"TXT", `"`},
		{"TXT", `"one" "two"`},
		{"TXT", `"a\"b"`},
		{"TXT", `"a\b"`},
		{"TXT", "\"tab\there\""},
		{"TXT", `"ä"`},
		{"TXT", `"` + longest + `x"`},
		{"MX", "mail-0001.example.com."},
		{"MX", "10 20 mail-0001.example.com."},
		{"MX", "x mail-0001.example.com."},
		{"MX", "-1 mail-0001.example.com."},
		{"MX", "65536 mail-0001.example.com."},
		{"MX", "10 mail-0001.example.com"},
		{"SRV", "10 5 sip-0001.example.com."},
		{"SRV", "10 5 5060 1 sip-0001.example.com."},
		{"SRV", "10 5 70000 sip-0001.example.com."},
		{"PTR", "host-0001.example.com."},
		{"a", "192.0.2.1"},
	} {
		if got, err := ParseRecord(tc.typ, tc.value); err == nil || got != (Record{}) {
			t.Errorf("ParseRecord(%q, %q) = %+v, %v, want an error and no record", tc.typ, tc.value, got, err)
		}
	}
	for _, typ := range Types {
		if _, err := ParseRecord(typ, ""); err == nil {
			t.Errorf("ParseRecord(%q, \"\") = nil error, want one", typ)
		}
	}
}

// TestCheckDNSName asserts the limits on labels, characters, and length.
func TestCheckDNSName(t *testing.T) {
	label := strings.Repeat("a", 63)
	longest := strings.Repeat(label+".", 3) + strings.Repeat("b", 61) + "."
	if len(longest) != 254 {
		t.Fatalf("test name has %d characters, want 254", len(longest))
	}
	for _, name := range []string{"dizzy.test.", "a.", "0.", "_sip._tcp.rs-0001.example.com.", "a--b.", label + ".", longest} {
		if err := CheckDNSName(name); err != nil {
			t.Errorf("CheckDNSName(%q) = %v, want nil", name, err)
		}
	}
	for name, wantErr := range map[string]string{
		"":                        "no trailing dot",
		"dizzy.test":              "no trailing dot",
		".":                       "empty label",
		".dizzy.test.":            "empty label",
		"dizzy..test.":            "empty label",
		"dizzy.test..":            "empty label",
		label + "a.":              "has 64 characters, more than 63",
		"-a.test.":                "starts or ends with a hyphen",
		"a-.test.":                "starts or ends with a hyphen",
		"Dizzy.test.":             "may hold only",
		"di zzy.test.":            "may hold only",
		"*.test.":                 "may hold only",
		"dízzy.test.":             "may hold only",
		"b" + longest:             "has 255 characters, more than 254",
		longest[:253] + "b" + ".": "has 255 characters, more than 254",
	} {
		if err := CheckDNSName(name); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("CheckDNSName(%q) = %v, want an error with %q", name, err, wantErr)
		}
	}
}
