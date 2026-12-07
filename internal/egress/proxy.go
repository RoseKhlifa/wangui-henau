package egress

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ParseProxies parses a comma-separated list of egress proxies, each either
// http://[user:pass@]host:port (HTTP CONNECT) or socks5://[user:pass@]host:port.
// Empty entries are skipped. Errors never repeat the input, which may hold a
// password.
func ParseProxies(list string) ([]*url.URL, error) {
	var out []*url.URL
	for raw := range strings.SplitSeq(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		n := len(out) + 1
		u, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("proxy #%d is not a valid URL", n)
		}
		switch u.Scheme {
		case "http", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("proxy #%d: unsupported scheme %q (use http or socks5)", n, u.Scheme)
		}
		if u.Hostname() == "" {
			return nil, fmt.Errorf("proxy #%d: missing host", n)
		}
		out = append(out, u)
	}
	return out, nil
}

// ProxyRoute returns a route that reaches the target through proxy u. The
// proxy resolves the target name itself, so it can use IPv6 even when this
// host cannot.
func ProxyRoute(u *url.URL) (Route, error) {
	d := &net.Dialer{Timeout: AttemptTimeout, KeepAlive: 30 * time.Second}
	return proxyRoute(u, d.DialContext)
}

func proxyRoute(u *url.URL, dial dialFunc) (Route, error) {
	name := "proxy " + u.Redacted()
	switch u.Scheme {
	case "http":
		return Route{Name: name, Dial: httpConnect(u, dial)}, nil
	case "socks5", "socks5h":
		return Route{Name: name, Dial: socks5Connect(u, dial)}, nil
	}
	return Route{}, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
}

func proxyAddr(u *url.URL, defaultPort string) string {
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func httpConnect(u *url.URL, dial dialFunc) func(context.Context, string) (net.Conn, error) {
	addr := proxyAddr(u, "80")
	var auth string
	if u.User != nil {
		pass, _ := u.User.Password()
		auth = "Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pass))
	}
	return func(ctx context.Context, target string) (net.Conn, error) {
		conn, err := dial(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		br := bufio.NewReader(conn)
		err = handshake(ctx, conn, func() error {
			req := &http.Request{
				Method: http.MethodConnect,
				URL:    &url.URL{Opaque: target},
				Host:   target,
				Header: make(http.Header),
			}
			if auth != "" {
				req.Header.Set("Proxy-Authorization", auth)
			}
			if err := req.Write(conn); err != nil {
				return err
			}
			resp, err := http.ReadResponse(br, req)
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("proxy answered CONNECT with %s", resp.Status)
			}
			return nil
		})
		if err != nil {
			conn.Close()
			return nil, err
		}
		if br.Buffered() > 0 {
			return &bufferedConn{Conn: conn, r: br}, nil
		}
		return conn, nil
	}
}

// bufferedConn hands out bytes that arrived together with the proxy's reply
// before reading from the connection again.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func socks5Connect(u *url.URL, dial dialFunc) func(context.Context, string) (net.Conn, error) {
	addr := proxyAddr(u, "1080")
	var user, pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	return func(ctx context.Context, target string) (net.Conn, error) {
		host, portText, err := net.SplitHostPort(target)
		if err != nil {
			return nil, err
		}
		port, err := strconv.ParseUint(portText, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("bad port in %q", target)
		}
		conn, err := dial(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		if err := handshake(ctx, conn, func() error {
			return socks5Handshake(conn, host, uint16(port), user, pass)
		}); err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	}
}

// handshake runs a proxy negotiation on conn within AttemptTimeout, and
// aborts it as soon as ctx is done.
func handshake(ctx context.Context, conn net.Conn, negotiate func() error) error {
	deadline := time.Now().Add(AttemptTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	err := negotiate()
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return err
	}
	return conn.SetDeadline(time.Time{})
}

const (
	socksVersion    = 5
	socksNoAuth     = 0
	socksUserPass   = 2
	socksConnect    = 1
	socksAtypIPv4   = 1
	socksAtypDomain = 3
	socksAtypIPv6   = 4
)

// socks5Handshake asks a SOCKS5 server (RFC 1928, with RFC 1929
// username/password auth) to connect to host:port. Names are sent as names,
// so the proxy resolves them.
func socks5Handshake(rw io.ReadWriter, host string, port uint16, user, pass string) error {
	methods := []byte{socksNoAuth}
	if user != "" || pass != "" {
		methods = append(methods, socksUserPass)
	}
	if _, err := rw.Write(append([]byte{socksVersion, byte(len(methods))}, methods...)); err != nil {
		return err
	}
	var reply [2]byte
	if _, err := io.ReadFull(rw, reply[:]); err != nil {
		return err
	}
	if reply[0] != socksVersion {
		return fmt.Errorf("socks5: unexpected version %d", reply[0])
	}
	switch reply[1] {
	case socksNoAuth:
	case socksUserPass:
		if len(user) > 255 || len(pass) > 255 {
			return errors.New("socks5: username or password too long")
		}
		msg := append([]byte{1, byte(len(user))}, user...)
		msg = append(msg, byte(len(pass)))
		msg = append(msg, pass...)
		if _, err := rw.Write(msg); err != nil {
			return err
		}
		if _, err := io.ReadFull(rw, reply[:]); err != nil {
			return err
		}
		if reply[1] != 0 {
			return errors.New("socks5: authentication failed")
		}
	default:
		return errors.New("socks5: proxy accepts none of our authentication methods")
	}

	req := []byte{socksVersion, socksConnect, 0}
	if ip := net.ParseIP(host); ip == nil {
		if len(host) > 255 {
			return errors.New("socks5: host name too long")
		}
		req = append(req, socksAtypDomain, byte(len(host)))
		req = append(req, host...)
	} else if ip4 := ip.To4(); ip4 != nil {
		req = append(req, socksAtypIPv4)
		req = append(req, ip4...)
	} else {
		req = append(req, socksAtypIPv6)
		req = append(req, ip.To16()...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := rw.Write(req); err != nil {
		return err
	}

	var head [4]byte
	if _, err := io.ReadFull(rw, head[:]); err != nil {
		return err
	}
	if head[0] != socksVersion {
		return fmt.Errorf("socks5: unexpected version %d", head[0])
	}
	if head[1] != 0 {
		return fmt.Errorf("socks5: connect failed: %s", socksReplyText(head[1]))
	}
	var skip int
	switch head[3] {
	case socksAtypIPv4:
		skip = net.IPv4len
	case socksAtypIPv6:
		skip = net.IPv6len
	case socksAtypDomain:
		var n [1]byte
		if _, err := io.ReadFull(rw, n[:]); err != nil {
			return err
		}
		skip = int(n[0])
	default:
		return fmt.Errorf("socks5: unknown address type %d", head[3])
	}
	_, err := io.ReadFull(rw, make([]byte, skip+2)) // bound address and port
	return err
}

func socksReplyText(code byte) string {
	switch code {
	case 1:
		return "general failure"
	case 2:
		return "not allowed by ruleset"
	case 3:
		return "network unreachable"
	case 4:
		return "host unreachable"
	case 5:
		return "connection refused"
	case 6:
		return "TTL expired"
	case 7:
		return "command not supported"
	case 8:
		return "address type not supported"
	}
	return fmt.Sprintf("code %d", code)
}
