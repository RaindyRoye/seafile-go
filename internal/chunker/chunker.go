package chunker

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
)

const readSize = 4096

// Block is one content-defined chunk produced while splitting a file.
type Block struct {
	Offset int64
	Size   int
	Sum    [20]byte // SHA1 of the block content == Seafile block id (hex)
	Data   []byte   // only valid inside the callback
}

// ID returns the 40-char hex block id.
func (b *Block) ID() string { return hex.EncodeToString(b.Sum[:]) }

// Result summarises a split.
type Result struct {
	Size     int64
	Blocks   int
	BlockIDs []string
	// FileSum is SHA1 over the concatenation of the block SHA1s: Seafile's
	// "seafile object" content, kept for compatibility checks.
	FileSum [20]byte
}

// Split cuts r into Seafile-compatible content-defined blocks.
//
// The byte stream is consumed once and never buffered beyond BlockMaxSize.
func Split(r io.Reader, fn func(Block) error) (Result, error) {
	var res Result
	bs := sha1.New()

	buf := make([]byte, BlockMaxSize)
	tail, cur := 0, 0
	eof := false
	rb := defaultRabin

	fill := func(need int) error {
		for need > 0 && !eof {
			rsize := need
			if tail+rsize > len(buf) {
				rsize = len(buf) - tail
			}
			if rsize <= 0 {
				return nil
			}
			n, err := r.Read(buf[tail : tail+rsize])
			tail += n
			need -= n
			if err == io.EOF {
				eof = true
				return nil
			}
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrNoProgress
			}
		}
		return nil
	}

	emit := func(n int) error {
		sum := sha1.Sum(buf[:n])
		var sb Block
		sb.Offset = res.Size
		sb.Size = n
		sb.Sum = sum
		sb.Data = buf[:n]
		if fn != nil {
			if err := fn(sb); err != nil {
				return err
			}
		}
		res.BlockIDs = append(res.BlockIDs, sb.ID())
		res.Blocks++
		bs.Write(sum[:])
		res.Size += int64(n)

		// keep the remainder for the next block
		copy(buf, buf[n:tail])
		tail -= n
		cur = 0
		return nil
	}

	for {
		if !eof && tail < BlockMinSize {
			if err := fill(BlockMinSize - tail + readSize); err != nil {
				return res, err
			}
		}

		// End of file: everything left (even if larger than BlockMaxSize
		// cannot happen, the buffer is BlockMaxSize) is the last block.
		if tail < BlockMinSize {
			if tail > 0 {
				if err := emit(tail); err != nil {
					return res, err
				}
			}
			break
		}

		if cur < BlockMinSize-1 {
			cur = BlockMinSize - 1
		}

		if cur >= tail {
			if eof {
				if err := emit(tail); err != nil {
					return res, err
				}
				break
			}
			if err := fill(readSize); err != nil {
				return res, err
			}
			if cur >= tail && eof {
				if err := emit(tail); err != nil {
					return res, err
				}
				break
			}
			continue
		}

		var fp uint32
		for cur < tail {
			if cur == BlockMinSize-1 {
				fp = rb.Checksum(buf[cur-WindowSize+1 : cur+1])
			} else {
				fp = rb.Roll(fp, buf[cur-WindowSize], buf[cur])
			}
			if (fp&blockMask) == (breakValue&blockMask) || cur+1 >= BlockMaxSize {
				if err := emit(cur + 1); err != nil {
					return res, err
				}
				break
			}
			cur++
		}
	}

	copy(res.FileSum[:], bs.Sum(nil))
	return res, nil
}

// SplitBytes is a convenience wrapper for in-memory content.
func SplitBytes(data []byte) (Result, [][]byte, error) {
	var blocks [][]byte
	res, err := Split(&bytesReader{data: data}, func(b Block) error {
		blocks = append(blocks, append([]byte(nil), b.Data...))
		return nil
	})
	return res, blocks, err
}

type bytesReader struct{ data []byte }

func (b *bytesReader) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

// ErrCorruptBlock is returned when stored block content does not hash to its id.
var ErrCorruptBlock = errors.New("chunker: block content does not match id")
