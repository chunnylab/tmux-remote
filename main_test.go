package main

import (
	"testing"
)

func TestParseList(t *testing.T) {
	if got := parseList("  ", "claude"); len(got) != 1 || !got["claude"] {
		t.Fatalf("empty setting must mean the default, got %v", got)
	}
	if got := parseList(" claude, agy ,", "claude"); len(got) != 2 || !got["claude"] || !got["agy"] {
		t.Fatalf("got %v", got)
	}
}

func TestParseTOTPSecret(t *testing.T) {
	// Base32 of "12345678901234567890".
	const key = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	for _, form := range []string{key, key + "=", "gezd gnbv gy3t qojq gezd gnbv gy3t qojq"} {
		if got, err := parseTOTPSecret(form); err != nil || string(got) != "12345678901234567890" {
			t.Fatalf("%q: got %d bytes, err %v", form, len(got), err)
		}
	}
	// Padding is optional and the length need not be a multiple of 8.
	if got, err := parseTOTPSecret(key[:26]); err != nil || len(got) != 16 {
		t.Fatalf("unpadded key: got %d bytes, err %v", len(got), err)
	}
	for _, bad := range []string{"not base32!!", "GEZDGNBV"} {
		if _, err := parseTOTPSecret(bad); err == nil {
			t.Fatalf("%q: want error", bad)
		}
	}
}
