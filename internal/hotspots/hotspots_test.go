package hotspots

import (
	"bytes"
	"reflect"
	"runtime/pprof"
	"strings"
	"testing"

	"github.com/google/pprof/profile"
)

const limit = 1 << 20

// build makes a heap-like profile; each stack is innermost first.
func build(t *testing.T, kind, unit string, samples map[string]int64) []byte {
	t.Helper()
	p := &profile.Profile{SampleType: []*profile.ValueType{{Type: kind, Unit: unit}}}
	for stack, value := range samples {
		s := &profile.Sample{Value: []int64{value}}
		for _, name := range strings.Fields(stack) {
			f := &profile.Function{ID: uint64(len(p.Function) + 1), Name: name}
			l := &profile.Location{ID: f.ID, Line: []profile.Line{{Function: f}}}
			p.Function, p.Location = append(p.Function, f), append(p.Location, l)
			s.Location = append(s.Location, l)
		}
		p.Sample = append(p.Sample, s)
	}
	var b bytes.Buffer
	if err := p.Write(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func parse(t *testing.T, data []byte) *Hotspots {
	t.Helper()
	h, err := Parse(data, limit)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Runtime code counts for its caller, and for itself if it has none.
func TestTop(t *testing.T) {
	h := parse(t, build(t, "cpu", "nanoseconds", map[string]int64{
		"runtime.mallocgc main.work main.main": 50,
		"main.work main.main":                  10,
		"sync.(*Mutex).Lock main.wait":         30,
		"runtime.gcBgMarkWorker":               10,
	}))
	want := []string{"main.work 60%", "main.wait 30%"}
	if got := h.Top(2); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := h.Top(9); len(got) != 3 || got[2] != "runtime.gcBgMarkWorker 10%" {
		t.Errorf("got %q", got)
	}
	if got := parse(t, build(t, "cpu", "nanoseconds", nil)).Top(3); len(got) != 0 {
		t.Errorf("an idle profile has hot functions: %q", got)
	}
}

// The profiles Go really writes can be read.
func TestParse_RealProfiles(t *testing.T) {
	for _, name := range []string{"heap", "allocs", "goroutine", "mutex", "block", "threadcreate"} {
		var b bytes.Buffer
		if err := pprof.Lookup(name).WriteTo(&b, 0); err != nil {
			t.Fatal(err)
		}
		h := parse(t, b.Bytes())
		if name == "heap" && h.Kind != "inuse_space" {
			t.Errorf("heap is measured by %s", h.Kind)
		}
		if top := h.Top(3); name == "goroutine" && len(top) == 0 {
			t.Error("no goroutine found")
		}
	}
}

// A pod cannot make the operator unpack a huge profile.
func TestParse_Refuses(t *testing.T) {
	if _, err := Parse(build(t, "cpu", "nanoseconds", map[string]int64{strings.Repeat("x", 2*limit): 1}), limit); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversized profile: %v", err)
	}
	for _, bad := range []string{"", "<html>", "\x1f\x8bbroken"} {
		if _, err := Parse([]byte(bad), limit); err == nil {
			t.Errorf("Parse(%q) succeeded", bad)
		}
	}
}

func TestDiff(t *testing.T) {
	before := parse(t, build(t, "inuse_space", "bytes", map[string]int64{"main.cache": 1 << 20, "main.same": 512, "main.gone": 2048}))
	after := parse(t, build(t, "inuse_space", "bytes", map[string]int64{"main.cache": 5 << 20, "main.same": 512, "main.new": 4096}))
	var b strings.Builder
	if err := Diff(&b, before, after, 10); err != nil {
		t.Fatal(err)
	}
	var rows [][]string
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n")[2:] {
		rows = append(rows, strings.Fields(line))
	}
	want := [][]string{
		{"1.0MiB", "5.0MiB", "+4.0MiB", "main.cache"},
		{"0.0KiB", "4.0KiB", "+4.0KiB", "main.new"},
		{"2.0KiB", "0.0KiB", "-2.0KiB", "main.gone"},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("got %q\nwant %q", rows, want)
	}
	if err := Diff(&b, before, parse(t, build(t, "cpu", "nanoseconds", nil)), 10); err == nil {
		t.Error("compared memory with cpu")
	}
}
