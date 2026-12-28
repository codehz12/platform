// Command platform-webapp-poc is a developer-only demonstration of the P2
// remote-web-application proxy. It is NOT part of the release, is not wired
// into platformd, and must not be exposed as a production service.
//
// It validates a short-lived HMAC view token (issued by -issue or provided by a
// caller) and reverse-proxies HTTP/WebSocket traffic to a loopback-only
// upstream. It is intentionally single app/view and has no plugin lifecycle,
// revocation store, bootstrap page, TLS termination, or workspace policy.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"platform/internal/webappproxy"
)

func main() {
	upstreamFlag := flag.String("upstream", "", "loopback upstream base URL, e.g. http://127.0.0.1:3000")
	listenFlag := flag.String("listen", "127.0.0.1:9443", "loopback listen address for the demo proxy")
	keyFlag := flag.String("token-key", "", "dev-only HMAC key (>=32 bytes); never reuse in production")
	issueFlag := flag.Bool("issue", false, "issue a view token for the given claims and exit (dev only)")
	tokenFlag := flag.String("token", "", "optional pre-issued token to validate at startup (dev only)")
	appID := flag.String("app-id", "code-server", "app id bound into the token")
	viewID := flag.String("view-id", "poc-view-1", "view id bound into the token")
	audience := flag.String("audience", "https://apps.example", "audience bound into the token")
	workspaceID := flag.String("workspace", "", "optional workspace id bound into the token")
	allowedOrigin := flag.String("allowed-origin", "", "public app origin used for Origin checks, e.g. https://apps.example")
	publicOrigin := flag.String("public-origin", "", "optional public origin for absolute redirect rewriting")
	prefix := flag.String("prefix", "", "optional path prefix to strip, e.g. /apps/code-server/view-1")
	cookieName := flag.String("cookie", webappproxy.DefaultCookieName, "token cookie name; empty disables cookie auth")
	ttl := flag.Duration("ttl", 5*time.Minute, "token lifetime (1s..15m)")
	flag.Parse()

	if *keyFlag == "" {
		fmt.Fprintln(os.Stderr, "platform-webapp-poc: -token-key is required (dev-only HMAC key, >=32 bytes)")
		os.Exit(2)
	}
	tm, err := webappproxy.NewTokenManager([]byte(*keyFlag))
	if err != nil {
		fmt.Fprintln(os.Stderr, "platform-webapp-poc: invalid -token-key:", err)
		os.Exit(2)
	}
	if *issueFlag {
		token, _, err := tm.Issue(webappproxy.IssueRequest{
			AppID: *appID, ViewID: *viewID, Audience: *audience,
			WorkspaceID: *workspaceID, TTL: *ttl,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "platform-webapp-poc: issue token:", err)
			os.Exit(1)
		}
		// This is an explicit developer issue mode, not request logging. Do not
		// copy this pattern into a service workflow.
		fmt.Println(token)
		return
	}
	if *upstreamFlag == "" || *allowedOrigin == "" {
		fmt.Fprintln(os.Stderr, "platform-webapp-poc: -upstream and -allowed-origin are required")
		os.Exit(2)
	}
	upstream, err := url.Parse(*upstreamFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "platform-webapp-poc: invalid -upstream")
		os.Exit(2)
	}
	if err := requireLoopbackListen(*listenFlag); err != nil {
		fmt.Fprintln(os.Stderr, "platform-webapp-poc:", err)
		os.Exit(2)
	}
	if *tokenFlag != "" {
		if _, err := tm.Validate(*tokenFlag, webappproxy.Expected{
			AppID: *appID, ViewID: *viewID, Audience: *audience, WorkspaceID: *workspaceID,
		}); err != nil {
			// Do not echo the token or detailed validation state.
			fmt.Fprintln(os.Stderr, "platform-webapp-poc: pre-issued token is not valid for these claims")
			os.Exit(2)
		}
	}
	handler, err := webappproxy.NewHandler(webappproxy.Config{
		Upstream:        upstream,
		Tokens:          tm,
		AppID:           *appID,
		ViewID:          *viewID,
		Audience:        *audience,
		WorkspaceID:     *workspaceID,
		AllowedOrigin:   *allowedOrigin,
		PublicOrigin:    *publicOrigin,
		Prefix:          *prefix,
		TokenCookieName: *cookieName,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "platform-webapp-poc: invalid configuration:", err)
		os.Exit(2)
	}
	srv := &http.Server{
		Addr:              *listenFlag,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	// Startup information only; request logs and tokens are deliberately not
	// written by this demo. The real gateway must redact tokens if it logs.
	log.Printf("webapp POC listening on %s -> %s (app=%s view=%s)", *listenFlag, upstream.String(), *appID, *viewID)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("webapp POC server ended: %v", err)
		os.Exit(1)
	}
}

func requireLoopbackListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return fmt.Errorf("-listen must be host:port")
	}
	if host == "" {
		return fmt.Errorf("-listen must bind loopback, not all interfaces")
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("-listen must bind loopback (127.0.0.0/8, ::1 or localhost)")
	}
	return nil
}
