package egress

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

// attempt opens one connection; it must give up once ctx is done.
type attempt func(ctx context.Context) (net.Conn, error)

type raceResult struct {
	conn net.Conn
	err  error
	idx  int
}

// race starts attempts[0] at once and each later attempt when the one before
// it fails or after delay, whichever comes first. The first connection wins;
// the remaining attempts are cancelled and any connection they still produce
// is closed. It returns the index of the winner, or every attempt's error.
func race(ctx context.Context, attempts []attempt, delay time.Duration) (net.Conn, int, error) {
	if len(attempts) == 0 {
		return nil, -1, errors.New("nothing to dial")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan raceResult, len(attempts))
	started, running := 0, 0
	startNext := func() {
		i := started
		started++
		running++
		go func() {
			conn, err := attempts[i](ctx)
			results <- raceResult{conn: conn, err: err, idx: i}
		}()
	}
	startNext()
	timer := time.NewTimer(delay)
	defer timer.Stop()

	var errs joinedError
	for {
		select {
		case r := <-results:
			running--
			if r.err == nil {
				go closeLate(results, running)
				return r.conn, r.idx, nil
			}
			errs = append(errs, r.err)
			if started < len(attempts) {
				startNext()
				timer.Reset(delay)
			} else if running == 0 {
				return nil, -1, errs
			}
		case <-timer.C:
			if started < len(attempts) {
				startNext()
				timer.Reset(delay)
			}
		case <-ctx.Done():
			go closeLate(results, running)
			return nil, -1, append(errs, ctx.Err())
		}
	}
}

// closeLate waits for n attempts that were still running when the race ended
// and closes any connection they manage to open.
func closeLate(results <-chan raceResult, n int) {
	for ; n > 0; n-- {
		if r := <-results; r.conn != nil {
			r.conn.Close()
		}
	}
}

// joinedError reports several failed attempts on one log line.
type joinedError []error

func (e joinedError) Error() string {
	parts := make([]string, len(e))
	for i, err := range e {
		parts[i] = err.Error()
	}
	return strings.Join(parts, "; ")
}

func (e joinedError) Unwrap() []error { return e }
