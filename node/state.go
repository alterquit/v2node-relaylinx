package node

import (
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
)

const (
	// A config that did not work is tried again when it changes. It is also
	// tried again by itself, because the cause can lie outside the panel: a
	// port held by another program, a certificate file that is not there yet.
	// The wait doubles from the first to the last value.
	firstRetry = time.Minute
	lastRetry  = 30 * time.Minute
	// lateRetry is the wait after a config that passed the check and still
	// did not start: every try of it interrupts the other nodes.
	lateRetry = time.Hour
)

// state is what is known about one node beyond what it runs: the panel's
// newer config, and why it does not run. The node's monitor and Nodes share
// it, and it outlives the controllers.
type state struct {
	name string // for the log; never holds the token

	mu   sync.Mutex
	next *panel.NodeInfo // newer than what runs
	hid  *panel.NodeInfo // next, while the panel's answers cannot be read
	no   refusal
	now  func() time.Time
}

// refusal is why the node does not run what the panel says.
type refusal struct {
	hash    string // the config's; "" if the panel gave none
	reason  string
	wait    time.Duration
	retryAt time.Time
	unread  bool // the panel's answer could not even be read
}

func newState(name string) *state { return &state{name: name, now: time.Now} }

// offer notes a config the monitor got from the panel. It reports whether to
// try it now: not when the same config was just refused.
func (s *state) offer(info *panel.NodeInfo) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = info
	return !s.waitingLocked(info.Hash)
}

// waiting reports whether this config was refused and is not due yet.
func (s *state) waiting(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitingLocked(hash)
}

func (s *state) waitingLocked(hash string) bool {
	return s.no.reason != "" && s.no.hash == hash && s.now().Before(s.no.retryAt)
}

// pending returns the newer config if it is due, or nil.
func (s *state) pending() *panel.NodeInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next == nil || s.waitingLocked(s.next.Hash) {
		return nil
	}
	return s.next
}

// open reports whether a newer config waits, due or not.
func (s *state) open() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next != nil
}

// hurry makes a refused config due now.
func (s *state) hurry() {
	s.mu.Lock()
	s.no.retryAt = time.Time{}
	s.mu.Unlock()
}

// refuse notes why a config cannot run and logs it once: the same reason for
// the same config is not repeated, however often it is tried.
func (s *state) refuse(r refusal, running bool) {
	s.mu.Lock()
	again := s.no.reason != "" && s.no.hash == r.hash
	known := again && s.no.reason == r.reason
	if r.wait == 0 {
		r.wait = firstRetry
		if again {
			r.wait = min(2*s.no.wait, lastRetry)
		}
	}
	r.retryAt = s.now().Add(r.wait)
	s.no = r
	if r.unread && s.next != nil {
		s.hid, s.next = s.next, nil
	}
	s.mu.Unlock()

	entry := log.WithField("node", s.name)
	then := "The node is NOT running. It starts by itself once this is corrected"
	if running {
		then = "The node keeps running with its last working config and takes the new one once this is corrected"
	}
	if known {
		entry.Debugf("Still refused: %s", r.reason)
		return
	}
	entry.Errorf("The config from the panel cannot be used: %s. %s", r.reason, then)
}

// unreachable notes that the panel could not be asked about a node that does
// not run. It is asked again on the next round.
func (s *state) unreachable(err error) {
	s.mu.Lock()
	known := s.no.hash == "" && s.no.reason == err.Error()
	s.no = refusal{reason: err.Error(), wait: firstRetry, retryAt: s.now()}
	s.mu.Unlock()
	if !known {
		log.WithField("node", s.name).Errorf("The panel gave no config or users: %v. The node is NOT running and is tried again every minute", err)
	}
}

// back notes that the panel's config is the running one (again).
func (s *state) back() {
	s.mu.Lock()
	was := s.no.reason != ""
	s.next, s.hid, s.no = nil, nil, refusal{}
	s.mu.Unlock()
	if was {
		log.WithField("node", s.name).Info("The panel's config is the running one again, nothing to change")
	}
}

// same notes that the panel's last readable config still stands. After an
// answer that could not be read, that is good news.
func (s *state) same() {
	s.mu.Lock()
	unread := s.no.unread
	if unread {
		s.no = refusal{}
		s.next, s.hid = s.hid, nil
	}
	s.mu.Unlock()
	if unread {
		log.WithField("node", s.name).Info("The panel's config can be read again")
	}
}

// started notes that the node runs this config now.
func (s *state) started(info *panel.NodeInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hid, s.no = nil, refusal{}
	if s.next != nil && s.next.Hash == info.Hash {
		s.next = nil // else a newer one came in meanwhile
	}
}
