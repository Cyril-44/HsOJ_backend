package api

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"hsoj/internal/platform/config"
)

func TestImportTransportRejectsSpecialAddresses(t *testing.T) {
	for _, raw := range []string{"127.0.0.1", "10.0.0.1", "100.64.0.1", "192.0.2.1", "192.88.99.1", "198.18.0.1", "2001:db8::1", "::ffff:10.0.0.1", "::ffff:192.88.99.1", "169.254.1.1", "224.0.0.1"} {
		if publicImportIP(net.ParseIP(raw)) {
			t.Errorf("special address accepted: %s", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !publicImportIP(net.ParseIP(raw)) {
			t.Errorf("public address rejected: %s", raw)
		}
	}
}

func TestHTTPImportProxyConnectPinsLiteralAndAuth(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	seen := make(chan string, 1)
	go func() {
		c, e := ln.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		br := bufio.NewReader(c)
		var lines []string
		for {
			line, e := br.ReadString('\n')
			if e != nil {
				return
			}
			lines = append(lines, line)
			if line == "\r\n" {
				break
			}
		}
		seen <- strings.Join(lines, "")
		_, _ = fmt.Fprint(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		_, _ = c.Write([]byte("TUNNEL"))
	}()
	u, _ := url.Parse("http://alice:secret@" + ln.Addr().String())
	conn, err := dialImportProxy(context.Background(), "tcp", u, net.ParseIP("8.8.8.8"), "443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	got := <-seen
	if !strings.Contains(got, "CONNECT 8.8.8.8:443 HTTP/1.1") || !strings.Contains(got, "Proxy-Authorization: Basic YWxpY2U6c2VjcmV0") {
		t.Fatalf("unexpected CONNECT request: %q", got)
	}
	buf := make([]byte, 6)
	if _, err := conn.Read(buf); err != nil || string(buf) != "TUNNEL" {
		t.Fatalf("tunnel bytes lost: %q %v", buf, err)
	}
}

func TestNewImportTransportValidatesProxyConfig(t *testing.T) {
	if _, err := newImportTransport(config.Config{FileImportProxy: "http://user:secret@proxy:0"}); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("proxy validation error leaked credentials: %v", err)
	}
}

func TestRealImportTransportBlocksPrivateDNSAnswer(t *testing.T) {
	prior := importLookupIPAddr
	importLookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != "example.com." {
			t.Errorf("DNS lookup was not absolute: %q", host)
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	defer func() { importLookupIPAddr = prior }()
	transport, err := newImportTransport(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer transport.(*http.Transport).CloseIdleConnections()
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "disallowed address") {
		t.Fatalf("private DNS answer was not blocked by real transport: response=%v err=%v", resp, err)
	}
}
