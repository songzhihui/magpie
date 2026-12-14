package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yetone/magpie/internal/settings"
)

type pacedBody struct {
	io.Reader
	delay time.Duration
}

func (b pacedBody) Read(p []byte) (int, error) {
	time.Sleep(b.delay)
	return b.Reader.Read(p)
}

func TestDownloadSlowSite(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		delay                   time.Duration
		probeStatus             int
		wantProbes, wantResumes int
	}{
		{"faster alternate", time.Second, 206, 1, 1},
		{"ignores Range", time.Second, 200, 1, 0},
		{"busy", time.Second, 503, 1, 0},
		{"fast site", time.Millisecond, 206, 0, 0},
		{"slow GitHub", time.Second, 206, 1, 1},
		{"manual while fast", time.Millisecond, 206, 1, 0},
		{"manual while slow", time.Second, 206, 1, 1},
		{"timeout", time.Second, 0, 1, 0},
		{"cancel", time.Second, 0, 1, 0},
		{"mirror", time.Second, 206, 0, 0},
		{"site only", time.Second, 206, 0, 0},
		{"wrong offset", time.Second, 206, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "site only" {
				sourceFor(t, settings.UpdateSourceSite)
			}
			path := filepath.Join(t.TempDir(), "magpie.zip")
			body := bytes.Repeat([]byte("release"), 1<<20)
			size := len(body)
			a := Asset{URL: "https://site.invalid/file", GitHub: "https://alternate.invalid/file", Size: int64(size), SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				primary := "site.invalid"
				if tc.name == "slow GitHub" {
					a.URL, a.GitHub = Site+"/files/package", "https://github.com/owner/repo/releases/download/v1/package"
					recordRoute(historyPath(a), true, time.Now(), time.Second, 1<<20, false)
					primary = "github.com"
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.name == "mirror" {
					ctx = WithMirror(ctx, "https://mirror.invalid/")
				}
				if tc.name == "manual while fast" || tc.name == "manual while slow" {
					var c *Transfer
					ctx, c = WithTransfer(ctx)
					defer c.Close()
					tested := false
					ctx = WithProgress(ctx, func(done, total int64) {
						if done > 0 && !tested {
							tested = true
							if !c.Command(c.State().ID, "test") {
								t.Fatal("speed test refused")
							}
						}
					})
				}
				old := client
				defer func() { client = old }()
				probes, resumes := 0, 0
				client = &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
					resp := &http.Response{StatusCode: 200, Header: make(http.Header), ContentLength: int64(size)}
					if r.URL.Host == primary {
						resp.Body = io.NopCloser(pacedBody{bytes.NewReader(body), tc.delay})
						return resp, nil
					}
					rg := r.Header.Get("Range")
					var start, end int
					n, _ := fmt.Sscanf(rg, "bytes=%d-%d", &start, &end)
					if start <= 0 || start >= size {
						t.Fatalf("bad range %q", rg)
					}
					resp.StatusCode = 206
					if n == 2 {
						probes++
						if tc.name == "manual while fast" || tc.name == "manual while slow" {
							time.Sleep(500 * time.Millisecond)
						}
						if tc.name == "slow GitHub" && r.URL.Host != "usemagpie.ai" {
							t.Errorf("probed %s", r.URL.Host)
						}
						if tc.name == "cancel" {
							cancel()
						}
						if tc.probeStatus == 0 {
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						resp.StatusCode = tc.probeStatus
						if end-start+1 != 256<<10 {
							t.Fatalf("unexpected probe %q", rg)
						}
					} else {
						resumes++
						end = size - 1
					}
					resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
					if tc.name == "wrong offset" {
						resp.Header.Set("Content-Range", "bytes 0-99/100")
					}
					resp.ContentLength = int64(end - start + 1)
					resp.Body = io.NopCloser(bytes.NewReader(body[start : end+1]))
					return resp, nil
				})}
				err := download(ctx, a, path)
				if (err != nil) != (tc.name == "cancel") {
					t.Fatalf("download returned %v", err)
				}
				if probes != tc.wantProbes || resumes != tc.wantResumes {
					t.Fatalf("got %d probes and %d resumes, want %d and %d", probes, resumes, tc.wantProbes, tc.wantResumes)
				}
			})
		})
	}
}
