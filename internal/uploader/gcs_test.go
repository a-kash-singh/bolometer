package uploader

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/a-kash-singh/bolometer/internal/profiler"
)

func gcsUploadTo(t *testing.T, ctx context.Context, handler http.HandlerFunc, types ...string) (int, error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "secret"}))
	u := newGCSUploader(client, srv.URL).ForDestination("bucket", "team a")
	u.retryDelay = time.Millisecond
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "shop",
		Labels: map[string]string{"app.kubernetes.io/name": "web"}}}
	var profiles []profiler.Profile
	for _, typ := range types {
		profiles = append(profiles, profiler.Profile{Type: typ, Data: []byte(typ + " data"), Timestamp: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)})
	}
	return u.UploadProfiles(ctx, pod, profiles, "CPU usage 91.00% exceeds threshold 80%")
}

func TestGCS_Upload(t *testing.T) {
	calls := 0
	uploaded, err := gcsUploadTo(t, context.Background(), func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		for what, got := range map[string][2]string{
			"method":    {r.Method, "PUT"},
			"path":      {r.URL.Path, "/bucket/team a/2027-01-02/web/20270102-030405-web-0-heap.pprof"},
			"body":      {string(body), "heap data"},
			"token":     {r.Header.Get("Authorization"), "Bearer secret"},
			"reason":    {r.Header.Get("x-goog-meta-reason"), "CPU usage 91.00% exceeds threshold 80%"},
			"pod label": {r.Header.Get("x-goog-meta-pod-label-app.kubernetes.io_name"), "web"},
		} {
			if got[0] != got[1] {
				t.Errorf("%s = %q, want %q", what, got[0], got[1])
			}
		}
	}, "heap")
	if uploaded != 1 || err != nil || calls != 1 {
		t.Errorf("uploaded %d in %d calls, err %v", uploaded, calls, err)
	}
}

// Trouble on Google's side is retried, with the whole body. A refusal is not,
// and the error says what Google answered.
func TestGCS_Retries(t *testing.T) {
	for _, tt := range []struct {
		name      string
		answers   []int // the last one repeats
		uploaded  int
		wantCalls int
	}{
		{"recovers", []int{503, 429, 200}, 1, 3},
		{"stays down", []int{500}, 0, 3},
		{"refused", []int{403}, 0, 1},
		{"redirected", []int{307}, 0, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			uploaded, err := gcsUploadTo(t, context.Background(), func(w http.ResponseWriter, r *http.Request) {
				if body, _ := io.ReadAll(r.Body); string(body) != "heap data" {
					t.Errorf("call %d: body %q", calls, body)
				}
				status := tt.answers[min(calls, len(tt.answers)-1)]
				calls++
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "AccessDenied")
			}, "heap")
			if uploaded != tt.uploaded || calls != tt.wantCalls {
				t.Errorf("uploaded %d in %d calls, want %d in %d", uploaded, calls, tt.uploaded, tt.wantCalls)
			}
			if (err == nil) != (tt.uploaded == 1) || (err != nil && !strings.Contains(err.Error(), "AccessDenied")) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// A cancelled capture stops retrying at once.
func TestGCS_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	uploaded, err := gcsUploadTo(t, ctx, func(w http.ResponseWriter, r *http.Request) {
		calls++
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}, "heap")
	if uploaded != 0 || err == nil || calls != 1 {
		t.Errorf("uploaded %d in %d calls, err %v", uploaded, calls, err)
	}
}

// On GKE the token comes from the metadata server, through Workload Identity.
func TestGCS_WorkloadIdentity(t *testing.T) {
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/computeMetadata/v1/instance/service-accounts/default/token" || r.Header.Get("Metadata-Flavor") != "Google" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"from-metadata","expires_in":3600,"token_type":"Bearer"}`)
	}))
	defer metadata.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(metadata.URL, "http://"))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("HOME", t.TempDir()) // no gcloud login of the developer

	token := ""
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { token = r.Header.Get("Authorization") }))
	defer storage.Close()
	u, err := NewGCSUploader()
	if err != nil {
		t.Fatal(err)
	}
	if u.endpoint != "https://storage.googleapis.com" {
		t.Errorf("endpoint = %s", u.endpoint)
	}
	u.endpoint = storage.URL
	n, err := u.ForDestination("bucket", "").UploadProfiles(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0"}},
		[]profiler.Profile{{Type: "heap", Timestamp: time.Now()}}, "test")
	if n != 1 || err != nil || token != "Bearer from-metadata" {
		t.Errorf("uploaded %d, err %v, token %q", n, err, token)
	}
}
