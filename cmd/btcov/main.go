// Command btcov reports which instructions in an arm64 ELF's executable
// sections the translator does not handle, most frequent first.
//
//	btcov [-n 40] binary...
package main

import (
	"bufio"
	"bytes"
	"debug/elf"
	"os/exec"
	"strconv"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"golang.org/x/arch/arm64/arm64asm"

	"github.com/nyanjit/nyanvm/bt"
)

func main() {
	n := flag.Int("n", 40, "mnemonics to list")
	useObjdump := flag.Bool("objdump", true, "name words arm64asm cannot decode with objdump's disassembly")
	flag.Parse()
	counts := map[string]int{}
	examples := map[string]string{}
	total, unsupported := 0, 0
	for _, path := range flag.Args() {
		var od map[uint64]string
		if *useObjdump {
			od = objdump(path)
		}
		f, err := elf.Open(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, s := range f.Sections {
			if s.Flags&elf.SHF_EXECINSTR == 0 || s.Type != elf.SHT_PROGBITS {
				continue
			}
			data, err := s.Data()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			for off := 0; off+4 <= len(data); off += 4 {
				insn := binary.LittleEndian.Uint32(data[off:])
				total++
				if bt.Supported(insn, s.Addr+uint64(off)) {
					continue
				}
				unsupported++
				name, text := "?", ""
				if inst, err := arm64asm.Decode(data[off : off+4]); err == nil {
					name, text = strings.ToLower(inst.Op.String()), arm64asm.GNUSyntax(inst)
				} else if t, ok := od[s.Addr+uint64(off)]; ok {
					name, text = strings.Fields(t)[0], t
				}
				if _, ok := examples[name]; !ok && text != "" {
					examples[name] = fmt.Sprintf("%08x %s", insn, text)
				}
				counts[name]++
			}
		}
		f.Close()
	}
	names := make([]string, 0, len(counts))
	for k := range counts {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool { return counts[names[i]] > counts[names[j]] })
	fmt.Printf("%d of %d words unsupported (%.1f%%), %d mnemonics\n", unsupported, total, 100*float64(unsupported)/float64(total), len(names))
	for i, k := range names {
		if i == *n {
			break
		}
		fmt.Printf("%7d  %-10s %s\n", counts[k], k, examples[k])
	}
}

// objdump maps addresses to disassembly text; data words show as .inst or
// udf and are left out.
func objdump(path string) map[uint64]string {
	out, err := exec.Command("objdump", "-d", "--no-show-raw-insn", path).Output()
	if err != nil {
		return nil
	}
	m := map[uint64]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		colon := strings.IndexByte(line, ':')
		if colon < 0 || !strings.HasPrefix(line, " ") {
			continue
		}
		addr, err := strconv.ParseUint(strings.TrimSpace(line[:colon]), 16, 64)
		if err != nil {
			continue
		}
		text := strings.TrimSpace(line[colon+1:])
		if i := strings.Index(text, "//"); i >= 0 {
			text = strings.TrimSpace(text[:i])
		}
		if text == "" || strings.HasPrefix(text, ".inst") || strings.HasPrefix(text, "udf") || strings.HasPrefix(text, "...") {
			continue
		}
		m[addr] = text
	}
	return m
}
