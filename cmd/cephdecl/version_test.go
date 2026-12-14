package main

import (
	"strings"
	"testing"
)

func TestFormatVersion(t *testing.T) {
	out := formatVersion("1.2.3", "abc1234", "2026-01-02T03:04:05Z", "go1.26.10", "linux", "amd64", "19.2.0")

	for _, want := range []string{
		"cephdecl 1.2.3",
		"abc1234",
		"2026-01-02T03:04:05Z",
		"go1.26.10",
		"linux/amd64",
		"19.2.0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("version output missing %q:\n%s", want, out)
		}
	}
	if !strings.HasPrefix(out, "cephdecl 1.2.3\n") {
		t.Fatalf("expected first line to be the cephdecl version, got:\n%s", out)
	}
}

func TestNormalizeRPMVersion(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"v0.2.0-rc1", "0.2.0~rc1"},
		{"0.2.0-rc1", "0.2.0~rc1"},
		{"v0.1.0", "0.1.0"},
		{"0.1.0", "0.1.0"},
		{"1.0.0", "1.0.0"},
		{" v1.2.3 ", "1.2.3"},
		// git-describe style: extra hyphens become dots (RPM Version forbids '-').
		{"v1.2.3-rc1-5-gabcdef", "1.2.3~rc1.5.gabcdef"},
		{"v2.0.0-beta.1", "2.0.0~beta.1"},
	}
	for _, tc := range cases {
		if got := normalizeRPMVersion(tc.in); got != tc.want {
			t.Errorf("normalizeRPMVersion(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
