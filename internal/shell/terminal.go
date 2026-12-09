package shell

import (
	"bytes"
	"io"
)

// resetSequence undoes what a full-screen program in the worker may have switched on in
// the pane's terminal. When the worker is deleted the program never gets to undo it, and
// the pane keeps reporting mouse moves and encoding keys for a program that is gone.
const resetSequence = "" +
	"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l" + // mouse reporting
	"\x1b[?1004l\x1b[?2031l" + // focus and color scheme reports
	"\x1b[?2004l" + // bracketed paste
	"\x1b[?1049l" + // alternate screen
	"\x1b[<99u\x1b[=0;1u" + // kitty keyboard protocol: pop every level, clear the flags
	"\x1b[>4;0m" + // xterm modifyOtherKeys
	"\x1b[?1l\x1b>" + // cursor and keypad application modes
	"\x1b[r\x1b[0m\x1b[?25h" + // scroll region, text attributes, cursor
	"\x1b]7501;state=clear\x1b\\" // a dead program's OSC 7501 status

func resetTerminal(w io.Writer) {
	_, _ = io.WriteString(w, resetSequence+"\r\n")
}

// keyAction classifies input typed while the pane waits to resume.
type keyAction int

const (
	keyIgnore keyAction = iota
	keyEnter
	keyEOF
)

// classifyKey accepts Enter however the terminal encodes it: CR or LF, or CSI 13 u if the
// kitty keyboard protocol is still on. Ctrl-D closes the pane.
func classifyKey(chunk []byte) keyAction {
	switch {
	case bytes.ContainsAny(chunk, "\r\n"), bytes.Contains(chunk, []byte("\x1b[13u")), bytes.Contains(chunk, []byte("\x1b[13;")):
		return keyEnter
	case bytes.IndexByte(chunk, 0x04) >= 0:
		return keyEOF
	}
	return keyIgnore
}
