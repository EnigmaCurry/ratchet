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
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns what has been written so far.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
