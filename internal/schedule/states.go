package schedule

// WorkerState is what the scheduler knows about a Worker now, for metrics.
type WorkerState struct {
	// UploadedToday is what counts toward the Worker's daily cap today:
	// the bytes of the upload parts of the slices it finished uploading.
	UploadedToday int64
}

// States returns what the scheduler knows about each Worker it has seen,
// by Worker ID.
func (s *Scheduler) States() map[int64]WorkerState {
	today := s.today()
	s.mu.Lock()
	defer s.mu.Unlock()
	states := make(map[int64]WorkerState, len(s.state))
	for id, st := range s.state {
		var ws WorkerState
		if st.day.Equal(today) {
			ws.UploadedToday = st.uploaded
		}
		states[id] = ws
	}
	return states
}
