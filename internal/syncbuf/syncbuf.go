// Package syncbuf provides a byte buffer that is safe for concurrent use.
package syncbuf

import (
	"bytes"
	"sync"
)

// Buffer collects what is written to it and can be read at any time. Use it as
// exec.Cmd.Stderr when the text is read before cmd.Wait has returned: until
// then os/exec's copying goroutine may still be writing, which is a data race
// on a plain bytes.Buffer.
//
// The bytes.Buffer is deliberately not embedded: its ReadFrom would be promoted
// and io.Copy would use it, going around the lock.
type Buffer struct {
	// Max, if positive, is how many bytes are kept: the last ones written.
	// Set it before use.
	Max int

	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if drop := b.buf.Len() - b.Max; b.Max > 0 && drop > 0 {
		b.buf.Next(drop)
	}
	return n, err
}

// String returns what has been written so far.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
