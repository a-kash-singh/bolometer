package v1alpha1

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

const (
	manifestCRD = "../../config/crd/bolometer.io_profilingconfigs.yaml"
	chartCRD    = "../../helm/bolometer/templates/crd.yaml"
)

var templateLine = regexp.MustCompile(`(?m)^\s*\{\{.*\n?`)

func crdSpec(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := yaml.Unmarshal(templateLine.ReplaceAll(data, nil), &crd); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return crd["spec"].(map[string]any)
}

// withoutDescriptions drops the field descriptions, which the chart leaves out.
func withoutDescriptions(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, x := range v {
			if _, text := x.(string); k != "description" || !text {
				out[k] = withoutDescriptions(x)
			}
		}
		return out
	case []any:
		out := []any{}
		for _, x := range v {
			out = append(out, withoutDescriptions(x))
		}
		return out
	}
	return v
}

// The CRD exists twice. A field added to one copy only would be dropped
// silently by the API server for half of the users.
func TestCRD_ChartMatchesManifest(t *testing.T) {
	manifest, chart := withoutDescriptions(crdSpec(t, manifestCRD)), withoutDescriptions(crdSpec(t, chartCRD))
	if !reflect.DeepEqual(manifest, chart) {
		m, _ := yaml.Marshal(manifest)
		c, _ := yaml.Marshal(chart)
		t.Errorf("%s and %s differ.\nmanifest:\n%s\nchart:\n%s", manifestCRD, chartCRD, m, c)
	}
}

// Every field of the Go types is in the CRD, and the reverse.
func TestCRD_MatchesGoTypes(t *testing.T) {
	version := crdSpec(t, manifestCRD)["versions"].([]any)[0].(map[string]any)
	schema := version["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
	properties := schema["properties"].(map[string]any)
	compareFields(t, "spec", reflect.TypeOf(ProfilingConfigSpec{}), properties["spec"].(map[string]any))
	compareFields(t, "status", reflect.TypeOf(ProfilingConfigStatus{}), properties["status"].(map[string]any))
}

func compareFields(t *testing.T, path string, typ reflect.Type, schema map[string]any) {
	t.Helper()
	properties, _ := schema["properties"].(map[string]any)
	var inGo, inCRD []string
	for name := range properties {
		inCRD = append(inCRD, name)
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		inGo = append(inGo, name)
		ft := field.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		sub, ok := properties[name].(map[string]any)
		if ok && ft.Kind() == reflect.Struct && ft.PkgPath() == typ.PkgPath() {
			compareFields(t, path+"."+name, ft, sub)
		}
	}
	sort.Strings(inGo)
	sort.Strings(inCRD)
	if !reflect.DeepEqual(inGo, inCRD) {
		t.Errorf("%s: Go has %v, the CRD has %v", path, inGo, inCRD)
	}
}

// The samples are what users copy, so a misspelled field there matters.
func TestSamples_AreValid(t *testing.T) {
	paths, err := filepath.Glob("../../config/samples/*.yaml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no samples found: %v", err)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var config ProfilingConfig
		if err := yaml.UnmarshalStrict(data, &config); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		if config.Spec.S3Config.Bucket == "" && (config.Spec.GCSConfig == nil || config.Spec.GCSConfig.Bucket == "") {
			t.Errorf("%s has no bucket", path)
		}
	}
}

// Configs are shared between the cache and the monitors, so a copy must not
// share memory with the original. A new pointer, slice or map field that
// zz_generated.deepcopy.go does not handle fails here.
func TestDeepCopy_SharesNothing(t *testing.T) {
	var original ProfilingConfig
	fill(reflect.ValueOf(&original.Spec).Elem())
	fill(reflect.ValueOf(&original.Status).Elem())
	c := original.DeepCopyObject().(*ProfilingConfig)
	if !reflect.DeepEqual(&original, c) {
		t.Fatalf("copy differs:\n%+v\n%+v", original, c)
	}
	checkNotShared(t, "spec", reflect.ValueOf(original.Spec), reflect.ValueOf(c.Spec))
	checkNotShared(t, "status", reflect.ValueOf(original.Status), reflect.ValueOf(c.Status))
	var _ runtime.Object = c
}

// fill gives every pointer, slice and map in v a value.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		v.SetMapIndex(reflect.Zero(v.Type().Key()), reflect.Zero(v.Type().Elem()))
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Field(i).CanSet() {
				fill(v.Field(i))
			}
		}
	}
}

func checkNotShared(t *testing.T, path string, a, b reflect.Value) {
	t.Helper()
	switch a.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
		if a.Pointer() == b.Pointer() {
			t.Errorf("%s is shared by the copy", path)
		}
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if a.Type().Field(i).IsExported() {
				checkNotShared(t, path+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i))
			}
		}
	}
}
