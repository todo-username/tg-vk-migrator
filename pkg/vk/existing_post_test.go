package vk

import (
	"net/http"
	"testing"
)

func TestCheckWallPost(t *testing.T) {
	client := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.getById" {
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		if r.FormValue("posts") == "-123_128" {
			writeJSON(w, `{"response":{"items":[{"owner_id":-123,"id":128}]}}`)
			return
		}
		writeJSON(w, `{"response":{"items":[{"owner_id":-456,"id":128}]}}`)
	})
	if err := client.CheckWallPost(t.Context(), 123, 128); err != nil {
		t.Fatal(err)
	}
	if err := client.CheckWallPost(t.Context(), 123, 129); err == nil {
		t.Fatal("accepted a different VK post")
	}
}

func TestCheckWallPostRejectsDeletedReplyTarget(t *testing.T) {
	// Arrange
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.getById" || r.FormValue("posts") != "-9_42" {
			t.Errorf("unexpected request %s %q", r.URL.Path, r.FormValue("posts"))
		}
		writeJSON(w, `{"response":{"items":[{"owner_id":-9,"id":42,"is_deleted":true}]}}`)
	})

	// Act
	err := client.CheckWallPost(t.Context(), 9, 42)

	// Assert
	if err == nil {
		t.Fatal("deleted post accepted as a reply target")
	}
}
