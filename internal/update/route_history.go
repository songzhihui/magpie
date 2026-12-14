package update

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/appdir"
)

// Only the two official routes participate. Nothing read from disk can
// supply a URL. The API stays a fallback, never a speculative request.
type routeHistory struct {
	Site, GitHub routeSample
}

type routeSample struct {
	At             time.Time
	BytesPerSecond int64
	Failed         bool
}

func (s routeSample) fresh(now time.Time) bool {
	age := now.Sub(s.At)
	return age >= 0 && age < 24*time.Hour
}

func (h routeHistory) githubFirst(now time.Time) bool {
	g, s := h.GitHub, h.Site
	if !g.fresh(now) || g.Failed || g.BytesPerSecond <= 0 {
		return false
	}
	if !s.fresh(now) || s.Failed {
		return true
	}
	// Prefer the normal site when the difference is small.
	return float64(g.BytesPerSecond) > 1.25*float64(s.BytesPerSecond)
}

func historyPath(a Asset) string {
	if !strings.HasPrefix(a.URL, Site+"/") || !strings.HasPrefix(a.GitHub, "https://github.com/") {
		return ""
	}
	return filepath.Join(appdir.Cache(), "update-routes.json")
}

var historyMu sync.Mutex

func readHistory(path string) routeHistory {
	var h routeHistory
	if path != "" {
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &h) != nil {
			return routeHistory{}
		}
	}
	return h
}

// Samples count only bytes from this attempt, not an earlier prefix.
// A verified download is required before a route can become preferred.
func recordRoute(path string, github bool, now time.Time, elapsed time.Duration, size int64, failed bool) {
	if path == "" || (!failed && (size < 256<<10 || elapsed <= 0)) {
		return
	}
	historyMu.Lock()
	defer historyMu.Unlock()
	h := readHistory(path)
	s := &h.Site
	if github {
		s = &h.GitHub
	}
	if !failed {
		rate := int64(float64(size) / elapsed.Seconds())
		if s.fresh(now) && !s.Failed && s.BytesPerSecond > 0 {
			rate = rate/2 + s.BytesPerSecond/2
		}
		s.BytesPerSecond = rate
	}
	s.At, s.Failed = now, failed
	data, err := json.Marshal(h)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0700) != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), "routes-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if e := f.Close(); err == nil && e == nil {
		_ = os.Rename(f.Name(), path)
	}
}
