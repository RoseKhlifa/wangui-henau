package api

import (
	"log/slog"
	"net/http"
	"sync/atomic"

	"wangui/internal/egress"
)

// EgressProxyEnv names the environment variable that lists egress proxies for
// school traffic; see ConfigureEgress.
const EgressProxyEnv = "WANGUI_EGRESS_PROXY"

// transport is shared by every Client so connections to the school get reused.
var transport atomic.Pointer[http.Transport]

func init() {
	d, _ := egress.New(nil, nil) // a direct-only dialer cannot fail to build
	transport.Store(newTransport(d))
}

// ConfigureEgress decides how Clients created afterwards reach the school:
// directly first (IPv4, then IPv6), then through each proxy in proxies, a
// comma-separated list of http:// or socks5:// URLs. Route changes are logged
// to log when it is non-nil. It returns the route names with passwords masked.
func ConfigureEgress(proxies string, log *slog.Logger) ([]string, error) {
	urls, err := egress.ParseProxies(proxies)
	if err != nil {
		return nil, err
	}
	d, err := egress.New(urls, log)
	if err != nil {
		return nil, err
	}
	transport.Store(newTransport(d))
	return d.Routes(), nil
}

func newTransport(d *egress.Dialer) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil // egress routes take the place of HTTP(S)_PROXY for school traffic
	t.DialContext = d.DialContext
	return t
}
