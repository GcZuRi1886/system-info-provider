package main

import "testing"

func TestParseCommandKeepsArgumentWhitespace(t *testing.T) {
	cases := []struct {
		line, target, action, arg string
	}{
		{"CMD WIFI connect Smartnet-25 \n", "WIFI", "connect", "Smartnet-25 "},
		{"CMD WIFI connect  leading\r\n", "WIFI", "connect", " leading"},
		{"CMD WIFI connect My Network\n", "WIFI", "connect", "My Network"},
		{"cmd wifi SCAN\n", "WIFI", "scan", ""},
	}
	for _, c := range cases {
		target, action, arg, ok := parseCommand(c.line)
		if !ok || target != c.target || action != c.action || arg != c.arg {
			t.Errorf("parseCommand(%q) = %q %q %q %v, want %q %q %q", c.line, target, action, arg, ok, c.target, c.action, c.arg)
		}
	}
	if _, _, _, ok := parseCommand("CMD WIFI\n"); ok {
		t.Error("parseCommand accepted a line without action")
	}
}
