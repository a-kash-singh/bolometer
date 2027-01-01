package uploader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
	corev1 "k8s.io/api/core/v1"

	"github.com/a-kash-singh/bolometer/internal/profiler"
)

const (
	gcsEndpoint = "https://storage.googleapis.com"
	gcsScope    = "https://www.googleapis.com/auth/devstorage.read_write"
	gcsAttempts = 3
)

// GCSUploader uploads profiles to Google Cloud Storage.
type GCSUploader struct {
	client *http.Client
	// endpoint is not configurable: the client sends the operator's Google
	// token to it.
	endpoint   string
	retryDelay time.Duration
	bucket     string
	prefix     string
}

// NewGCSUploader creates an uploader that uses Google's application default
// credentials, which is Workload Identity on GKE. Use ForDestination to set
// the bucket.
func NewGCSUploader() (*GCSUploader, error) {
	// The context is kept for refreshing the token, so it must outlive the
	// capture that happens to create the uploader.
	client, err := google.DefaultClient(context.Background(), gcsScope)
	if err != nil {
		return nil, fmt.Errorf("failed to load Google credentials: %w", err)
	}
	return newGCSUploader(client, gcsEndpoint), nil
}

func newGCSUploader(client *http.Client, endpoint string) *GCSUploader {
	// The client adds the token to every request, also to a redirected one.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &GCSUploader{client: client, endpoint: endpoint, retryDelay: time.Second}
}

// ForDestination returns an uploader for bucket and prefix with the same
// credentials and connections.
func (u *GCSUploader) ForDestination(bucket, prefix string) *GCSUploader {
	c := *u
	c.bucket = bucket
	c.prefix = prefix
	return &c
}

// UploadProfiles uploads multiple profiles, like S3Uploader.UploadProfiles.
func (u *GCSUploader) UploadProfiles(ctx context.Context, pod *corev1.Pod, profiles []profiler.Profile, reason string) (uploaded int, err error) {
	return uploadEach(profiles, func(profile profiler.Profile) error {
		return u.uploadProfile(ctx, pod, profile, reason)
	})
}

// uploadProfile stores one profile, retrying when that may help. A retry
// writes the same object, so it cannot create a duplicate.
func (u *GCSUploader) uploadProfile(ctx context.Context, pod *corev1.Pod, profile profiler.Profile, reason string) error {
	// Same object names as in S3.
	key := (&S3Uploader{prefix: u.prefix}).generateKey(pod, profile)
	target := u.endpoint + "/" + url.PathEscape(u.bucket) + (&url.URL{Path: "/" + strings.TrimPrefix(key, "/")}).EscapedPath()

	for attempt := 1; ; attempt++ {
		retry, err := u.put(ctx, target, profile.Data, profileMetadata(pod, profile, reason))
		if err == nil {
			return nil
		}
		err = fmt.Errorf("failed to upload to Google Cloud Storage: %w", err)
		if !retry || attempt == gcsAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(u.retryDelay * time.Duration(attempt)):
		}
	}
}

func (u *GCSUploader) put(ctx context.Context, target string, data []byte, metadata map[string]string) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	for k, v := range metadata {
		req.Header.Set("x-goog-meta-"+k, v)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return ctx.Err() == nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return false, nil
	}
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	retry = resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	return retry, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
}
