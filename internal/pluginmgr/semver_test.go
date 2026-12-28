package pluginmgr

import "testing"

func TestParseSemverAndCompare(t *testing.T) {
	valid := []string{"1.0.0", "0.0.1", "1.2.3-alpha.1+build.5", "2.0.0-rc.1"}
	for _, s := range valid {
		if _, err := ParseSemver(s); err != nil {
			t.Errorf("ParseSemver(%q) = %v, want nil", s, err)
		}
	}
	invalid := []string{"", "1", "1.2", "01.2.3", "1.02.3", "1.2.03", "v1.2.3", "1.2.3-", "1.2.3+", "1.2.3-01", "1.2.3-a..b", " 1.2.3", "1.2.3 "}
	for _, s := range invalid {
		if _, err := ParseSemver(s); err == nil {
			t.Errorf("ParseSemver(%q) succeeded, want error", s)
		}
	}
	ordered := []string{"0.9.0", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.1.0", "2.0.0"}
	for i := 0; i+1 < len(ordered); i++ {
		a, _ := ParseSemver(ordered[i])
		b, _ := ParseSemver(ordered[i+1])
		if CompareSemver(a, b) >= 0 {
			t.Errorf("CompareSemver(%q, %q) >= 0", ordered[i], ordered[i+1])
		}
	}
	a, _ := ParseSemver("1.0.0+one")
	b, _ := ParseSemver("1.0.0+two")
	if CompareSemver(a, b) != 0 {
		t.Error("build metadata must not affect precedence")
	}
}

func TestVersionRangeMatching(t *testing.T) {
	cases := []struct {
		expr    string
		version string
		want    bool
	}{
		{"1", "1.0.0", true},
		{"1", "1.9.9", true},
		{"1", "2.0.0", false},
		{"1", "0.9.0", false},
		{"1.2", "1.2.0", true},
		{"1.2", "1.2.9", true},
		{"1.2", "1.3.0", false},
		{"1.2.3", "1.2.3", true},
		{"1.2.3", "1.2.4", false},
		{">=1 <2", "1.0.0", true},
		{">=1 <2", "1.99.0", true},
		{">=1 <2", "2.0.0", false},
		{">=1 <2", "0.9.9", false},
		{">=1.0.0 <2.0.0", "1.5.0", true},
		{">1", "2.0.0", true},
		{">1", "1.9.0", false},
		{">1.2", "1.3.0", true},
		{">1.2", "1.2.9", false},
		{"<=1", "1.9.9", true},
		{"<=1", "2.0.0", false},
		{"<1.2", "1.1.9", true},
		{"<1.2", "1.2.0", false},
		{"~1.2.3", "1.2.9", true},
		{"~1.2.3", "1.3.0", false},
		{"~1.2", "1.2.9", true},
		{"^1.2.3", "1.9.0", true},
		{"^1.2.3", "2.0.0", false},
		{"^0.2.3", "0.2.9", true},
		{"^0.2.3", "0.3.0", false},
		{"^0.0.3", "0.0.3", true},
		{"^0.0.3", "0.0.4", false},
		{"^0.0", "0.0.9", true},
		{"^0.0", "0.1.0", false},
		{"1.*", "1.9.0", true},
		{"1.x", "2.0.0", false},
		{"*", "9.9.9", true},
		{">=1 <2 || >=3 <4", "3.1.0", true},
		{">=1 <2 || >=3 <4", "2.5.0", false},
		{">=1, <2", "1.0.0", true},
		{">= 1 < 2", "1.0.0", true},
	}
	for _, tc := range cases {
		got, err := RangeContains(tc.expr, tc.version)
		if err != nil {
			t.Errorf("RangeContains(%q,%q) error: %v", tc.expr, tc.version, err)
			continue
		}
		if got != tc.want {
			t.Errorf("RangeContains(%q,%q) = %v, want %v", tc.expr, tc.version, got, tc.want)
		}
	}
	for _, expr := range []string{"", ">=", ">>1", "1.2.3.4", "1 ||", ">=1 ||", "not-a-range"} {
		if _, err := ParseVersionRange(expr); err == nil {
			t.Errorf("ParseVersionRange(%q) succeeded, want error", expr)
		}
	}
}

func TestServerAPICompatible(t *testing.T) {
	for _, expr := range []string{"1", ">=1 <2", "^1", "~1", "1.0.0", ">=1.0.0"} {
		ok, err := ServerAPICompatible(expr)
		if err != nil || !ok {
			t.Errorf("ServerAPICompatible(%q) = %v, %v; want true,nil", expr, ok, err)
		}
	}
	for _, expr := range []string{"2", ">=2 <3", "^2", ">1.0.0", "<1"} {
		ok, err := ServerAPICompatible(expr)
		if err != nil || ok {
			t.Errorf("ServerAPICompatible(%q) = %v, %v; want false,nil", expr, ok, err)
		}
	}
}
