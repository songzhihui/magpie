package update

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/source"
)

type startedBody struct {
	io.Reader
	io.Closer
}

// firstByte gives the site three seconds alone. A redirect or headers
// followed by silence don't win. Only the caller writes the winning body.
// The caller cancels req's context when it finishes reading the file.
func firstByte(req *http.Request, alternate string) (*http.Response, bool, error) {
	type result struct {
		res    *http.Response
		err    error
		backup bool
	}
	ctx := req.Context()
	results := make(chan result)
	var workers sync.WaitGroup
	defer workers.Wait()
	start := func(r *http.Request, backup bool) context.CancelFunc {
		child, cancel := context.WithCancel(ctx)
		workers.Go(func() {
			res, err := source.Do(fileClient(), r.WithContext(child))
			if err == nil && res.StatusCode == http.StatusOK {
				reader := bufio.NewReader(res.Body)
				if _, err = reader.Peek(1); err != nil {
					res.Body.Close()
					res = nil
					if err == io.EOF {
						err = io.ErrUnexpectedEOF
					}
				} else {
					res.Body = startedBody{reader, res.Body}
				}
			}
			select {
			case results <- result{res, err, backup}:
			case <-child.Done():
				if res != nil {
					res.Body.Close()
				}
			}
		})
		return cancel
	}
	stopSite := start(req, false)
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case r := <-results:
		return r.res, false, r.err
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-timer.C:
	}
	other, err := http.NewRequestWithContext(ctx, http.MethodGet, alternate, nil)
	if err != nil {
		select {
		case r := <-results:
			return r.res, false, r.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	stopBackup := start(other, true)
	var site result
	for range 2 {
		select {
		case <-ctx.Done():
			if site.res != nil {
				site.res.Body.Close()
			}
			return nil, false, ctx.Err()
		case r := <-results:
			if r.err == nil && r.res.StatusCode == http.StatusOK {
				if r.backup {
					stopSite()
					if site.res != nil {
						site.res.Body.Close()
					}
				} else {
					stopBackup()
				}
				return r.res, r.backup, nil
			}
			// A failed backup never displaces the site's response or error.
			if !r.backup {
				site = r
			} else if r.res != nil {
				r.res.Body.Close()
			}
		}
	}
	return site.res, false, site.err
}
