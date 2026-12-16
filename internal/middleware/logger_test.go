package middleware

import "testing"

func TestRedactURI(t *testing.T) {
	got := redactURI("/mcp?key=abc123&page=1")
	if got != "/mcp?key=***&page=1" {
		t.Fatal(got)
	}
	got = redactURI("/mcp?access_key=abc")
	if got != "/mcp?access_key=***" {
		t.Fatal(got)
	}
}
