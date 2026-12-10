package bt

import (
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"golang.org/x/arch/arm64/arm64asm"
)

// TestScanELF lists the instructions in the executable sections of the ELF
// files named by SCAN (space separated) that the translator does not
// support, by mnemonic, most frequent first: a worklist for an image.
// Use -v to see it.
func TestScanELF(t *testing.T) {
	files := strings.Fields(os.Getenv("SCAN"))
	if len(files) == 0 {
		t.Skip()
	}
	count := map[string]int{}
	example := map[string]string{}
	for _, f := range files {
		ef, err := elf.Open(f)
		if err != nil {
			t.Log(err)
			continue
		}
		for _, s := range ef.Sections {
			if s.Flags&elf.SHF_EXECINSTR == 0 || s.Type != elf.SHT_PROGBITS {
				continue
			}
			data, _ := s.Data()
			for i := 0; i+4 <= len(data); i += 4 {
				insn := binary.LittleEndian.Uint32(data[i:])
				in, err := arm64asm.Decode(data[i : i+4])
				if err != nil {
					continue
				}
				if Supported(insn, s.Addr+uint64(i)) {
					continue
				}
				m := in.Op.String()
				count[m]++
				if _, ok := example[m]; !ok {
					example[m] = fmt.Sprintf("%08x %s (%s)", insn, in, f[strings.LastIndex(f, "/")+1:])
				}
			}
		}
		ef.Close()
	}
	var ms []string
	for m := range count {
		ms = append(ms, m)
	}
	sort.Slice(ms, func(i, j int) bool { return count[ms[i]] > count[ms[j]] })
	for _, m := range ms {
		fmt.Printf("%6d %-8s %s\n", count[m], m, example[m])
	}
}
