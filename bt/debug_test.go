package bt

import "testing"

func TestDebugBlocks(t *testing.T) {
	tr, err := NewTranslator()
	if err != nil {
		t.Fatal(err)
	}
	for _, seq := range [][]uint32{
		{0xb9400300},             // ldr w0, [x24]
		{0x7101935f},             // cmp w26, #0x64
		{0x7101935f, 0x54000c40}, // cmp; b.eq
		{0x2a0003e0},             // mov w0, w0
	} {
		fetch := func(pc uint64) (uint32, bool) {
			i := int(pc / 4)
			if i < len(seq) {
				return seq[i], true
			}
			return 0, false
		}
		if _, err := tr.Translate(fetch, 0); err != nil {
			t.Errorf("%x: %v", seq, err)
		}
	}
}
