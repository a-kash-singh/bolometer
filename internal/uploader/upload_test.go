package uploader

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/a-kash-singh/bolometer/internal/profiler"
)

// One refused upload must not stop the others, and must not be counted: the
// config's totalUploads comes from this number.
func TestUploadProfiles_PartialFailure(t *testing.T) {
	var mu sync.Mutex
	stored := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "-cpu.pprof") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		stored[r.URL.Path] = string(body)
		mu.Unlock()
	}))
	defer srv.Close()

	none := filepath.Join(t.TempDir(), "none")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", none)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", none)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	ctx := context.Background()
	first, err := NewS3Uploader(ctx, S3Config{Bucket: "old", Prefix: "old", Region: "us-west-2", Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	u := first.ForDestination("bucket", "team")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-0", Namespace: "shop", Labels: map[string]string{"app": "web"}}}
	at := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	var profiles []profiler.Profile
	for _, typ := range []string{"heap", "cpu", "mutex"} {
		profiles = append(profiles, profiler.Profile{Type: typ, Data: []byte(typ + " data"), Timestamp: at})
	}

	uploaded, err := u.UploadProfiles(ctx, pod, profiles, "test")
	if uploaded != 2 {
		t.Errorf("uploaded = %d, want 2", uploaded)
	}
	if err == nil || !strings.Contains(err.Error(), "cpu profile") || strings.Contains(err.Error(), "heap profile") {
		t.Errorf("err = %v, want only the cpu profile named", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, typ := range []string{"heap", "mutex"} {
		path := "/bucket/team/2027-01-02/web/20270102-030405-web-0-" + typ + ".pprof"
		if !strings.Contains(stored[path], typ+" data") {
			t.Errorf("%s holds %q; stored: %v", path, stored[path], stored)
		}
	}
	if first.bucket != "old" || first.prefix != "old" {
		t.Errorf("ForDestination changed the original uploader to %s/%s", first.bucket, first.prefix)
	}
}
