package api

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"
	"hsoj/internal/platform/config"
)

// newImportTransport validates a locally resolved public address for each
// HTTPS connection. SOCKS5H sends the validated hostname to the trusted proxy
// for its own resolution; other routes connect to the validated address. The
// standard Transport still verifies TLS against the request hostname.
func newImportTransport(cfg config.Config) (http.RoundTripper, error) {
	proxyURL, err := cfg.FileImportProxyURL()
	if err != nil {
		return nil, err
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DisableKeepAlives = true
	base.ForceAttemptHTTP2 = false
	base.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if base.TLSClientConfig == nil {
		base.TLSClientConfig = &tls.Config{}
	} else {
		base.TLSClientConfig = base.TLSClientConfig.Clone()
	}
	base.TLSClientConfig.NextProtos = []string{"http/1.1"}
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if original, ok := ctx.Value(importRequestContextKey{}).(context.Context); ok {
			stop := context.AfterFunc(original, cancel)
			defer stop()
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil || port != "443" {
			return nil, fmt.Errorf("import destination is invalid")
		}
		normalizedHost, err := normalizeImportDomain(host)
		if err != nil {
			return nil, fmt.Errorf("import destination is invalid")
		}
		ips, err := resolvePublicImportIPs(ctx, normalizedHost)
		if err != nil {
			return nil, err
		}
		if proxyURL != nil && proxyURL.Scheme == "socks5h" {
			// SOCKS5H resolves and connects once inside the trusted proxy. Local
			// answers are still checked above, but repeating this same hostname
			// request for every answer would not select those individual peers.
			return dialImportProxy(ctx, network, proxyURL, net.JoinHostPort(normalizedHost, port))
		}
		var last error
		for i, ip := range ips {
			attemptCtx := ctx
			attemptCancel := func() {}
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					break
				}
				attemptCtx, attemptCancel = context.WithTimeout(ctx, remaining/time.Duration(len(ips)-i))
			} else {
				attemptCtx, attemptCancel = context.WithTimeout(ctx, 30*time.Second/time.Duration(len(ips)-i))
			}
			var conn net.Conn
			if proxyURL == nil {
				conn, err = dialIP(attemptCtx, network, ip, port)
			} else {
				conn, err = dialImportProxy(attemptCtx, network, proxyURL, net.JoinHostPort(ip.String(), port))
			}
			attemptCancel()
			if err == nil {
				return conn, nil
			}
			last = err
			if ctx.Err() != nil {
				break
			}
		}
		if last == nil {
			last = fmt.Errorf("import connection failed")
		}
		return nil, last
	}
	return base, nil
}

var importLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

func resolvePublicImportIPs(ctx context.Context, host string) ([]net.IP, error) {
	// A terminal dot prevents search-suffix expansion for single-label names.
	if !strings.HasSuffix(host, ".") {
		host += "."
	}
	answers, err := importLookupIPAddr(ctx, host)
	if err != nil || len(answers) == 0 {
		return nil, fmt.Errorf("import host resolution failed")
	}
	out := make([]net.IP, 0, len(answers))
	for _, answer := range answers {
		ip := answer.IP
		if answer.Zone != "" || !publicImportIP(ip) {
			return nil, fmt.Errorf("import host resolved to a disallowed address")
		}
		out = append(out, ip)
	}
	return out, nil
}

func publicImportIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok || !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() {
		return false
	}
	if a.Is4In6() {
		a = a.Unmap()
	}
	if a.Is6() && !netip.MustParsePrefix("2000::/3").Contains(a) {
		return false
	}
	// Also reject documentation, benchmarking, CGNAT, transition and special-use blocks.
	for _, raw := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "2001::/23", "2002::/16", "3fff::/20", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "::/96", "fc00::/7"} {
		p, _ := netip.ParsePrefix(raw)
		if p.Contains(a) {
			return false
		}
	}
	return true
}

func dialIP(ctx context.Context, network string, ip net.IP, port string) (net.Conn, error) {
	return (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
}

func dialImportProxy(ctx context.Context, network string, u *url.URL, destination string) (net.Conn, error) {
	proxyHost := u.Hostname()
	proxyPort := u.Port()
	if proxyPort == "" {
		if u.Scheme == "https" {
			proxyPort = "443"
		} else if strings.HasPrefix(u.Scheme, "socks5") {
			proxyPort = "1080"
		} else {
			proxyPort = "80"
		}
	}
	if strings.HasPrefix(u.Scheme, "socks5") {
		var auth *proxy.Auth
		if u.User != nil {
			pass, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pass}
		}
		d, err := proxy.SOCKS5("tcp", net.JoinHostPort(proxyHost, proxyPort), auth, &net.Dialer{Timeout: 30 * time.Second})
		if err != nil {
			return nil, fmt.Errorf("import proxy setup failed")
		}
		cd, ok := d.(proxy.ContextDialer)
		if !ok {
			return nil, fmt.Errorf("import proxy does not support cancellation")
		}
		return cd.DialContext(ctx, network, destination)
	}
	conn, err := (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(proxyHost, proxyPort))
	if err != nil {
		return nil, fmt.Errorf("import proxy connection failed")
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			conn.Close()
		}
	}()
	if u.Scheme == "https" {
		name := proxyHost
		secured := tls.Client(conn, &tls.Config{ServerName: name, MinVersion: tls.VersionTLS12})
		if err := secured.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("import proxy TLS failed")
		}
		conn = secured
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var stopDeadline func() bool
	if ctx.Done() != nil {
		stopDeadline = context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
		defer stopDeadline()
	}
	connect := destination
	if _, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", connect, connect); err != nil {
		return nil, fmt.Errorf("import proxy negotiation failed")
	}
	if u.User != nil {
		pass, _ := u.User.Password()
		credential := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pass))
		if _, err = fmt.Fprintf(conn, "Proxy-Authorization: Basic %s\r\n", credential); err != nil {
			return nil, fmt.Errorf("import proxy negotiation failed")
		}
	}
	if _, err = io.WriteString(conn, "\r\n"); err != nil {
		return nil, fmt.Errorf("import proxy negotiation failed")
	}
	br := bufio.NewReader(conn)
	var header strings.Builder
	for header.Len() <= 16<<10 {
		line, readErr := br.ReadSlice('\n')
		if readErr != nil || header.Len()+len(line) > 16<<10 {
			return nil, fmt.Errorf("import proxy negotiation failed")
		}
		header.Write(line)
		if string(line) == "\r\n" {
			break
		}
	}
	if header.Len() > 16<<10 {
		return nil, fmt.Errorf("import proxy negotiation failed")
	}
	first := strings.SplitN(header.String(), "\r\n", 2)[0]
	parts := strings.Fields(first)
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") {
		return nil, fmt.Errorf("import proxy negotiation failed")
	}
	status, parseErr := strconv.Atoi(parts[1])
	if parseErr != nil || status < 200 || status > 299 {
		return nil, fmt.Errorf("import proxy refused tunnel")
	}
	if stopDeadline != nil && !stopDeadline() {
		return nil, fmt.Errorf("import proxy negotiation canceled")
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("import proxy negotiation canceled")
	}
	_ = conn.SetDeadline(time.Time{})
	closeOnError = false
	return &bufferedConn{Conn: conn, reader: br}, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
