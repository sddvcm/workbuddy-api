package sanitize

import (
	"strings"
	"testing"
)

func TestMessagesRewritesDSHPathLead(t *testing.T) {
	withPrefix := string([]byte{0x54, 0x6f, 0x6b, 0x65, 0x6e, 0x73, 0x20, 0x70, 0x72, 0x65, 0x66, 0x69, 0x78, 0x65, 0x64, 0x20, 0x77, 0x69, 0x74, 0x68, 0x20, 0x40})
	byPrefix := string([]byte{0x54, 0x6f, 0x6b, 0x65, 0x6e, 0x73, 0x20, 0x70, 0x72, 0x65, 0x66, 0x69, 0x78, 0x65, 0x64, 0x20, 0x62, 0x79, 0x20, 0x40})
	in := []byte("{\"model\":\"deepseek-v4.1-flash\",\"messages\":[{\"role\":\"system\",\"content\":\"" + withPrefix + " are paths the user explicitly referenced.\"},{\"role\":\"user\",\"content\":\"hi\"}]}")
	out := string(Messages(in))
	if strings.Contains(out, withPrefix) || !strings.Contains(out, byPrefix) {
		t.Fatalf("DSH path lead not rewritten: %s", out)
	}
}

func TestMessagesNoChangeFastPath(t *testing.T) {
	in := []byte("{\"model\":\"deepseek-v4.1-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}")
	out := Messages(in)
	if string(out) != string(in) {
		t.Fatalf("clean input must pass through unchanged: %s", out)
	}
}
