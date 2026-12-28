package browser

import (
	"net/url"
	"strings"
)

// ValidateURL accepts only absolute http/https URLs with a host. User URLs
// never allow file:, javascript:, data:, chrome:, blob:, about:, or any other
// scheme. about:blank is only used internally when a new session starts.
func ValidateURL(raw string) (string, error) {
	if raw == "" {
		return "", errf(CodeInvalidURL, "url is required")
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c == 0x7f {
			return "", errf(CodeInvalidURL, "url contains whitespace or control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errf(CodeInvalidURL, "invalid url")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", errf(CodeInvalidURL, "only http and https urls are supported")
	}
	if u.Host == "" {
		return "", errf(CodeInvalidURL, "url host is required")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return u.String(), nil
}
