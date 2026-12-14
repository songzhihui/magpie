package gui

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/update"
)

func TestCancelPausedUpdateReturnsToFound(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/asset" {
			w.Write([]byte("prefix"))
			w.(http.Flusher).Flush()
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		json.NewEncoder(w).Encode(update.Release{Version: "0.1.11", Assets: map[string]update.Asset{
			update.BinaryAsset(): {URL: "http://" + r.Host + "/asset", Size: 11, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("prefix-file")))},
		}})
	}))
	defer srv.Close()
	t.Setenv("MAGPIE_UPDATE_FEED", srv.URL)
	exe, err := update.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old, version := updates, Version
	defer func() { updates, Version = old, version }()
	u := &updater{exe: exe}
	u.self, _ = os.Stat(exe)
	updates, Version = u, "0.1.10"
	mux := http.NewServeMux()
	updateRoutes(mux, &quitCount{})
	if !u.begin() {
		t.Fatal("check not started")
	}
	done := make(chan struct{})
	go func() { defer close(done); u.run() }()
	defer func() { close(release); <-done }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("download never started")
	}
	j := u.json()
	if j.Transfer == nil {
		t.Fatalf("missing controls: %+v", j)
	}
	post := func(action string) updateJSON {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/update/transfer", strings.NewReader(fmt.Sprintf(`{"id":%d,"action":%q}`, j.Transfer.ID, action))))
		var out updateJSON
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("command failed: %s", rec.Body)
		}
		return out
	}
	if got := post("pause"); got.Transfer == nil || !got.Transfer.Paused || got.Speed != 0 {
		t.Fatalf("pause: %+v", got)
	}
	post("cancel")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not unblock pause")
	}
	if got := u.json(); got.State != "found" || got.Waiting || got.Updating || got.Transfer != nil || u.staged != "" {
		t.Fatalf("after cancel: %+v", got)
	}
}
