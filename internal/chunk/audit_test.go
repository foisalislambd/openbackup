package chunk

import (
	"bytes"
	"io"
	"testing"
)

// zeroReader returns (0, nil) a few times before serving data, which the
// io.Reader contract permits. The chunker must not treat it as EOF.
type zeroReader struct {
	r     io.Reader
	zeros int
}

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.zeros > 0 {
		z.zeros--
		return 0, nil
	}
	return z.r.Read(p)
}

func TestChunkerSurvivesEmptyReads(t *testing.T) {
	data := bytes.Repeat([]byte("empty reads must not truncate "), 5000)
	cfg := Config{Min: 1024, Avg: 4096, Max: 16384}
	c, err := NewChunker(&zeroReader{r: bytes.NewReader(data), zeros: 5}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	for {
		ch, err := c.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ch.Data...)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes, want %d", len(got), len(data))
	}
}

func TestChunkerRejectsNilReaderAndHugeMax(t *testing.T) {
	if _, err := NewChunker(nil, DefaultConfig()); err == nil {
		t.Fatal("nil reader must be rejected")
	}
	cfg := Config{Min: 1 << 20, Avg: 2 << 20, Max: 1 << 40}
	if err := cfg.Normalize(); err == nil {
		t.Fatal("unbounded Max must be rejected")
	}
	if err := Split([]byte("abc"), DefaultConfig(), nil); err == nil {
		t.Fatal("nil Split callback must be rejected")
	}
}
