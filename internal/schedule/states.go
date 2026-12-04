package schedule

import "time"

// WorkerState is what the scheduler knows about a Worker now, for metrics.
type WorkerState struct {
	// Uploading is how many slices the Worker is uploading, Reading how
	// many read streams it serves.
	Uploading, Reading int
	// UploadedToday is what counts toward the Worker's daily cap today:
	// the bytes of the upload parts of the slices it finished uploading.
	UploadedToday int64
	// FloodedUntil is when the Worker's flood wait ends; in the past, or
	// zero, when it is not waiting.
	FloodedUntil time.Time
	// FloodWaits and PremiumFloodWaits count the FLOOD_WAITs and
	// FLOOD_PREMIUM_WAITs Telegram told the Worker since serve started;
	// one that comes while the Worker waits already does not count.
	FloodWaits, PremiumFloodWaits int64
}

// States returns what the scheduler knows about each Worker it has seen,
// by Worker ID.
func (s *Scheduler) States() map[int64]WorkerState {
	today := s.today()
	s.mu.Lock()
	defer s.mu.Unlock()
	states := make(map[int64]WorkerState, len(s.state))
	for id, st := range s.state {
		ws := WorkerState{
			Uploading:         st.uploading,
			Reading:           st.reading,
			FloodedUntil:      st.floodUntil,
			FloodWaits:        st.floodWaits,
			PremiumFloodWaits: st.premiumFloodWaits,
		}
		if st.day.Equal(today) {
			ws.UploadedToday = st.uploaded
		}
		states[id] = ws
	}
	return states
}
