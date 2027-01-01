package profiler

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

// podServer is an API server whose only pod answers pprof requests with
// "<path> data", over the real port-forward protocol. Paths in broken answer
// 500; paths in dropped lose the connection, as when the pod's port is closed.
type podServer struct {
	broken, dropped map[string]bool

	mu       sync.Mutex
	forwards int
	ports    map[string]bool
}

func (s *podServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v1/namespaces/shop/pods/app-0/portforward" {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	s.forwards++
	s.mu.Unlock()
	if _, err := httpstream.Handshake(r, w, []string{"portforward.k8s.io"}); err != nil {
		return
	}
	var mu sync.Mutex
	errorStreams := map[string]httpstream.Stream{}
	conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(stream httpstream.Stream, replySent <-chan struct{}) error {
		id := stream.Headers().Get(corev1.PortForwardRequestIDHeader)
		mu.Lock()
		defer mu.Unlock()
		if stream.Headers().Get(corev1.StreamType) == corev1.StreamTypeError {
			errorStreams[id] = stream
			return nil
		}
		s.mu.Lock()
		s.ports[stream.Headers().Get(corev1.PortHeader)] = true
		s.mu.Unlock()
		go func(errorStream httpstream.Stream) {
			<-replySent
			s.serve(stream, errorStream)
		}(errorStreams[id])
		return nil
	})
	if conn != nil {
		<-conn.CloseChan()
	}
}

func (s *podServer) serve(data, errorStream httpstream.Stream) {
	defer data.Close()
	defer errorStream.Close()
	req, err := http.ReadRequest(bufio.NewReader(data))
	if err != nil {
		return
	}
	if s.dropped[req.URL.Path] {
		_, _ = io.WriteString(errorStream, "connection refused")
		return
	}
	resp := httptest.NewRecorder()
	if s.broken[req.URL.Path] {
		resp.WriteHeader(http.StatusInternalServerError)
	}
	_, _ = io.WriteString(resp, req.URL.Path+" data")
	result := resp.Result()
	result.Close = true
	_ = result.Write(data)
}

// A type that fails must not cost the other profiles. Only a lost connection
// needs a new port-forward.
func TestCaptureProfiles_OverPortForward(t *testing.T) {
	const goroutine = "/debug/pprof/goroutine"
	tests := []struct {
		name            string
		broken, dropped map[string]bool
		want            []string
		wantErr         string
		forwards        int
	}{
		{"all captured", nil, nil, []string{"heap", "goroutine", "mutex"}, "", 1},
		{"endpoint error", map[string]bool{goroutine: true}, nil, []string{"heap", "mutex"}, "failed to capture goroutine profile: unexpected status code: 500", 1},
		{"connection lost", nil, map[string]bool{goroutine: true}, []string{"heap", "mutex"}, "failed to capture goroutine profile", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &podServer{broken: tt.broken, dropped: tt.dropped, ports: map[string]bool{}}
			p := newTestProfiler(t, s.ServeHTTP)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-0", Namespace: "shop",
				Annotations: map[string]string{PprofPortAnnotation: "7070"}}}

			profiles, err := p.CaptureProfiles(context.Background(), pod, []string{"heap", "goroutine", "mutex"})

			var got []string
			for _, profile := range profiles {
				got = append(got, profile.Type)
				if want := "/debug/pprof/" + profile.Type + " data"; string(profile.Data) != want {
					t.Errorf("%s data = %q, want %q", profile.Type, profile.Data, want)
				}
				if profile.Timestamp.IsZero() {
					t.Errorf("%s has no timestamp", profile.Type)
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("captured %v, want %v", got, tt.want)
			}
			if (err != nil) != (tt.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.forwards != tt.forwards {
				t.Errorf("%d port-forwards, want %d", s.forwards, tt.forwards)
			}
			if !reflect.DeepEqual(s.ports, map[string]bool{"7070": true}) {
				t.Errorf("forwarded to ports %v, want the annotated 7070", s.ports)
			}
		})
	}
}
