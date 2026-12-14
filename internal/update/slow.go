package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/yetone/magpie/internal/source"
)

var errFasterRoute = errors.New("the other download route was faster")

// slowBody gives a large download that keeps trickling past the stall
// timer one chance to resume elsewhere. Keep the first response open
// while sampling so even an unreachable alternative costs only 1.25s.
type slowBody struct {
	io.Reader
	control    *Transfer
	automatic  bool
	ctx        context.Context
	url        string
	size, done int64
	start      time.Time
	window     int64
}

func (b *slowBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil || b.url == "" {
		return n, err
	}
	b.done += int64(n)
	b.window += int64(n)
	manual := b.control != nil && b.control.State().Testing
	if manual {
		defer b.control.tested()
		elapsed := time.Since(b.start)
		if elapsed > 0 && b.size-b.done >= 256<<10 && b.faster(float64(b.window)/elapsed.Seconds()) {
			return n, errFasterRoute
		}
		return n, b.ctx.Err()
	}
	if !b.automatic {
		return n, nil
	}
	elapsed := time.Since(b.start)
	if elapsed < 15*time.Second || b.size-b.done < 4<<20 {
		return n, nil
	}
	slow := float64(b.window)/elapsed.Seconds() < 100*1024
	b.start, b.window = time.Now(), 0
	if slow {
		faster := b.faster(0)
		b.automatic = false
		if b.ctx.Err() != nil {
			return n, b.ctx.Err()
		}
		if faster {
			return n, errFasterRoute
		}
	}
	return n, nil
}

// A complete 256 KiB range in 1.25s (including redirects) beats twice
// the threshold. Never append sample data. The ordinary resume request
// and whole-file checksum remain the only path to installation.
func (b *slowBody) faster(current float64) bool {
	start := time.Now()
	const sample = 256 << 10
	ctx, cancel := context.WithTimeout(b.ctx, 1250*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url, nil)
	if err != nil {
		return false
	}
	end := b.done + sample - 1
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", b.done, end))
	res, err := source.Do(fileClient(), req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusPartialContent || res.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", b.done, end, b.size) {
		return false
	}
	_, err = io.CopyN(io.Discard, res.Body, sample)
	// A user can also ask while a download is fast. Require a
	// meaningful gain over the measured window, including setup time.
	return err == nil && ctx.Err() == nil && sample > 1.25*current*time.Since(start).Seconds()
}
