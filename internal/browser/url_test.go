package browser

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateURLAcceptsHTTPAndHTTPS(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://example.com", "http://example.com"},
		{"https://example.com/path?q=1#frag", "https://example.com/path?q=1#frag"},
		{"HTTPS://Example.COM/A", "https://Example.COM/A"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080/"},
		{"http://[::1]:8080/x", "http://[::1]:8080/x"},
		{"https://user:pass@example.com/", "https://user:pass@example.com/"},
	}
	for _, tc := range cases {
		got, err := ValidateURL(tc.in)
		if err != nil {
			t.Errorf("ValidateURL(%q) error = %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ValidateURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidateURLRejectsNonHTTPSchemes(t *testing.T) {
	cases := []string{
		"",
		"ftp://example.com/file",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<h1>x</h1>",
		"chrome://settings",
		"chrome-extension://abc/page.html",
		"about:blank",
		"blob:https://example.com/abc",
		"view-source:https://example.com",
		"example.com",
		"//example.com/path",
		"http://",
		"https:///path",
		"http://exa mple.com/",
		"http://example.com/\n",
		"http://example.com/\x00",
		"http://[::1",
	}
	for _, in := range cases {
		got, err := ValidateURL(in)
		if err == nil {
			t.Errorf("ValidateURL(%q) = %q, want error", in, got)
			continue
		}
		var be *Error
		if !errors.As(err, &be) || be.Code != CodeInvalidURL {
			t.Errorf("ValidateURL(%q) error = %v, want code %s", in, err, CodeInvalidURL)
		}
		if strings.Contains(err.Error(), in) && in != "" {
			t.Errorf("ValidateURL(%q) leaked the rejected URL in its message: %q", in, err.Error())
		}
	}
}
