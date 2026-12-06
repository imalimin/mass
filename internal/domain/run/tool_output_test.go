package run

import "testing"

func TestValidRelativeToolOutputPath(t *testing.T) {
	valid := []string{
		"tool-outputs/call_123.stdout.txt",
		"tool-outputs/call_123.stdout.json",
		"tool-outputs/call_123.stderr.bin",
		"tool-outputs/grep-abc123.json",
		"tool-outputs/glob-xyz.txt",
		"tool-outputs/a.csv",
		"tool-outputs/0123456789abcdef",
	}
	for _, p := range valid {
		if !ValidRelativeToolOutputPath(p) {
			t.Errorf("expected valid tool output path %q", p)
		}
	}
	invalid := []string{
		"",
		"tool-outputs/",
		"tool-outputs/.hidden.txt",
		"tool-outputs/..txt",
		"tool-outputs/a..b.txt",
		"tool-outputs/sub/file.txt",
		"../tool-outputs/file.txt",
		"/tool-outputs/file.txt",
		"images/file.png",
		"tool-outputs/bad name.txt",
		"tool-outputs/bad\nname.txt",
		"tool-outputs/bad\\name.txt",
	}
	for _, p := range invalid {
		if ValidRelativeToolOutputPath(p) {
			t.Errorf("expected invalid tool output path %q", p)
		}
	}
}
