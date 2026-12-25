package bufpool

import "testing"

func TestDoublePutDoesNotAlias(t *testing.T) {
	Release()
	defer Release()
	buf := Get(64)
	Put(buf[:0])
	Put(buf[:0]) // double put must be refused
	a := Get(64)
	b := Get(64)
	if &a[0] == &b[0] {
		t.Fatal("two Gets alias the same buffer after a double Put")
	}
	Put(a[:0])
	Put(b[:0])
}
