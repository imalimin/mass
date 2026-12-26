package trace

import (
	"encoding/json"
	"testing"
)

func TestRawArgumentsHandlesMalformedJSON(t *testing.T) {
	malformed := `{"new_text":"normalise_artifact(\"/", x)"}`
	tool := Tool{
		CallID:    "c1",
		Name:      "edit_file",
		Arguments: RawArguments(malformed),
		Status:    "failed",
	}
	encoded, err := json.Marshal(tool)
	if err != nil {
		t.Fatalf("marshal trace.Tool with malformed arguments failed: %v", err)
	}
	var decoded Tool
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal trace.Tool failed: %v", err)
	}
	if got := DecodeArguments(decoded.Arguments); got != malformed {
		t.Fatalf("DecodeArguments = %q, want %q", got, malformed)
	}

	valid := `{"path":"a.go"}`
	if got := string(RawArguments(valid)); got != valid {
		t.Fatalf("valid JSON modified: got %q want %q", got, valid)
	}
}
