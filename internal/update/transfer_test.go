package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestRouteHistory(t *testing.T) {
	f := filepath.Join(t.TempDir(), "cache", "routes.json")
	now := time.Now()
	recordRoute(f, false, now, time.Second, 1<<20, false)
	recordRoute(f, true, now, time.Second, 2<<20, false)
	h := readHistory(f)
	if !h.githubFirst(now) || h.githubFirst(now.Add(24*time.Hour)) || h.githubFirst(now.Add(-time.Minute)) {
		t.Fatal("wrong preference or expiry")
	}
	recordRoute(f, true, now, 0, 0, true)
	if readHistory(f).githubFirst(now) {
		t.Fatal("failed GitHub route still preferred")
	}
	if err := os.WriteFile(f, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if readHistory(f).githubFirst(now) {
		t.Fatal("corrupt cache changed route")
	}
}

type interruptBody struct {
	ctx    context.Context
	prefix []byte
}

func (b *interruptBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

// Hold the original response after its first bytes. Neither pause nor
// switch can complete by accident by reading the first file to EOF.
func TestTransferCommands(t *testing.T) {
	for _, op := range []string{"pause", "switch", "cancel", "cancel paused", "switch back"} {
		t.Run(op, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "magpie.zip")
			body := bytes.Repeat([]byte("magpie"), 100000)
			a := Asset{URL: Site + "/files/update", GitHub: "https://github.com/owner/repo/releases/download/v1/update", SHA256: fmt.Sprintf("%x", sha256.Sum256(body)), Size: int64(len(body))}
			first, second := "usemagpie.ai", "github.com"
			if op == "switch back" {
				recordRoute(historyPath(a), true, time.Now(), time.Second, 1<<20, false)
				first, second = second, first
			}
			if op == "pause" {
				second = first
			}
			old := client
			defer func() { client = old }()
			var requests atomic.Int32
			client = &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
				resp := &http.Response{Request: r, Header: make(http.Header), StatusCode: 200}
				if requests.Add(1) == 1 {
					if r.URL.Host != first {
						t.Errorf("first request went to %s, want %s", r.URL.Host, first)
					}
					resp.Body = io.NopCloser(&interruptBody{r.Context(), body[:1024]})
				} else {
					if r.URL.Host != second || r.Header.Get("Range") != "bytes=1024-" {
						t.Errorf("resumed at %s %s", r.URL.Host, r.Header.Get("Range"))
					}
					resp.StatusCode = 206
					resp.Header.Set("Content-Range", fmt.Sprintf("bytes 1024-%d/%d", len(body)-1, len(body)))
					resp.Body = io.NopCloser(bytes.NewReader(body[1024:]))
				}
				return resp, nil
			})}
			parent, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			ctx, c := WithTransfer(parent)
			defer c.Close()
			var id uint64
			paused := make(chan struct{})
			ctx = WithProgress(ctx, func(done, total int64) {
				if id != 0 || done != 1024 {
					return
				}
				id = c.State().ID
				if c.Command(id+1, "cancel") {
					t.Error("stale command accepted")
				}
				switch op {
				case "pause", "cancel paused":
					if !c.Command(id, "pause") || !c.State().Paused {
						t.Error("pause failed")
					}
					close(paused)
				case "cancel":
					if !c.Command(id, "cancel") {
						t.Error("cancel failed")
					}
				default:
					if !c.Command(id, "switch") {
						t.Error("switch failed")
					}
				}
			})
			result := make(chan error, 1)
			go func() { result <- download(ctx, a, path) }()
			if op == "pause" || op == "cancel paused" {
				select {
				case <-paused:
					cmd := "resume"
					if op == "cancel paused" {
						cmd = "cancel"
					}
					if !c.Command(id, cmd) {
						t.Errorf("%s rejected", cmd)
					}
				case <-parent.Done():
					t.Error("never paused")
				}
			}
			err := <-result
			if id == 0 || c.Command(id, "switch") {
				t.Fatal("wrong transfer lifetime")
			}
			if op == "cancel" || op == "cancel paused" {
				if !errors.Is(err, context.Canceled) || requests.Load() != 1 || !c.Canceled() {
					t.Fatalf("cancel: %v, requests %d", err, requests.Load())
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("canceled bytes left behind")
				}
				return
			}
			if err != nil || requests.Load() != 2 {
				t.Fatalf("download: %v, requests %d", err, requests.Load())
			}
		})
	}
}
