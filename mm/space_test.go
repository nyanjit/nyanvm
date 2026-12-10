package mm

import "testing"

// TestRecycledTableIsClear checks that a recycled reservation's permission
// table reads as zero, whether recycling cleared the recorded ranges or,
// after too many of them, released the whole table.
func TestRecycledTableIsClear(t *testing.T) {
	for _, ranges := range []int{3, maxDirtyRanges + 5} {
		s, err := New()
		if err != nil {
			t.Fatal(err)
		}
		var pages []uint64
		for i := 0; i < ranges; i++ {
			start := uint64(i) * 16 * PageSize
			s.setPerm(start, start+3*PageSize, ProtRead|ProtWrite)
			pages = append(pages, start>>PageShift, start>>PageShift+2)
		}
		perm := &s.perm[0]
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		// Recycled reservations are reused last in, first out.
		s2, err := New()
		if err != nil {
			t.Fatal(err)
		}
		if &s2.perm[0] != perm {
			t.Skip("reservation not recycled")
		}
		for _, p := range pages {
			if s2.perm[p] != 0 {
				t.Fatalf("%d ranges: page %d permission %d after recycling", ranges, p, s2.perm[p])
			}
		}
		s2.Close()
	}
}
