package controller

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	profilingv1alpha1 "github.com/a-kash-singh/bolometer/api/v1alpha1"
	"github.com/a-kash-singh/bolometer/internal/hotspots"
	"github.com/a-kash-singh/bolometer/internal/notify"
	"github.com/a-kash-singh/bolometer/internal/profiler"
	"github.com/a-kash-singh/bolometer/internal/uploader"
)

// maxSummarizedBytes limits the uncompressed size of a profile the operator
// reads; of a larger one the message only gives the location.
const maxSummarizedBytes = 16 << 20

// captureMessage says why a pod was captured, which functions are hot and
// where the profiles are.
func captureMessage(pod *corev1.Pod, config *profilingv1alpha1.ProfilingConfig, profiles []profiler.Profile, reason string) string {
	bucket, prefix := "s3://"+config.Spec.S3Config.Bucket, config.Spec.S3Config.Prefix
	if gcs := config.Spec.GCSConfig; gcs != nil {
		bucket, prefix = "gs://"+gcs.Bucket, gcs.Prefix
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Captured %s/%s: %s", pod.Namespace, pod.Name, reason)
	for _, p := range profiles {
		hot := "no summary"
		if h, err := hotspots.Parse(p.Data, maxSummarizedBytes); err == nil {
			hot = "nothing recorded"
			if top := h.Top(3); len(top) > 0 {
				hot = strings.Join(top, ", ")
			}
		}
		fmt.Fprintf(&b, "\n%s: %s\n%s/%s", p.Type, hot, bucket, strings.TrimPrefix(uploader.ObjectKey(prefix, pod, p), "/"))
	}
	return notify.Escape(b.String())
}
