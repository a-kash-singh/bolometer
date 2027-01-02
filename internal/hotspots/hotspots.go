// Package hotspots says which functions a pprof profile is about.
package hotspots

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/pprof/profile"
)

// Hotspots are the values of a profile by function.
type Hotspots struct {
	// Kind is what was measured, such as "cpu" or "inuse_space".
	Kind  string
	unit  string
	total int64
	funcs map[string]int64
}

// Parse reads a profile, compressed or not. It refuses one that is larger
// than maxBytes uncompressed: the data comes from a pod, which the operator
// must not trust with its memory.
//
// Like the top command of pprof, it counts a sample for the function that was
// running, except that runtime and lock code counts for its caller. Otherwise
// every goroutine would be in runtime.gopark.
func Parse(data []byte, maxBytes int64) (*Hotspots, error) {
	var r io.Reader = bytes.NewReader(data)
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		r = gz
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("profile is larger than %d bytes", maxBytes)
	}
	p, err := profile.ParseData(raw)
	if err != nil {
		return nil, err
	}
	if len(p.SampleType) == 0 {
		return nil, errors.New("profile has no sample types")
	}
	i, err := p.SampleIndexByName("")
	if err != nil {
		return nil, err
	}

	h := &Hotspots{Kind: p.SampleType[i].Type, unit: p.SampleType[i].Unit, funcs: map[string]int64{}}
	for _, s := range p.Sample {
		h.total += s.Value[i]
		h.funcs[owner(s)] += s.Value[i]
	}
	return h, nil
}

// owner returns the innermost function of a sample outside the runtime.
func owner(s *profile.Sample) string {
	innermost := ""
	for _, loc := range s.Location {
		for _, line := range loc.Line {
			if line.Function == nil {
				continue
			}
			name := line.Function.Name
			if innermost == "" {
				innermost = name
			}
			if !isRuntime(name) {
				return name
			}
		}
	}
	if innermost == "" {
		return "(unknown)"
	}
	return innermost
}

func isRuntime(name string) bool {
	for _, prefix := range []string{"runtime.", "runtime/", "internal/", "sync.", "sync/", "syscall."} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// Top describes the n largest functions, such as "main.work 61%".
func (h *Hotspots) Top(n int) []string {
	var top []string
	for _, name := range sorted(func(name string) int64 { return h.funcs[name] }, h.funcs) {
		if len(top) == n || h.funcs[name] <= 0 {
			break
		}
		top = append(top, fmt.Sprintf("%s %.0f%%", name, 100*float64(h.funcs[name])/float64(h.total)))
	}
	return top
}

// Diff writes the n functions that changed most from before to after.
func Diff(w io.Writer, before, after *Hotspots, n int) error {
	if before.Kind != after.Kind || before.unit != after.unit {
		return fmt.Errorf("cannot compare %s with %s", before.Kind, after.Kind)
	}
	change := map[string]int64{}
	for _, h := range []*Hotspots{before, after} {
		for name := range h.funcs {
			change[name] = after.funcs[name] - before.funcs[name]
		}
	}
	row := func(before, after int64, name string, unit string) {
		sign := "+"
		if after < before {
			sign = "-"
		}
		fmt.Fprintf(w, "%12s %12s %12s  %s\n", format(before, unit), format(after, unit),
			sign+format(max(after-before, before-after), unit), name)
	}
	fmt.Fprintf(w, "%12s %12s %12s  %s\n", "BEFORE", "AFTER", "CHANGE", after.Kind)
	row(before.total, after.total, "(total)", after.unit)
	order := sorted(func(name string) int64 { return max(change[name], -change[name]) }, change)
	for i, name := range order {
		if i == n || change[name] == 0 {
			break
		}
		row(before.funcs[name], after.funcs[name], name, after.unit)
	}
	return nil
}

// sorted returns the names by descending size, then by name.
func sorted(size func(string) int64, names map[string]int64) []string {
	var s []string
	for name := range names {
		s = append(s, name)
	}
	slices.SortFunc(s, func(a, b string) int {
		return cmp.Or(cmp.Compare(size(b), size(a)), cmp.Compare(a, b))
	})
	return s
}

func format(v int64, unit string) string {
	switch unit {
	case "bytes":
		if v < 1<<20 {
			return fmt.Sprintf("%.1fKiB", float64(v)/(1<<10))
		}
		return fmt.Sprintf("%.1fMiB", float64(v)/(1<<20))
	case "nanoseconds":
		return time.Duration(math.Round(float64(v)/1e6) * 1e6).String()
	}
	return fmt.Sprint(v)
}
