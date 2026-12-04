package tree

// LostSlices returns the numbers (counting from 0) of l's lost slices: those
// whose every location is lost. A file with a lost slice is damaged.
func (l Layout) LostSlices() []int {
	var lost []int
	for i, s := range l.Slices {
		gone := true
		for _, loc := range s.Locations {
			gone = gone && loc.Lost
		}
		if gone {
			lost = append(lost, i)
		}
	}
	return lost
}
