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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeConn stands in for a connection in tests that never use it for I/O.
type fakeConn struct {
	net.Conn
	name   string
	closed atomic.Bool
}

func (c *fakeConn) Close() error {
	c.closed.Store(true)
	return nil
}

func connected(c net.Conn) attempt {
	return func(context.Context) (net.Conn, error) { return c, nil }
}

func failed(msg string) attempt {
	return func(context.Context) (net.Conn, error) { return nil, errors.New(msg) }
}

// stalled never connects; it closes cancelled once its context ends.
func stalled(cancelled chan<- struct{}) attempt {
	return func(ctx context.Context) (net.Conn, error) {
		<-ctx.Done()
		if cancelled != nil {
			close(cancelled)
		}
		return nil, ctx.Err()
	}
}

func TestRaceGivesEachAttemptAHeadStart(t *testing.T) {
	cancelled := make(chan struct{})
	want := &fakeConn{name: "second"}
	start := time.Now()
	conn, idx, err := race(context.Background(), []attempt{stalled(cancelled), connected(want)}, 50*time.Millisecond)
	if err != nil || idx != 1 || conn != want {
		t.Fatalf("race = %v, %d, %v; want the second attempt", conn, idx, err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("second attempt won after %v, before the first one's 50ms head start", elapsed)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("the stalled attempt was not cancelled")
	}
}

func TestRaceMovesOnAsSoonAsAnAttemptFails(t *testing.T) {
	want := &fakeConn{name: "second"}
	start := time.Now()
	conn, idx, err := race(context.Background(), []attempt{failed("refused"), connected(want)}, time.Hour)
	if err != nil || idx != 1 || conn != want {
		t.Fatalf("race = %v, %d, %v; want the second attempt", conn, idx, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("second attempt waited %v after the first one failed", elapsed)
	}
}

func TestRaceReportsEveryError(t *testing.T) {
	_, _, err := race(context.Background(), []attempt{failed("first boom"), failed("second boom")}, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "first boom") || !strings.Contains(err.Error(), "second boom") {
		t.Fatalf("err = %v, want both failures", err)
	}
}

func TestRaceClosesConnectionsThatArriveLate(t *testing.T) {
	late := &fakeConn{name: "late"}
	release := make(chan struct{})
	ignoresCancel := func(context.Context) (net.Conn, error) {
		<-release
		return late, nil
	}
	winner := &fakeConn{name: "winner"}
	conn, _, err := race(context.Background(), []attempt{ignoresCancel, connected(winner)}, 10*time.Millisecond)
	if err != nil || conn != winner {
		t.Fatalf("race = %v, %v; want the winner", conn, err)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for !late.closed.Load() {
		if time.Now().After(deadline) {
			t.Fatal("a connection that lost the race was left open")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if winner.closed.Load() {
		t.Fatal("the winning connection was closed")
	}
}

func lookupBoth(context.Context, string) ([]net.IPAddr, error) {
	// IPv6 listed first, the way RFC 6724 sorting usually returns them.
	return []net.IPAddr{{IP: net.ParseIP("2001:db8::6")}, {IP: net.ParseIP("192.0.2.6")}}, nil
}

func TestDirectTriesIPv4First(t *testing.T) {
	var mu sync.Mutex
	var dialed []string
	dial := func(_ context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, network+" "+addr)
		mu.Unlock()
		return &fakeConn{name: addr}, nil
	}
	conn, err := directRoute(lookupBoth, dial, 50*time.Millisecond).Dial(context.Background(), "school.example:443")
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.(*fakeConn).name; got != "192.0.2.6:443" {
		t.Fatalf("connected to %s, want the IPv4 address", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "tcp4 192.0.2.6:443" {
		t.Fatalf("dialed %v, want only IPv4", dialed)
	}
}

func TestDirectSwitchesToIPv6WhenIPv4Stalls(t *testing.T) {
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network == "tcp4" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &fakeConn{name: addr}, nil
	}
	conn, err := directRoute(lookupBoth, dial, 20*time.Millisecond).Dial(context.Background(), "school.example:443")
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.(*fakeConn).name; got != "[2001:db8::6]:443" {
		t.Fatalf("connected to %s, want the IPv6 address", got)
	}
}

func TestDialerFallsBackToProxyAndRemembersIt(t *testing.T) {
	var directCalls, proxyCalls atomic.Int32
	direct := Route{Name: "direct", Dial: func(ctx context.Context, _ string) (net.Conn, error) {
		directCalls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	proxy := Route{Name: "proxy test", Dial: func(context.Context, string) (net.Conn, error) {
		proxyCalls.Add(1)
		return &fakeConn{name: "via proxy"}, nil
	}}
	d := newDialer([]Route{direct, proxy}, nil)
	d.routeDelay = 20 * time.Millisecond
	now := time.Unix(1_700_000_000, 0)
	d.now = func() time.Time { return now }

	dial := func() string {
		t.Helper()
		conn, err := d.DialContext(context.Background(), "tcp", "school.example:443")
		if err != nil {
			t.Fatal(err)
		}
		return conn.(*fakeConn).name
	}

	if got := dial(); got != "via proxy" || directCalls.Load() != 1 {
		t.Fatalf("first dial: got %q with %d direct calls", got, directCalls.Load())
	}
	// The proxy worked last time, so it goes first and wins before direct starts.
	if got := dial(); got != "via proxy" || directCalls.Load() != 1 || proxyCalls.Load() != 2 {
		t.Fatalf("second dial: got %q with %d direct / %d proxy calls", got, directCalls.Load(), proxyCalls.Load())
	}
	// Once the memory expires, the configured order applies again.
	now = now.Add(PreferTTL + time.Second)
	if got := dial(); got != "via proxy" || directCalls.Load() != 2 {
		t.Fatalf("after expiry: got %q with %d direct calls", got, directCalls.Load())
	}
}

func TestDialerErrorNamesEveryRoute(t *testing.T) {
	d := newDialer([]Route{
		{Name: "direct", Dial: func(context.Context, string) (net.Conn, error) { return nil, errors.New("timeout") }},
		{Name: "proxy http://203.0.113.10:18888", Dial: func(context.Context, string) (net.Conn, error) { return nil, errors.New("refused") }},
	}, nil)
	_, err := d.DialContext(context.Background(), "tcp", "school.example:443")
	if err == nil {
		t.Fatal("want an error when every route fails")
	}
	for _, want := range []string{"school.example:443", "direct: timeout", "proxy http://203.0.113.10:18888: refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, missing %q", err, want)
		}
	}
}

func TestParseProxies(t *testing.T) {
	urls, err := ParseProxies(" http://wangui:s3cret@203.0.113.10:18888 , ,socks5://198.51.100.2:1080 ")
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) != 2 || urls[0].Host != "203.0.113.10:18888" || urls[1].Scheme != "socks5" {
		t.Fatalf("got %v", urls)
	}
	if urls, err := ParseProxies("  "); err != nil || urls != nil {
		t.Fatalf("empty list: got %v, %v", urls, err)
	}
	for _, bad := range []string{
		"ftp://203.0.113.10:21",
		"http://wangui:s3cret@[::1",
		"socks5://",
		"203.0.113.10:18888",
	} {
		_, err := ParseProxies(bad)
		if err == nil {
			t.Fatalf("ParseProxies(%q) accepted an invalid proxy", bad)
		}
		if strings.Contains(err.Error(), "s3cret") {
			t.Fatalf("error leaks the password: %v", err)
		}
	}
}

func TestRouteNamesHidePasswords(t *testing.T) {
	urls, err := ParseProxies("http://wangui:s3cret@203.0.113.10:18888")
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(urls, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(d.Routes(), " | ")
	if !strings.HasPrefix(got, "direct | proxy http://wangui:") || strings.Contains(got, "s3cret") {
		t.Fatalf("routes = %q", got)
	}
}

// startProxy runs handle for every connection accepted on a local port.
func startProxy(t *testing.T, handle func(c net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				handle(c)
			}()
		}
	}()
	return ln.Addr().String()
}

func mustRoute(t *testing.T, raw string) Route {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ProxyRoute(u)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func assertEcho(t *testing.T, conn net.Conn) {
	t.Helper()
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("tunnel echoed %q, %v", buf, err)
	}
}

func TestHTTPConnectTunnelsToTarget(t *testing.T) {
	seen := make(chan string, 1)
	addr := startProxy(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			seen <- err.Error()
			return
		}
		seen <- req.Method + " " + req.Host + " " + req.Header.Get("Proxy-Authorization")
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		io.Copy(c, br)
	})
	conn, err := mustRoute(t, "http://wangui:s3cret@"+addr).Dial(context.Background(), "school.example:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	want := "CONNECT school.example:443 Basic " + base64.StdEncoding.EncodeToString([]byte("wangui:s3cret"))
	if got := <-seen; got != want {
		t.Fatalf("proxy saw %q, want %q", got, want)
	}
	assertEcho(t, conn)
}

func TestHTTPConnectReportsRefusal(t *testing.T) {
	addr := startProxy(t, func(c net.Conn) {
		if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
			io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
		}
	})
	_, err := mustRoute(t, "http://wangui:s3cret@"+addr).Dial(context.Background(), "school.example:443")
	if err == nil || !strings.Contains(err.Error(), "407") {
		t.Fatalf("err = %v, want the 407 refusal", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks the password: %v", err)
	}
}

func TestProxyHandshakeStopsWhenContextEnds(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	addr := startProxy(t, func(net.Conn) { <-block }) // accepts, never answers
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := mustRoute(t, "http://"+addr).Dial(ctx, "school.example:443"); err == nil {
		t.Fatal("want an error from a proxy that never answers")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("gave up after %v, want about 100ms", elapsed)
	}
}

func TestSOCKS5TunnelsToTargetByName(t *testing.T) {
	seen := make(chan string, 1)
	addr := startProxy(t, func(c net.Conn) {
		if err := fakeSOCKS5(c, "wangui", "s3cret"); err != nil {
			seen <- err.Error()
			return
		}
		seen <- "ok"
		io.Copy(c, c)
	})
	conn, err := mustRoute(t, "socks5://wangui:s3cret@"+addr).Dial(context.Background(), "school.example:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := <-seen; got != "ok" {
		t.Fatalf("socks5 server: %s", got)
	}
	assertEcho(t, conn)
}

// fakeSOCKS5 plays the server side of a username/password SOCKS5 handshake
// that must ask for school.example:443 by name.
func fakeSOCKS5(c net.Conn, user, pass string) error {
	buf := make([]byte, 256)
	read := func(n int) ([]byte, error) {
		_, err := io.ReadFull(c, buf[:n])
		return buf[:n], err
	}
	head, err := read(2)
	if err != nil || head[0] != socksVersion {
		return fmt.Errorf("bad greeting %v %v", head, err)
	}
	methods, err := read(int(head[1]))
	if err != nil || !strings.Contains(string(methods), string([]byte{socksUserPass})) {
		return fmt.Errorf("client did not offer username/password: %v", methods)
	}
	c.Write([]byte{socksVersion, socksUserPass})
	if head, err = read(2); err != nil || head[0] != 1 {
		return fmt.Errorf("bad auth header %v %v", head, err)
	}
	gotUser, _ := read(int(head[1]))
	gotUser = append([]byte(nil), gotUser...)
	n, _ := read(1)
	gotPass, _ := read(int(n[0]))
	if string(gotUser) != user || string(gotPass) != pass {
		c.Write([]byte{1, 1})
		return errors.New("wrong credentials")
	}
	c.Write([]byte{1, 0})
	if head, err = read(4); err != nil || head[1] != socksConnect || head[3] != socksAtypDomain {
		return fmt.Errorf("bad connect request %v %v", head, err)
	}
	n, _ = read(1)
	host, _ := read(int(n[0]))
	hostText := string(host)
	port, _ := read(2)
	if hostText != "school.example" || int(port[0])<<8|int(port[1]) != 443 {
		return fmt.Errorf("asked for %s:%d", hostText, int(port[0])<<8|int(port[1]))
	}
	_, err = c.Write([]byte{socksVersion, 0, 0, socksAtypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}
