package webtask

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// defaultLookupIP is a variable so tests in this package can replace it.
var defaultLookupIP = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

func (s *Service) initHTTP() {
	s.dialer = &net.Dialer{
		Timeout:   s.connectTimeout,
		KeepAlive: 30 * time.Second,
	}
	s.transport = &http.Transport{
		// A nil Proxy deliberately ignores HTTP_PROXY/HTTPS_PROXY and friends.
		Proxy:                 nil,
		DialContext:           s.dialContext,
		TLSHandshakeTimeout:   s.connectTimeout,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	s.client = &http.Client{
		Transport:     s.transport,
		CheckRedirect: s.checkRedirect,
	}
}

// parseTargetURL validates the URL structure (scheme, authority, userinfo)
// without performing DNS resolution. It never accepts a URL carrying
// credentials or a non-HTTP scheme.
func parseTargetURL(raw string) (*url.URL, *Error) {
	if strings.ContainsAny(raw, "\x00\r\n\t") || strings.TrimSpace(raw) != raw {
		return nil, NewError(CodeUnsupportedURL, "url is not a supported http(s) URL", false)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, NewError(CodeUnsupportedURL, "url is not a supported http(s) URL", false)
	}
	if err := validateURLStruct(u); err != nil {
		return nil, err
	}
	return u, nil
}

func validateURLStruct(u *url.URL) *Error {
	if u == nil {
		return NewError(CodeUnsupportedURL, "url is not a supported http(s) URL", false)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return NewError(CodeUnsupportedURL, "url scheme must be http or https", false)
	}
	if u.Opaque != "" || u.User != nil {
		return NewError(CodeUnsupportedURL, "url must not contain credentials", false)
	}
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, "%") {
		return NewError(CodeUnsupportedURL, "url must contain a host", false)
	}
	if u.Host != "" && strings.HasSuffix(u.Host, ":") {
		return NewError(CodeUnsupportedURL, "url has an invalid port", false)
	}
	// url.Parse accepts a numeric port out of range in some forms; validating
	// through net/http is deferred to the request, but a present invalid port
	// must not turn into a transport-level surprise.
	if port := u.Port(); port != "" {
		if _, err := net.LookupPort("tcp", port); err != nil {
			return NewError(CodeUnsupportedURL, "url has an invalid port", false)
		}
	}
	return nil
}

// validateHost requires every resolved address to be public. IP literals skip
// DNS. When AllowPrivate is set it deliberately does no resolution, letting
// httptest-style callers use loopback names directly.
func (s *Service) validateHost(ctx context.Context, host string) ([]net.IP, *Error) {
	if s.allowPrivate {
		return nil, nil
	}
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return nil, NewError(CodePrivateAddress, "url resolves to a non-public address", false)
		}
		return []net.IP{ip}, nil
	}
	addrs, err := s.lookupIP(ctx, host)
	if err != nil {
		return nil, mapLookupError(ctx, err)
	}
	if len(addrs) == 0 {
		return nil, NewError(CodeNetwork, "url host did not resolve", true)
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		if addr.IP == nil || addr.Zone != "" || !isPublicIP(addr.IP) {
			return nil, NewError(CodePrivateAddress, "url resolves to a non-public address", false)
		}
		ips = append(ips, addr.IP)
	}
	return ips, nil
}

func mapLookupError(ctx context.Context, err error) *Error {
	if ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
		return NewError(CodeTimeout, "url host resolution timed out", true)
	}
	if ctx.Err() == context.Canceled || errors.Is(err, context.Canceled) {
		return NewError(CodeCanceled, "url host resolution was canceled", false)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return NewError(CodeTimeout, "url host resolution timed out", true)
	}
	return NewError(CodeNetwork, "url host could not be resolved", true)
}

// dialContext is the transport's only dialer. In public-only mode it resolves
// the host, rejects any non-public address, and dials one of the validated IPs
// directly so a second DNS answer cannot redirect the connection.
func (s *Service) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.allowPrivate {
		return s.dialer.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, NewError(CodeNetwork, "invalid dial address", true)
	}
	lookupCtx, cancelLookup := context.WithTimeout(ctx, s.connectTimeout)
	ips, werr := s.validateHost(lookupCtx, host)
	cancelLookup()
	if werr != nil {
		return nil, werr
	}
	var lastErr error
	for _, ip := range ips {
		conn, derr := s.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	if lastErr == nil {
		lastErr = errors.New("no address to dial")
	}
	return nil, mapNetworkError(ctx, lastErr)
}

// checkRedirect revalidates every redirect target, caps the chain at five
// redirects, and rejects non-http(s) schemes, userinfo and non-public hosts.
func (s *Service) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return NewError(CodeNetwork, "too many redirects", true)
	}
	if req == nil || req.URL == nil {
		return NewError(CodeUnsupportedURL, "redirect target is not a supported URL", false)
	}
	if err := validateURLStruct(req.URL); err != nil {
		return err
	}
	lookupCtx, cancel := context.WithTimeout(req.Context(), s.connectTimeout)
	defer cancel()
	if _, err := s.validateHost(lookupCtx, req.URL.Hostname()); err != nil {
		return err
	}
	return nil
}

// mapNetworkError translates transport/DNS/context failures to the stable
// webtask error vocabulary. Errors that are already webtask errors are
// preserved (including ones wrapped by net/url and net.OpError).
func mapNetworkError(ctx context.Context, err error) *Error {
	if err == nil {
		return nil
	}
	if werr, ok := asWebTaskError(err); ok {
		return werr
	}
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
		return NewError(CodeTimeout, "request timed out", true)
	}
	if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
		return NewError(CodeCanceled, "request was canceled", false)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return NewError(CodeTimeout, "request timed out", true)
	}
	if strings.Contains(strings.ToLower(err.Error()), "unsupported protocol scheme") {
		return NewError(CodeUnsupportedURL, "redirect target uses an unsupported scheme", false)
	}
	return NewError(CodeNetwork, "request failed", true)
}

func (s *Service) request(ctx context.Context, method, rawURL string, headers http.Header) (*http.Request, *Error) {
	u, perr := parseTargetURL(rawURL)
	if perr != nil {
		return nil, perr
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, NewError(CodeUnsupportedURL, "url is not a supported http(s) URL", false)
	}
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	return req, nil
}

// isPublicIP reports whether ip is a globally routable unicast address. It
// additionally rejects special-purpose ranges that Go's IsGlobalUnicast treats
// as global but that are not public destinations (CGNAT, documentation,
// benchmarking, protocol-assignment and reserved ranges).
func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if !v4.IsGlobalUnicast() || v4.IsLoopback() || v4.IsPrivate() ||
			v4.IsLinkLocalUnicast() || v4.IsLinkLocalMulticast() || v4.IsMulticast() || v4.IsUnspecified() {
			return false
		}
		for _, prefix := range nonPublicIPv4 {
			if prefix.Contains(v4) {
				return false
			}
		}
		return true
	}
	if !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, prefix := range nonPublicIPv6 {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

var nonPublicIPv4 = mustPrefixes(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
)

var nonPublicIPv6 = mustPrefixes(
	"::/128",
	"::1/128",
	"64:ff9b:1::/48",
	"100::/64",
	"2001:2::/48",
	"2001:10::/28",
	"2001:db8::/32",
	"2001::/32",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
)

func mustPrefixes(cidrs ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(fmt.Sprintf("webtask: invalid built-in CIDR %q", cidr))
		}
		out = append(out, network)
	}
	return out
}
