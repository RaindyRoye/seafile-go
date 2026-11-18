package chunker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

type goldenFile struct {
	Cases []struct {
		Name   string   `json:"name"`
		Gen    string   `json:"gen"`
		Seed   uint64   `json:"seed"`
		Len    int      `json:"len"`
		Blocks [][2]int `json:"blocks"`
	} `json:"cases"`
}

func genData(kind string, seed uint64, n int) []byte {
	out := make([]byte, n)
	switch kind {
	case "zeros":
		return out
	case "lcg":
		x := seed
		for i := 0; i < n; i++ {
			x = x*6364136223846793005 + 1442695040888963407
			out[i] = byte(x >> 56)
		}
	case "pattern":
		for i := 0; i < n; i++ {
			out[i] = byte(((i/65536)*31 + i%65536) % 251)
		}
	}
	return out
}

// TestMatchesSeafileReference is the compatibility gate: the block boundaries
// must be identical to the original C implementation.
func TestMatchesSeafileReference(t *testing.T) {
	raw, err := os.ReadFile("testdata/cdc_golden.json")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var g goldenFile
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("parse golden: %v", err)
	}

	for _, c := range g.Cases {
		c := c
		t.Run(c.Name, func(t *testing.T) {
			data := genData(c.Gen, c.Seed, c.Len)
			var got [][2]int
			res, err := Split(&bytesReader{data: data}, func(b Block) error {
				got = append(got, [2]int{int(b.Offset), b.Size})
				return nil
			})
			if err != nil {
				t.Fatalf("split: %v", err)
			}
			if res.Size != int64(c.Len) {
				t.Fatalf("size = %d, want %d", res.Size, c.Len)
			}
			if len(got) != len(c.Blocks) {
				t.Fatalf("block count = %d, want %d\n got=%v\nwant=%v", len(got), len(c.Blocks), got, c.Blocks)
			}
			for i := range got {
				if got[i] != c.Blocks[i] {
					t.Fatalf("block %d = %v, want %v", i, got[i], c.Blocks[i])
				}
			}
		})
	}
}

func TestSplitReassembles(t *testing.T) {
	for _, n := range []int{0, 1, BlockMinSize - 1, BlockMinSize, BlockMinSize + 1, 6 << 20} {
		data := genData("lcg", 7, n)
		var parts [][]byte
		res, err := Split(&bytesReader{data: data}, func(b Block) error {
			parts = append(parts, append([]byte(nil), b.Data...))
			return nil
		})
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		var joined []byte
		for _, p := range parts {
			joined = append(joined, p...)
		}
		if !bytes.Equal(joined, data) {
			t.Fatalf("n=%d: reassembly mismatch", n)
		}
		if res.Size != int64(n) {
			t.Fatalf("n=%d: size=%d", n, res.Size)
		}
		if n > 0 && len(parts) == 0 {
			t.Fatalf("n=%d: no blocks", n)
		}
		for i, p := range parts {
			if len(p) > BlockMaxSize {
				t.Fatalf("n=%d block %d too big: %d", n, i, len(p))
			}
			if i != len(parts)-1 && len(p) < BlockMinSize {
				t.Fatalf("n=%d block %d too small: %d", n, i, len(p))
			}
		}
	}
}

func TestDeterministicAndDedup(t *testing.T) {
	data := genData("lcg", 9, 2<<20)
	r1, _, _ := SplitBytes(data)
	r2, _, _ := SplitBytes(data)
	if r1.FileSum != r2.FileSum || len(r1.BlockIDs) != len(r2.BlockIDs) {
		t.Fatalf("chunking is not deterministic")
	}
	for i := range r1.BlockIDs {
		if r1.BlockIDs[i] != r2.BlockIDs[i] {
			t.Fatalf("block id %d differs", i)
		}
	}
}

// TestRabinTableIndexBounds guards the borrowed table lookup: the C code
// indexes T[p>>shift] with a 256-entry table, so the index must stay < 256.
func TestRabinTableIndexBounds(t *testing.T) {
	r := defaultRabin
	data := genData("lcg", 11, 1<<20)
	var fp uint32
	maxIdx := uint64(0)
	for i := 0; i < len(data); i++ {
		if i == WindowSize-1 {
			fp = r.Checksum(data[:WindowSize])
		} else if i >= WindowSize {
			fp = r.Roll(fp, data[i-WindowSize], data[i])
		}
		if idx := r.testTableIndexMax(fp, data[i]); idx > maxIdx {
			maxIdx = idx
		}
	}
	if maxIdx > 255 {
		t.Fatalf("T index %d exceeds 255, table lookup would be out of range", maxIdx)
	}
	t.Logf("max T index observed: %d", maxIdx)
}

func BenchmarkSplit1MB(b *testing.B) {
	data := genData("lcg", 3, 1<<20)
	b.SetBytes(int64(len(data)))
	for i := 0; i < b.N; i++ {
		if _, _, err := SplitBytes(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSplit64MB(b *testing.B) {
	data := genData("lcg", 4, 64<<20)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Split(&bytesReader{data: data}, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func ExampleSplit() {
	data := []byte("seafile")
	res, _, _ := SplitBytes(data)
	fmt.Println(res.Blocks, res.Size)
	// Output: 1 7
}
