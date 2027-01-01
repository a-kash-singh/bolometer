package controller

import (
	"encoding/json"
	"strings"
	"testing"

	profilingv1alpha1 "github.com/a-kash-singh/bolometer/api/v1alpha1"
)

func TestValidateConfig_Destination(t *testing.T) {
	s3 := profilingv1alpha1.S3Configuration{Bucket: "b", Region: "us-east-1"}
	gcs := &profilingv1alpha1.GCSConfiguration{Bucket: "b"}
	for _, tt := range []struct {
		name string
		s3   profilingv1alpha1.S3Configuration
		gcs  *profilingv1alpha1.GCSConfiguration
		want string
	}{
		{"s3", s3, nil, ""},
		{"gcs", profilingv1alpha1.S3Configuration{}, gcs, ""},
		{"both", s3, gcs, "not both"},
		{"neither", profilingv1alpha1.S3Configuration{}, nil, "s3Config or gcsConfig is required"},
		{"gcs without bucket", profilingv1alpha1.S3Configuration{}, &profilingv1alpha1.GCSConfiguration{}, "gcs bucket is required"},
	} {
		config := createTestProfilingConfig("cfg", "default")
		config.Spec.S3Config, config.Spec.GCSConfig = tt.s3, tt.gcs
		err := (&ProfilingConfigReconciler{}).validateConfig(config)
		if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
	}
}

// The operator writes configs back to update their status. An empty s3Config
// in there would break the rule that only one destination is set.
func TestGCSConfig_IsWrittenWithoutS3Config(t *testing.T) {
	config := createTestProfilingConfig("cfg", "default")
	config.Spec.S3Config = profilingv1alpha1.S3Configuration{}
	config.Spec.GCSConfig = &profilingv1alpha1.GCSConfiguration{Bucket: "b"}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "s3Config") || !strings.Contains(string(data), `"gcsConfig":{"bucket":"b"}`) {
		t.Errorf("written as %s", data)
	}
}
