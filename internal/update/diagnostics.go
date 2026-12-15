package update

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/netproxy"
	"github.com/yetone/magpie/internal/settings"
)

// NetworkCheck carries no raw errors, redirect URLs, settings or credentials.
type NetworkCheck struct {
	Route   string          `json:"route"`
	Results []EndpointCheck `json:"results"`
}

type EndpointCheck struct {
	Host    string `json:"host"`
	Millis  int64  `json:"ms"`
	Failure string `json:"failure,omitempty"`
}

func checkFailure(err error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var n net.Error
	switch {
	case errors.As(err, &dns):
		return "dns"
	case errors.As(err, &cert) || errors.As(err, &authority):
		return "tls"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &n) && n.Timeout():
		return "timeout"
	case strings.Contains(err.Error(), "tls:"):
		return "tls"
	case strings.Contains(err.Error(), "proxyconnect") || strings.Contains(err.Error(), "SOCKS"):
		return "proxy"
	}
	return "connection"
}

func checkEndpoint(ctx context.Context, c *http.Client, raw string) EndpointCheck {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return EndpointCheck{Failure: "connection"}
	}
	out := EndpointCheck{Host: req.URL.Hostname()}
	start := time.Now()
	res, err := c.Do(req)
	if err == nil {
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			out.Failure = "HTTP " + strconv.Itoa(res.StatusCode)
		} else {
			// Check that a response actually starts, not just headers.
			_, err = io.CopyN(io.Discard, res.Body, 1024)
			if err == io.EOF {
				out.Failure = "short"
				err = nil
			}
		}
	}
	if err != nil {
		out.Failure = checkFailure(err)
	}
	out.Millis = max(1, time.Since(start).Milliseconds())
	return out
}

func localProxy(raw string) string {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return ""
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return ""
	}
	host := u.Hostname()
	if host == "localhost" {
		host = "127.0.0.1"
	}
	if !net.ParseIP(host).IsLoopback() {
		return ""
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return ""
	}
	return u.Scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func checkRoute(ctx context.Context, route string, targets []string) NetworkCheck {
	c := *client
	c.Timeout = 5 * time.Second
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if route != "current" {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		netproxy.TrustEnvRoots(tr)
		if route != "direct" {
			u, _ := url.Parse(route)
			tr.Proxy = http.ProxyURL(u)
		}
		c.Transport = tr
		defer tr.CloseIdleConnections()
	}
	row := NetworkCheck{Route: route, Results: make([]EndpointCheck, len(targets))}
	var wg sync.WaitGroup
	for i, raw := range targets {
		wg.Go(func() { row.Results[i] = checkEndpoint(ctx, &c, raw) })
	}
	wg.Wait()
	return row
}

func (r NetworkCheck) score() (int, int64) {
	var n int
	var ms int64
	for _, result := range r.Results {
		if result.Failure == "" {
			n++
			ms += result.Millis
		}
	}
	return n, ms
}

// Diagnose runs only on a desktop user's click. No address comes from
// the request. Respect the configured update source even in diagnostics.
func Diagnose(ctx context.Context) []NetworkCheck {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	targets := []string{}
	source := Source()
	if source != settings.UpdateSourceGitHub {
		targets = append(targets, Site+"/api/latest")
	}
	if source != settings.UpdateSourceSite {
		targets = append(targets, "https://github.com/"+releaseRepo+"/releases", "https://api.github.com/repos/"+releaseRepo)
	}
	sys := netproxy.System()
	s := settings.Shared()
	candidates := []string{sys.URL, sys.HTTP, sys.SOCKS, netproxy.Resolve(s.UpdateProxy), netproxy.Resolve(s.Proxy),
		"http://127.0.0.1:7890", "http://127.0.0.1:7897", "http://127.0.0.1:10809", "socks5://127.0.0.1:10808", "socks5://127.0.0.1:1080"}
	routes := []string{"current", "direct"}
	for _, raw := range candidates {
		if route := localProxy(raw); route != "" && !slices.Contains(routes, route) {
			routes = append(routes, route)
		}
	}
	rows := make([]NetworkCheck, len(routes))
	var wg sync.WaitGroup
	for i, route := range routes {
		wg.Go(func() {
			if i >= 2 {
				u, _ := url.Parse(route)
				d := net.Dialer{Timeout: 450 * time.Millisecond}
				conn, err := d.DialContext(ctx, "tcp", u.Host)
				if err != nil {
					return
				}
				conn.Close()
			}
			rows[i] = checkRoute(ctx, route, targets)
		})
	}
	wg.Wait()
	rows = slices.DeleteFunc(rows, func(r NetworkCheck) bool { return r.Route == "" })
	slices.SortStableFunc(rows, func(a, b NetworkCheck) int {
		an, am := a.score()
		bn, bm := b.score()
		if an != bn {
			return bn - an
		}
		return int(am - bm)
	})
	return rows
}
