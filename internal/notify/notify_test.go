package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSend(t *testing.T) {
	status, got := http.StatusOK, map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s with content type %q", r.Method, r.Header.Get("Content-Type"))
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
	}))
	defer server.Close()
	w, err := NewWebhook(server.URL + "/s3cret\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Send(context.Background(), "a \"b\"\nc"); err != nil || got["text"] != "a \"b\"\nc" {
		t.Errorf("got %q, err %v", got["text"], err)
	}
	for _, status = range []int{http.StatusFound, http.StatusNotFound, http.StatusInternalServerError} {
		if err := w.Send(context.Background(), "x"); err == nil {
			t.Errorf("status %d is not an error", status)
		}
	}
	server.Close()
	if err := w.Send(context.Background(), "x"); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("the error must not contain the URL: %v", err)
	}
}

func TestNewWebhook_Refuses(t *testing.T) {
	for _, bad := range []string{"", "hooks.example.com/s3cret", "ftp://h/s3cret", "http://h/%zzs3cret"} {
		if _, err := NewWebhook(bad); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestEscape(t *testing.T) {
	if got := Escape("<!channel> a&b"); got != "&lt;!channel&gt; a&amp;b" {
		t.Error(got)
	}
}
