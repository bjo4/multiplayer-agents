package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

// A nil slice marshals to null. Clients would then have to guard every
// collection, so empty results must still serialize as [].
func TestWriteListRendersEmptyCollectionAsArray(t *testing.T) {
	recorder := httptest.NewRecorder()
	var items []domain.Workspace
	writeList(recorder, items)

	if body := recorder.Body.String(); body != "{\"items\":[]}\n" {
		t.Fatalf("empty collection serialized as %q", body)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
		t.Errorf("Content-Type = %q", contentType)
	}
}

func TestWriteListPreservesPopulatedCollection(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeList(recorder, []domain.Workspace{{ID: "w-1", Name: "Runtime Lab"}})

	var decoded struct {
		Items []domain.Workspace `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(decoded.Items) != 1 || decoded.Items[0].ID != "w-1" {
		t.Fatalf("unexpected items: %+v", decoded.Items)
	}
}
