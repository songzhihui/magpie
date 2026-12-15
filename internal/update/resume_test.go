package update

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/proc"
)

// The first process dies in a progress callback, with both the file and
// the OS lock open. The second uses a different URL for the same bytes.
func TestResumeAcrossProcesses(t *testing.T) {
	const child = "MAGPIE_TEST_RESUME_CACHE"
	body := bytes.Repeat([]byte("release payload"), 1<<17)
	if root := os.Getenv(child); root != "" {
		t.Setenv("XDG_CACHE_HOME", root)
		client = &http.Client{Transport: assetTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
		})}
		ctx := WithProgress(context.Background(), func(done, total int64) {
			if done >= 256<<10 {
				os.Exit(23)
			}
		})
		if err := download(ctx, asset("https://old.invalid/file", body), filepath.Join(root, "app.new")); err != nil {
			t.Fatal(err)
		}
		t.Fatal("did not interrupt")
	}
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", root)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := proc.Command(self, "-test.run=^TestResumeAcrossProcesses$")
	cmd.Env = append(os.Environ(), child+"="+root)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 23 {
		t.Fatalf("child: %v %s", err, out)
	}
	dst := filepath.Join(t.TempDir(), "app.new")
	part := filepath.Join(resumeDir(dst), "download.part")
	fi, err := os.Stat(part)
	if err != nil || fi.Size() <= 0 || fi.Size() >= int64(len(body)) {
		t.Fatalf("prefix: %v %v", fi, err)
	}
	srv, ranges := releaseHost(t, body, nil)
	if err := download(context.Background(), asset(srv.URL, body), dst); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ranges(), []string{fmt.Sprintf("bytes=%d-", fi.Size())}) {
		t.Fatalf("requested %q", ranges())
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, body) {
		t.Fatal("wrong installed bytes")
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatal("left cached bytes")
	}
}

func TestResumeRejectsStaleOrDamagedPrefix(t *testing.T) {
	body := bytes.Repeat([]byte("A"), 2<<20)
	for _, mode := range []string{"expired", "changed", "corrupt", "cancel", "ignored range"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			dst := filepath.Join(t.TempDir(), "app.new")
			dir := resumeDir(dst)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			part := filepath.Join(dir, "download.part")
			srv, ranges := releaseHost(t, body, func(w http.ResponseWriter) bool {
				if mode != "ignored range" {
					return false
				}
				w.Write(body)
				return true
			})
			a := asset(srv.URL, body)
			key := fmt.Sprintf("%s %d", a.SHA256, a.Size)
			if mode == "changed" {
				key = "older release"
			}
			if err := os.WriteFile(filepath.Join(dir, "identity"), []byte(key), 0600); err != nil {
				t.Fatal(err)
			}
			prefix := bytes.Clone(body[:4096])
			if mode == "corrupt" {
				prefix[0]++
			}
			if err := os.WriteFile(part, prefix, 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "expired" {
				old := time.Now().Add(-8 * 24 * time.Hour)
				if err := os.Chtimes(part, old, old); err != nil {
					t.Fatal(err)
				}
			}
			ctx, c := WithTransfer(context.Background())
			defer c.Close()
			if mode == "cancel" {
				ctx = WithProgress(ctx, func(done, total int64) { c.Command(c.State().ID, "cancel") })
			}
			err := download(ctx, a, dst)
			if mode == "cancel" {
				if err == nil || !c.Canceled() {
					t.Fatal("cancel not applied")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"bytes=4096-"}
				if mode == "corrupt" {
					want = append(want, "")
				}
				if mode == "expired" || mode == "changed" {
					want = []string{""}
				}
				if !slices.Equal(ranges(), want) {
					t.Fatalf("got %q want %q", ranges(), want)
				}
				if fileHash(dst) != a.SHA256 {
					t.Fatal("wrong checksum")
				}
			}
			if _, err := os.Stat(part); !os.IsNotExist(err) {
				t.Fatal("stale prefix")
			}
		})
	}
}
