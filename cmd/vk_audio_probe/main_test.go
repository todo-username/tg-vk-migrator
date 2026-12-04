package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDefaultIsOffline(t *testing.T) {
	// Arrange
	t.Setenv("VK_TOKEN_FILE", filepath.Join(t.TempDir(), "missing-token"))
	t.Setenv("VK_ACCESS_TOKEN", "")
	state := filepath.Join(t.TempDir(), "unused")
	var out bytes.Buffer

	// Act
	err := run(t.Context(), options{stage: "A", state: state}, &out)

	// Assert
	if err != nil || !strings.Contains(out.String(), "Offline") {
		t.Fatalf("expected offline execution: %v", err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("offline execution touched state: %v", err)
	}
}

func TestPublicationKeepsIDAndPreventsRepeatAfterReadFailure(t *testing.T) {
	// Arrange
	state := t.TempDir()
	caseDir := filepath.Join(state, "fixture")
	if err := os.Mkdir(caseDir, 0700); err != nil {
		t.Fatal(err)
	}
	saved := `{"group_id":42,"format":".ogg","bytes":123,"object":{"type":"doc","owner_id":-42,"id":8,"access_key":"private-key"}}`
	if err := writeNew(filepath.Join(caseDir, "object.json"), []byte(saved)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VK_TOKEN_FILE", filepath.Join(state, "missing-token"))
	t.Setenv("VK_ACCESS_TOKEN", "private-token")
	var writes, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.post":
			writes.Add(1)
			if r.FormValue("attachments") != "doc-42_8_private-key" {
				t.Error("not using saved object reference")
			}
			fmt.Fprint(w, `{"response":{"post_id":19}}`)
		case "/method/wall.getById":
			reads.Add(1)
			w.WriteHeader(504)
		default:
			t.Error("unexpected API method")
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	routeProbeToFixture(t, server)
	o := options{stage: "C", live: true, target: "post", group: 42, state: state, label: "fixture"}
	var out bytes.Buffer

	// Act
	err := run(t.Context(), o, &out)
	repeatErr := run(t.Context(), o, &out)

	// Assert
	if err == nil || !strings.Contains(err.Error(), "temporary_failure") ||
		repeatErr == nil || !strings.Contains(repeatErr.Error(), "already attempted") ||
		writes.Load() != 1 || reads.Load() != 1 {
		t.Fatalf("unexpected result: %v / %v, writes %d, reads %d", err, repeatErr, writes.Load(), reads.Load())
	}
	if strings.Contains(out.String(), "private-") || !strings.Contains(out.String(), `"id":19`) ||
		!strings.Contains(out.String(), `"http_status":504`) {
		t.Fatal("expected safe output containing publication ID and HTTP failure")
	}
	record, err := os.ReadFile(filepath.Join(caseDir, "post.json"))
	if err != nil || !bytes.Contains(record, []byte(`"id":19`)) {
		t.Fatal("successful post ID must be available after failed verification")
	}
}

func TestPublicationWithoutAttachedObjectFailsVerification(t *testing.T) {
	// Arrange
	state := t.TempDir()
	caseDir := filepath.Join(state, "fixture")
	if err := os.Mkdir(caseDir, 0700); err != nil {
		t.Fatal(err)
	}
	saved := `{"group_id":42,"format":".ogg","bytes":123,"object":{"type":"audio_message","owner_id":-42,"id":8}}`
	if err := writeNew(filepath.Join(caseDir, "object.json"), []byte(saved)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VK_TOKEN_FILE", filepath.Join(state, "missing-token"))
	t.Setenv("VK_ACCESS_TOKEN", "private-token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.createComment":
			fmt.Fprint(w, `{"response":{"comment_id":19}}`)
		case "/method/wall.getComment":
			fmt.Fprint(w, `{"response":{"items":[{"id":19,"post_id":10,"attachments":[]}]}}`)
		default:
			t.Error("unexpected API method")
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	routeProbeToFixture(t, server)
	o := options{stage: "C", live: true, target: "comment", group: 42, post: 10, state: state, label: "fixture"}
	var out bytes.Buffer

	// Act
	err := run(t.Context(), o, &out)

	// Assert
	if err == nil || !strings.Contains(err.Error(), "did not match") ||
		!strings.Contains(out.String(), `"attachments":[]`) ||
		!strings.Contains(out.String(), `"same_object_and_type":false`) {
		t.Fatal("comment ID without matching attachment must not count as success")
	}
}

type fixtureTransport struct {
	url  *url.URL
	next http.RoundTripper
}

func (tr fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	local := req.Clone(req.Context())
	local.URL.Scheme, local.URL.Host = tr.url.Scheme, tr.url.Host
	local.Host = tr.url.Host
	return tr.next.RoundTrip(local)
}

func routeProbeToFixture(t *testing.T, server *httptest.Server) {
	t.Helper()
	local, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	original := http.DefaultTransport
	http.DefaultTransport = fixtureTransport{local, server.Client().Transport}
	t.Cleanup(func() { http.DefaultTransport = original })
}
