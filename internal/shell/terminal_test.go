package shell

import "testing"

func TestClassifyKey(t *testing.T) {
	for in, want := range map[string]keyAction{
		"\r":               keyEnter,
		"\n":               keyEnter,
		"\x1b[13u":         keyEnter,
		"\x1b[13;1u":       keyEnter,
		"\x1b[<35;13;49M":  keyIgnore,
		"\x1b[<65;28;49M":  keyIgnore,
		"a":                keyIgnore,
		"\x04":             keyEOF,
		"\x1b[<35;1;46M\r": keyEnter,
	} {
		if got := classifyKey([]byte(in)); got != want {
			t.Errorf("classifyKey(%q) = %v, want %v", in, got, want)
		}
	}
}
