package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadSchemaFile(t *testing.T) {
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "med.input.schema.json")
	goodSchema := `{"type":"object","required":["age","drugs"],"properties":{"age":{"type":"integer","minimum":0},"drugs":{"type":"array","items":{"type":"string"}}}}`
	if err := os.WriteFile(goodPath, []byte(goodSchema), 0o600); err != nil {
		t.Fatalf("write schema file: %v", err)
	}
	got, err := loadSchemaFile(goodPath)
	if err != nil {
		t.Fatalf("loadSchemaFile(good): %v", err)
	}
	if string(got) != goodSchema {
		t.Fatalf("unexpected schema bytes: %s", string(got))
	}

	// Missing file fails cleanly
	if _, err := loadSchemaFile(filepath.Join(dir, "missing.schema.json")); err == nil {
		t.Fatalf("expected error for missing schema file")
	}

	// Unsafe $ref schema file fails cleanly
	badPath := filepath.Join(dir, "bad.schema.json")
	if err := os.WriteFile(badPath, []byte(`{"$ref":"https://evil.example/x.json"}`), 0o600); err != nil {
		t.Fatalf("write bad schema file: %v", err)
	}
	if _, err := loadSchemaFile(badPath); err == nil {
		t.Fatalf("expected error for unsafe $ref schema file")
	}
}
