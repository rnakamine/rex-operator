package shell

import (
	"bytes"
	"io"
)

// stdinPump reads the pane's input in one goroutine for the life of the shell. Each exec
// gets a reader that stops at the end of that exec, so a dead stream cannot swallow the
// keys typed after it, such as the Enter that resumes the session.
type stdinPump struct {
	ch chan []byte
}

func newStdinPump(r io.Reader) *stdinPump {
	p := &stdinPump{ch: make(chan []byte)}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				p.ch <- bytes.Clone(buf[:n])
			}
			if err != nil {
				close(p.ch)
				return
			}
		}
	}()
	return p
}

// reader returns input until done is closed.
func (p *stdinPump) reader(done <-chan struct{}) io.Reader {
	return &pumpReader{p: p, done: done}
}

type pumpReader struct {
	p    *stdinPump
	done <-chan struct{}
	rest []byte
}

func (r *pumpReader) Read(b []byte) (int, error) {
	if len(r.rest) == 0 {
		select {
		case chunk, ok := <-r.p.ch:
			if !ok {
				return 0, io.EOF
			}
			r.rest = chunk
		case <-r.done:
			return 0, io.EOF
		}
	}
	n := copy(b, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

// waitEnter blocks until Enter is typed and reports true, or false on Ctrl-D or end of input.
func (p *stdinPump) waitEnter() bool {
	for chunk := range p.ch {
		switch classifyKey(chunk) {
		case keyEnter:
			return true
		case keyEOF:
			return false
		}
	}
	return false
}
