package bt

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// TestCodeQuality reports how many host instructions the translator emits per
// guest instruction for hot benchmark code (qualityCorpus), as regions entered
// at each function's entry and loop heads. It measures nyanvm's IR and
// nyanjit's lowering together; it asserts nothing. NYANVM_QUALITY_LISTING=1
// prints the listings.
//
//	go test ./bt -run TestCodeQuality -v
func TestCodeQuality(t *testing.T) {
	if !Regions {
		t.Skip("regions disabled")
	}
	tr, err := NewTranslator()
	if err != nil {
		t.Fatal(err)
	}
	var host int
	tr.listing = func(start uint64, region bool, text string) {
		host = 0
		for _, line := range strings.Split(text, "\n") {
			if len(line) > 4 && line[4] == ' ' {
				host++
			}
		}
		if os.Getenv("NYANVM_QUALITY_LISTING") != "" {
			t.Logf("%#x:\n%s", start, text)
		}
	}
	totalGuest, totalHost := 0, 0
	for _, fn := range qualityCorpus {
		fn := fn
		fetch := func(pc uint64) (uint32, bool) {
			if pc < fn.base || pc >= fn.base+4*uint64(len(fn.words)) || pc&3 != 0 {
				return 0, false
			}
			return fn.words[(pc-fn.base)/4], true
		}
		// Entries: the function and every backward branch target.
		entries := map[uint64]bool{fn.base: true}
		for i, w := range fn.words {
			pc := fn.base + 4*uint64(i)
			for _, s := range scanBlock(fetch, pc).succs {
				if s <= pc && s >= fn.base {
					entries[s] = true
				}
			}
			_ = w
		}
		var list []uint64
		for e := range entries {
			list = append(list, e)
		}
		sort.Slice(list, func(i, j int) bool { return list[i] < list[j] })
		for _, e := range list {
			host = 0
			blk, err := tr.translateRegion(fetch, e, nil)
			if err != nil || blk == nil {
				continue
			}
			guest := 0
			for _, cr := range blk.guest {
				guest += len(cr.words)
			}
			totalGuest += guest
			totalHost += host
			t.Logf("%-18s %#x  guest %4d  host %5d  %5.2f host/guest", fn.name, e, guest, host, float64(host)/float64(guest))
		}
	}
	if totalGuest > 0 {
		t.Logf("%-18s %8s guest %4d  host %5d  %5.2f host/guest", "TOTAL", "", totalGuest, totalHost, float64(totalHost)/float64(totalGuest))
	}
	fmt.Fprint(os.Stdout, "")
}
