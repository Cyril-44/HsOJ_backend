package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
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

func TestSOCKSImportProxyAddressType(t *testing.T) {
	for _, tc := range []struct {
		name, scheme string
		wantType     byte
		wantHost     string
	}{
		{name: "socks5 pins IP", scheme: "socks5", wantType: 1, wantHost: "8.8.8.8"},
		{name: "socks5h sends hostname", scheme: "socks5h", wantType: 3, wantHost: "example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			seen := make(chan struct {
				atyp byte
				host string
			}, 1)
			go func() {
				c, e := ln.Accept()
				if e != nil {
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(2 * time.Second))
				buf := make([]byte, 3)
				if _, e = io.ReadFull(c, buf); e != nil {
					return
				}
				_, _ = c.Write([]byte{5, 0})
				head := make([]byte, 4)
				if _, e = io.ReadFull(c, head); e != nil {
					return
				}
				var host string
				switch head[3] {
				case 1:
					b := make([]byte, 4)
					if _, e = io.ReadFull(c, b); e != nil {
						return
					}
					host = net.IP(b).String()
				case 3:
					n := []byte{0}
					if _, e = io.ReadFull(c, n); e != nil {
						return
					}
					b := make([]byte, n[0])
					if _, e = io.ReadFull(c, b); e != nil {
						return
					}
					host = string(b)
				case 4:
					b := make([]byte, 16)
					if _, e = io.ReadFull(c, b); e != nil {
						return
					}
					host = net.IP(b).String()
				default:
					return
				}
				p := make([]byte, 2)
				if _, e = io.ReadFull(c, p); e != nil {
					return
				}
				seen <- struct {
					atyp byte
					host string
				}{head[3], host}
				_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
			}()
			prior := importLookupIPAddr
			importLookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
				return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
			}
			defer func() { importLookupIPAddr = prior }()
			transport, err := newImportTransport(config.Config{FileImportProxy: tc.scheme + "://" + ln.Addr().String()})
			if err != nil {
				t.Fatal(err)
			}
			defer transport.(*http.Transport).CloseIdleConnections()
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
			_, err = transport.RoundTrip(req)
			if err == nil {
				t.Fatal("expected fake proxy refusal")
			}
			var got struct {
				atyp byte
				host string
			}
			select {
			case got = <-seen:
			case <-time.After(2 * time.Second):
				t.Fatal("fake proxy did not receive a SOCKS request")
			}
			if got.atyp != tc.wantType || got.host != tc.wantHost {
				t.Fatalf("SOCKS destination = type %d host %q, want type %d host %q", got.atyp, got.host, tc.wantType, tc.wantHost)
			}
		})
	}
}

func TestSOCKS5HImportPrecheckRejectsPrivateDNSBeforeProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		c, e := ln.Accept()
		if e == nil {
			accepted <- struct{}{}
			c.Close()
		}
	}()
	prior := importLookupIPAddr
	importLookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("10.0.0.1")}}, nil
	}
	defer func() { importLookupIPAddr = prior }()
	transport, err := newImportTransport(config.Config{FileImportProxy: "socks5h://" + ln.Addr().String()})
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
		t.Fatalf("mixed DNS was not rejected: response=%v err=%v", resp, err)
	}
	select {
	case <-accepted:
		t.Fatal("proxy was contacted after disallowed DNS answer")
	case <-time.After(50 * time.Millisecond):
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
	conn, err := dialImportProxy(context.Background(), "tcp", u, "8.8.8.8:443")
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

func TestNewImportTransportAdvertisesHTTP1OnlyAndVerifiesTLS(t *testing.T) {
	rt, err := newImportTransport(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	tr := rt.(*http.Transport)
	defer tr.CloseIdleConnections()
	if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 1 || tr.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatalf("unexpected TLS ALPN protocols: %#v", tr.TLSClientConfig)
	}
	if tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("TLS verification must remain enabled")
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
