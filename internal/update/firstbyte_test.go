package update

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yetone/magpie/internal/settings"
)

type waitingBody struct {
	ctx   context.Context
	delay time.Duration
	io.Reader
}

func (b *waitingBody) Read(p []byte) (int, error) {
	if b.delay > 0 {
		select {
		case <-time.After(b.delay):
			b.delay = 0
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
	}
	return b.Reader.Read(p)
}

func TestDownloadFirstByte(t *testing.T) {
	for _, tc := range []struct {
		name         string
		site, github time.Duration
		status       int
		want         time.Duration
	}{
		{"fast site", 1, 1, 200, 1},
		{"site sends headers only", 20, 1, 200, 4},
		{"site catches up", 4, 10, 200, 4},
		{"busy backup", 6, 1, 503, 6},
		{"empty backup", 6, 1, 200, 6},
		{"explicit mirror", 6, 1, 200, 6},
		{"site only", 6, 1, 200, 6},
		{"cancel both", 10, 10, 200, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "magpie.zip")
			if tc.name == "site only" {
				sourceFor(t, settings.UpdateSourceSite)
			}
			synctest.Test(t, func(t *testing.T) {
				old := client
				defer func() { client = old }()
				var asked atomic.Int32
				start := time.Now()
				var host string
				ctx := WithDownloadHost(context.Background(), func(h string) { host = h })
				if tc.name == "explicit mirror" {
					ctx = WithMirror(ctx, "https://mirror.invalid/")
				}
				if tc.name == "cancel both" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 4*time.Second)
					defer cancel()
				}
				client = &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
					delay, status, body := tc.site, 200, "release"
					if r.URL.Host == "backup.invalid" {
						asked.Add(1)
						if d := time.Since(start); d != 3*time.Second {
							t.Errorf("backup started at %s", d)
						}
						delay, status = tc.github, tc.status
						if tc.name == "empty backup" {
							body = ""
						}
					}
					return &http.Response{Request: r, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(&waitingBody{r.Context(), delay * time.Second, strings.NewReader(body)})}, nil
				})}
				a := Asset{URL: "https://site.invalid/file", GitHub: "https://backup.invalid/file", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("release")))}
				err := download(ctx, a, path)
				if (err != nil) != (tc.name == "cancel both") {
					t.Fatalf("download returned %v", err)
				}
				want := int32(1)
				if tc.site < 3 || tc.name == "explicit mirror" || tc.name == "site only" {
					want = 0
				}
				wantHost := "site.invalid"
				switch tc.name {
				case "site sends headers only":
					wantHost = "backup.invalid"
				case "cancel both":
					wantHost = ""
				}
				if host != wantHost {
					t.Fatalf("download host = %q, want %q", host, wantHost)
				}
				if d := time.Since(start); d != tc.want*time.Second || asked.Load() != want {
					t.Fatalf("finished in %v with %d backup requests, want %ds and %d", d, asked.Load(), int(tc.want), want)
				}
			})
		})
	}
}
