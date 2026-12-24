package acctusage

import "sync"

// Starts knows the sandboxes whose start this provider took on after the report
// under way went out. The broker may have answered that report before it took on
// the start itself, so a stop in the answer is not meant for them. The zero
// value is ready for use.
type Starts struct {
	mu      sync.Mutex
	reports int
	since   map[string]bool
}

// Began is called when a start comes in, for Took.
func (s *Starts) Began() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reports
}

// Took notes a start that the runtime did not refuse and has the stop taken back
// that waits for its sandbox. An answer that comes in meanwhile waits for both.
func (s *Starts) Took(sandboxID string, began int, dropStop func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if began == s.reports {
		if s.since == nil {
			s.since = map[string]bool{}
		}
		s.since[sandboxID] = true
	}
	dropStop()
}

func (s *Starts) reportGoesOut() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports++
	s.since = nil
}

// answered queues a stop out of a report's answer.
func (s *Starts) answered(sandboxID string, queueStop func() error) error {
	if s == nil {
		return queueStop()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.since[sandboxID] {
		return nil
	}
	return queueStop()
}
