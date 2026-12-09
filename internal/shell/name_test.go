package shell

import (
	"strings"
	"testing"
)

func TestNameFor(t *testing.T) {
	const id = "01a25a25-b9db-7960-89f8-bc7265909547"
	for label, want := range map[string]string{
		"spike1":                 "spike1",
		"fix-login-bug":          "fix-login-bug",
		"My Work":                "my-work-65909547",
		"my_work":                "my-work-65909547",
		"日本語":                    "session-65909547",
		"-edge-":                 "edge-65909547",
		strings.Repeat("a", 70):  strings.Repeat("a", 49) + "-65909547",
		strings.Repeat("ab", 29): strings.Repeat("ab", 29),
	} {
		got := NameFor(label, id)
		if got != want {
			t.Errorf("NameFor(%q) = %q, want %q", label, got, want)
		}
		if len(got) > maxName {
			t.Errorf("NameFor(%q) is %d characters", label, len(got))
		}
	}
}
