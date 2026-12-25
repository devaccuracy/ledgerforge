package audit

import (
	"net/http"
	"sync"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// maxVerifying bounds how many verifications run at once in one process. Each one reads a whole
// workspace and holds a database connection for all of it. The command line runs them one after
// the other and so never waits.
const (
	maxVerifying  = 2
	retryAfterSec = 10
)

// slots are the workspaces being verified.
type slots struct {
	sync.Mutex
	busy map[string]bool
}

func (s *slots) take(ws string) (release func(), err error) {
	s.Lock()
	defer s.Unlock()
	if s.busy[ws] || len(s.busy) >= maxVerifying {
		message := "this server is already running %d verifications; try again shortly"
		if s.busy[ws] {
			return nil, domain.E(http.StatusTooManyRequests, domain.CodeRateLimited, "this workspace is already being verified; try again shortly").
				With("retry_after_seconds", retryAfterSec)
		}
		return nil, domain.E(http.StatusTooManyRequests, domain.CodeRateLimited, message, len(s.busy)).With("retry_after_seconds", retryAfterSec)
	}
	if s.busy == nil {
		s.busy = map[string]bool{}
	}
	s.busy[ws] = true
	return func() {
		s.Lock()
		defer s.Unlock()
		delete(s.busy, ws)
	}, nil
}
