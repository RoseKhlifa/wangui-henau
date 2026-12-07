// Package egress decides how wangui opens TCP connections to the school API.
//
// The school publishes a campus-only IPv4 address next to a public IPv6 one,
// so depending on where wangui runs, a direct IPv4 connection, a direct IPv6
// connection or a proxy with IPv6 egress may be the only thing that works. A
// Dialer tries its routes in order: direct first (IPv4, then IPv6) and then
// each configured proxy. Every route gets a short head start; when it fails or
// stalls, the next one starts at once, so a dead route costs about a second
// instead of a full timeout. The route that last worked goes first for a while.
package egress

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"time"
)

const (
	// FamilyFallbackDelay is the head start IPv4 gets over IPv6 when dialing
	// directly. IPv6 starts earlier if IPv4 fails first.
	FamilyFallbackDelay = 300 * time.Millisecond
	// RouteFallbackDelay is the head start each route gets over the next one.
	// The next route starts earlier if the current one fails first.
	RouteFallbackDelay = time.Second
	// PreferTTL is how long the route that last worked keeps going first.
	PreferTTL = 10 * time.Minute
	// AttemptTimeout bounds each TCP connect and each proxy handshake.
	AttemptTimeout = 10 * time.Second
)

// Route is one way to open a TCP connection to an address.
type Route struct {
	// Name identifies the route in logs and errors. It never holds a password.
	Name string
	Dial func(ctx context.Context, addr string) (net.Conn, error)
}

// Dialer tries several Routes; see the package documentation.
type Dialer struct {
	routes     []Route
	routeDelay time.Duration
	preferTTL  time.Duration
	log        *slog.Logger
	now        func() time.Time

	mu        sync.Mutex
	preferred map[string]preference // by "host:port"
}

type preference struct {
	route int
	until time.Time
}

// New returns a Dialer that connects directly first and then through each
// proxy in order. log, which may be nil, records which route gets used.
func New(proxies []*url.URL, log *slog.Logger) (*Dialer, error) {
	routes := []Route{Direct()}
	for _, u := range proxies {
		r, err := ProxyRoute(u)
		if err != nil {
			return nil, err
		}
		routes = append(routes, r)
	}
	return newDialer(routes, log), nil
}

func newDialer(routes []Route, log *slog.Logger) *Dialer {
	return &Dialer{
		routes:     routes,
		routeDelay: RouteFallbackDelay,
		preferTTL:  PreferTTL,
		log:        log,
		now:        time.Now,
		preferred:  make(map[string]preference),
	}
}

// Routes returns the route names in configured order.
func (d *Dialer) Routes() []string {
	names := make([]string, len(d.routes))
	for i, r := range d.routes {
		names[i] = r.Name
	}
	return names
}

// DialContext connects to addr ("host:port") over the first route that works.
// It fits http.Transport.DialContext; network is ignored because every route
// speaks TCP.
func (d *Dialer) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	order := d.order(addr)
	attempts := make([]attempt, len(order))
	for i, idx := range order {
		r := d.routes[idx]
		attempts[i] = func(ctx context.Context) (net.Conn, error) {
			conn, err := r.Dial(ctx, addr)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", r.Name, err)
			}
			return conn, nil
		}
	}
	conn, winner, err := race(ctx, attempts, d.routeDelay)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", addr, err)
	}
	d.remember(addr, order[winner])
	return conn, nil
}

// order lists route indexes to try: the route that last worked first, while
// that memory is fresh, then the others in configured order.
func (d *Dialer) order(addr string) []int {
	d.mu.Lock()
	p, ok := d.preferred[addr]
	d.mu.Unlock()
	first := -1
	if ok && d.now().Before(p.until) {
		first = p.route
	}
	order := make([]int, 0, len(d.routes))
	if first >= 0 {
		order = append(order, first)
	}
	for i := range d.routes {
		if i != first {
			order = append(order, i)
		}
	}
	return order
}

func (d *Dialer) remember(addr string, route int) {
	d.mu.Lock()
	prev, seen := d.preferred[addr]
	d.preferred[addr] = preference{route: route, until: d.now().Add(d.preferTTL)}
	d.mu.Unlock()
	if d.log != nil && (!seen || prev.route != route) {
		d.log.Info("egress route selected", "addr", addr, "route", d.routes[route].Name)
	}
}

type (
	lookupFunc func(ctx context.Context, host string) ([]net.IPAddr, error)
	dialFunc   func(ctx context.Context, network, addr string) (net.Conn, error)
)

// Direct returns the route that dials the target itself: IPv4 first, then
// IPv6 after FamilyFallbackDelay or as soon as IPv4 fails.
func Direct() Route {
	d := &net.Dialer{Timeout: AttemptTimeout, KeepAlive: 30 * time.Second}
	return directRoute(net.DefaultResolver.LookupIPAddr, d.DialContext, FamilyFallbackDelay)
}

func directRoute(lookup lookupFunc, dial dialFunc, familyDelay time.Duration) Route {
	return Route{Name: "direct", Dial: func(ctx context.Context, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		var ips []net.IPAddr
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IPAddr{{IP: ip}}
		} else if ips, err = lookup(ctx, host); err != nil {
			return nil, err
		}
		var v4, v6 []string
		for _, ip := range ips {
			a := net.JoinHostPort(ip.String(), port)
			if ip.IP.To4() != nil {
				v4 = append(v4, a)
			} else {
				v6 = append(v6, a)
			}
		}
		var attempts []attempt
		if len(v4) > 0 {
			attempts = append(attempts, dialEach(dial, "tcp4", v4))
		}
		if len(v6) > 0 {
			attempts = append(attempts, dialEach(dial, "tcp6", v6))
		}
		if len(attempts) == 0 {
			return nil, fmt.Errorf("no IP addresses for %s", host)
		}
		conn, _, err := race(ctx, attempts, familyDelay)
		return conn, err
	}}
}

// dialEach tries addrs, all of one address family, one after another.
func dialEach(dial dialFunc, network string, addrs []string) attempt {
	return func(ctx context.Context) (net.Conn, error) {
		var errs joinedError
		for _, a := range addrs {
			conn, err := dial(ctx, network, a)
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errs
	}
}
