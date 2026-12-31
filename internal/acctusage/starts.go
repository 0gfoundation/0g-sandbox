package acctusage

import "sync"

// Starts knows the sandboxes whose start came in after the report under way went
// out, and that the runtime has taken or is being asked to take. The broker may
// have answered that report before it took on the start itself, so a stop in the
// answer is not meant for them. The zero value is ready for use.
type Starts struct {
	mu      sync.Mutex
	reports int
	since   map[string]int
}

// Began is called when a start comes in, for Sent.
func (s *Starts) Began() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reports
}

// Sent notes a start before the runtime gets it. When the runtime refuses it,
// refused takes the note back; a stop that was left out meanwhile comes again
// with the next answer.
func (s *Starts) Sent(sandboxID string, began int) (refused func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if began != s.reports {
		return func() {}
	}
	if s.since == nil {
		s.since = map[string]int{}
	}
	since := s.since
	since[sandboxID]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		since[sandboxID]--
	}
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
	if s.since[sandboxID] > 0 {
		return nil
	}
	return queueStop()
}
