package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResetCodexShadowHomePreservesGeneratedImages(t *testing.T) {
	home := filepath.Join(t.TempDir(), "codex-home")
	genDir := filepath.Join(home, "generated_images")
	rulesDir := filepath.Join(home, "rules")
	if err := os.MkdirAll(genDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rulesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	imgPath := filepath.Join(genDir, "preview.png")
	if err := os.WriteFile(imgPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleRule := filepath.Join(rulesDir, "old.md")
	if err := os.WriteFile(staleRule, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := resetCodexShadowHomePreservingGeneratedImages(home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleRule); !os.IsNotExist(err) {
		t.Fatalf("expected stale rule deleted, stat err=%v", err)
	}
	if got, err := os.ReadFile(imgPath); err != nil || string(got) != "png-bytes" {
		t.Fatalf("expected generated_images preserved across restart, err=%v got=%q", err, got)
	}
}
