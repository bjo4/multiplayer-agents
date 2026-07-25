package objectstore

import (
	"bytes"
	"context"
	"io"
	"testing"
)

func TestLocalObjectRoundTrip(t *testing.T) {
	storage, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("durable artifact")
	if err := storage.Put(context.Background(), "org/session/report.md", bytes.NewReader(content), int64(len(content)), "text/markdown"); err != nil {
		t.Fatal(err)
	}
	reader, err := storage.Get(context.Background(), "org/session/report.md")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	actual, _ := io.ReadAll(reader)
	if !bytes.Equal(actual, content) {
		t.Fatalf("got %q", actual)
	}
}

func TestLocalObjectRejectsTraversal(t *testing.T) {
	storage, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.Put(context.Background(), "../../escape", bytes.NewReader(nil), 0, "text/plain"); err == nil {
		t.Fatal("path traversal was accepted")
	}
}
