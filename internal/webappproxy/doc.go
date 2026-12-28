// Package webappproxy is the POC for the P2 remote web application gateway.
//
// It authenticates a short-lived, view-scoped HMAC token and reverse-proxies
// HTTP and WebSocket traffic to an app that is required to listen on loopback.
// It is deliberately not wired into platformd: plugin registration, dedicated
// app origins, bootstrap/cookie exchange, revocation and workspace policy are
// design work for the real gateway (see design/server/webapps.md).
package webappproxy
