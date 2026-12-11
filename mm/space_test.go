package mm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMapFDAtPageOffset(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "backing"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(3 * PageSize); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte{23}, PageSize); err != nil {
		t.Fatal(err)
	}
	space, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer space.Close()
	if err := space.MapFD(PageSize, 2*PageSize, ProtRead|ProtWrite, int(file.Fd()), PageSize, true); err != nil {
		t.Fatal(err)
	}
	if got := *(*byte)(space.Host(PageSize)); got != 23 {
		t.Fatalf("mapped byte = %d, want 23", got)
	}
	*(*byte)(space.Host(2 * PageSize)) = 42
	if err := space.Unmap(PageSize, PageSize); err != nil {
		t.Fatal(err)
	}
	if got := space.Perm(PageSize); got != 0 {
		t.Fatalf("unmapped page permission = %d", got)
	}
	if got := *(*byte)(space.Host(2 * PageSize)); got != 42 {
		t.Fatalf("adjacent mapped byte = %d, want 42", got)
	}
	var backing [1]byte
	if _, err := file.ReadAt(backing[:], 2*PageSize); err != nil {
		t.Fatal(err)
	}
	if backing[0] != 42 {
		t.Fatalf("backing file byte = %d, want 42", backing[0])
	}
}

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
