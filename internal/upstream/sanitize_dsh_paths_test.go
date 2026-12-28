package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

var (
	dshPathWithPrefix = string([]byte{0x54, 0x6f, 0x6b, 0x65, 0x6e, 0x73, 0x20, 0x70, 0x72, 0x65, 0x66, 0x69, 0x78, 0x65, 0x64, 0x20, 0x77, 0x69, 0x74, 0x68, 0x20, 0x40})
	dshPathByPrefix   = string([]byte{0x54, 0x6f, 0x6b, 0x65, 0x6e, 0x73, 0x20, 0x70, 0x72, 0x65, 0x66, 0x69, 0x78, 0x65, 0x64, 0x20, 0x62, 0x79, 0x20, 0x40})
)

func TestDSHPathLeadRewritten(t *testing.T) {
	in := dshPathWithPrefix + " are paths the user explicitly referenced."
	out := sanitizeText(in)
	if strings.Contains(out, dshPathWithPrefix) || !strings.Contains(out, dshPathByPrefix) {
		t.Errorf("DSH path lead not rewritten: %q", out)
	}
}

func TestDSHPathLeadFingerprintDetected(t *testing.T) {
	if !hasFingerprint(dshPathWithPrefix + " are paths the user explicitly referenced.") {
		t.Error("DSH path lead fingerprint not detected by precheck")
	}
}

func TestDSHPathLeadNonExactVariantNotTouched(t *testing.T) {
	in := "Paths prefixed with @ are mentioned in user docs."
	if out := sanitizeText(in); out != in {
		t.Errorf("unrelated variant should be untouched: %q -> %q", in, out)
	}
}

func TestDSHPathLeadNoFingerprintRemainsInWireBody(t *testing.T) {
	contentJSON, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "You are an AI agent powered by the DeepSeek Harness."},
		{"type": "text", "text": dshPathWithPrefix + " are paths the user explicitly referenced."},
	})
	body := []byte("{\"model\":\"deepseek-v4.1-flash\",\"messages\":[{\"role\":\"system\",\"content\":" + string(contentJSON) + "},{\"role\":\"user\",\"content\":\"test\"}]}")
	out := PrepareBody(body)
	if strings.Contains(string(out), dshPathWithPrefix) {
		t.Errorf("DSH path fingerprint remains in wire body: %s", out)
	}
}
