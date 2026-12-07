package api

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigureEgressRejectsBadProxyWithoutLeakingIt(t *testing.T) {
	t.Cleanup(func() { _, _ = ConfigureEgress("", nil) })
	_, err := ConfigureEgress("http://wangui:s3cret@[::1", nil)
	if err == nil {
		t.Fatal("want an error for a malformed proxy URL")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks the password: %v", err)
	}
}

func TestClientFallsBackToEgressProxy(t *testing.T) {
	school := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/user" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":200,"message":"ok","data":{"userName":"测试用户"}}`)
	}))
	defer school.Close()

	// Nothing listens here, so the direct route is refused at once.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := ln.Addr().String()
	ln.Close()

	// A CONNECT proxy that forwards tunnels for that address to the school.
	var tunnels atomic.Int32
	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Close()
	go func() {
		for {
			c, err := pl.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect || req.Host != unreachable {
					io.WriteString(c, "HTTP/1.1 403 Forbidden\r\n\r\n")
					return
				}
				up, err := net.Dial("tcp", school.Listener.Addr().String())
				if err != nil {
					io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				tunnels.Add(1)
				io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
				go io.Copy(up, br)
				io.Copy(c, up)
			}(c)
		}
	}()

	t.Cleanup(func() { _, _ = ConfigureEgress("", nil) })
	routes, err := ConfigureEgress("http://"+pl.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0] != "direct" || !strings.HasPrefix(routes[1], "proxy http://127.0.0.1:") {
		t.Fatalf("routes = %v", routes)
	}

	c := New("fictional.jwt.token")
	c.BaseURL = "http://" + unreachable + "/api"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u, err := c.GetUser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.UserName != "测试用户" {
		t.Fatalf("user = %+v", u)
	}
	if tunnels.Load() == 0 {
		t.Fatal("the request did not go through the egress proxy")
	}
}
