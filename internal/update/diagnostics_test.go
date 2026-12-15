package update

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDiagnosticCandidates(t *testing.T) {
	for raw, want := range map[string]string{
		"127.0.0.1:7890":                      "http://127.0.0.1:7890",
		"socks5://localhost:1080":             "socks5://127.0.0.1:1080",
		"http://[::1]:7890":                   "http://[::1]:7890",
		"http://user:password@127.0.0.1:7890": "",
		"http://127.0.0.1:7890/path?secret=1": "",
		"http://example.com:1080":             "",
		"https://192.168.0.1:7890":            "",
		"file:///secret":                      "",
		"127.0.0.1:90000":                     "",
	} {
		if got := localProxy(raw); got != want {
			t.Errorf("got %q want %q", got, want)
		}
	}
}

func TestDiagnosticFailureRedaction(t *testing.T) {
	for err, want := range map[error]string{
		&net.DNSError{Name: "secret.example"}:           "dns",
		x509.UnknownAuthorityError{}:                    "tls",
		context.DeadlineExceeded:                        "timeout",
		errors.New("proxyconnect tcp: private details"): "proxy",
		errors.New("secret key"):                        "connection",
	} {
		resp := checkEndpoint(context.Background(), &http.Client{Transport: assetTransport(func(*http.Request) (*http.Response, error) { return nil, err })}, "https://test.invalid/file?token=secret")
		b, _ := json.Marshal(resp)
		if resp.Failure != want || strings.Contains(string(b), "secret") {
			t.Errorf("got %s want %s", b, want)
		}
	}
}

func TestDiagnosticResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/busy":
			w.WriteHeader(429)
		case "/empty":
		case "/redirect":
			http.Redirect(w, r, "/ok", 302)
		default:
			w.Write([]byte(strings.Repeat("x", 2048)))
		}
	}))
	defer srv.Close()
	row := checkRoute(context.Background(), "direct", []string{srv.URL + "/busy", srv.URL + "/empty", srv.URL + "/ok", srv.URL + "/redirect"})
	if n, _ := row.score(); n != 1 {
		t.Fatalf("wrong result: %+v", row)
	}
	for i, want := range []string{"HTTP 429", "short", "", "HTTP 302"} {
		if row.Results[i].Failure != want {
			t.Errorf("endpoint %d: %+v", i, row.Results[i])
		}
	}
}
