package deliveries

import (
	"math"
	"sort"
	"time"
)

// Overview is the console's headline: delivered (submitted), failed (failed
// plus errored), attempts (their sum) and the success fraction, nil when
// there were no attempts (OBACloud's PushConsole#overview).
type Overview struct {
	Delivered   int64    `json:"delivered"`
	Failed      int64    `json:"failed"`
	Attempts    int64    `json:"attempts"`
	SuccessRate *float64 `json:"success_rate"`
}

// PlatformTotal is one platform's delivered and failed counts.
type PlatformTotal struct {
	Platform  Platform `json:"platform"`
	Delivered int64    `json:"delivered"`
	Failed    int64    `json:"failed"`
}

// KindTotal is one kind's delivered and failed counts.
type KindTotal struct {
	Kind      Kind  `json:"kind"`
	Delivered int64 `json:"delivered"`
	Failed    int64 `json:"failed"`
}

// Point is one zero-filled bucket of a series. Count is every attempt in
// the bucket; Delivered and Failed split it, and are filled on the
// throughput series only.
type Point struct {
	T         time.Time
	Count     int64
	Delivered int64
	Failed    int64
}

// Summary is everything the console draws for one window.
type Summary struct {
	Overview                   Overview
	Platforms                  []PlatformTotal
	Kinds                      []KindTotal
	Throughput                 []Point
	PlatformSeries             map[Platform][]Point
	KindSeries                 map[Kind][]Point
	TopFailureReasons          []ReasonCount
	LiveActivityFailureReasons []ReasonCount
}

// delivered reports whether a status counts as delivered.
func delivered(s Status) bool { return s == StatusSubmitted }

// BuildSummary assembles a Summary from a window's bucket counts and
// reasons. Buckets are epoch-aligned and zero-filled from since's bucket to
// until's, inclusive, so quiet periods chart as zero rather than gaps.
// Platforms present are listed iOS, Android, then unknown; kinds with no
// attempts are omitted (OBACloud's kind_breakdown).
func BuildSummary(counts []BucketCount, reasons, liveReasons []ReasonCount, since, until time.Time, step time.Duration) Summary {
	stepSec := int64(step / time.Second)
	if stepSec <= 0 {
		stepSec = 1
	}
	first, last := since.Unix()/stepSec, until.Unix()/stepSec
	var n int
	if last >= first {
		if diff := uint64(last) - uint64(first); diff < math.MaxInt {
			n = int(diff) + 1
		}
	}
	newSeries := func() []Point {
		pts := make([]Point, n)
		for i := range pts {
			pts[i].T = time.Unix((first+int64(i))*stepSec, 0).UTC()
		}
		return pts
	}
	index := func(bucket int64) (int, bool) {
		if n == 0 || bucket < first || bucket > last {
			return 0, false
		}
		d := uint64(bucket) - uint64(first)
		if d >= uint64(n) {
			return 0, false
		}
		return int(d), true
	}

	s := Summary{
		Throughput:     newSeries(),
		PlatformSeries: map[Platform][]Point{},
		KindSeries:     map[Kind][]Point{},
	}
	platforms := map[Platform]*PlatformTotal{}
	kinds := map[Kind]*KindTotal{}
	for _, c := range counts {
		ok := delivered(c.Status)
		if ok {
			s.Overview.Delivered += c.N
		} else {
			s.Overview.Failed += c.N
		}
		pt := platforms[c.Platform]
		if pt == nil {
			pt = &PlatformTotal{Platform: c.Platform}
			platforms[c.Platform] = pt
		}
		kt := kinds[c.Kind]
		if kt == nil {
			kt = &KindTotal{Kind: c.Kind}
			kinds[c.Kind] = kt
		}
		if ok {
			pt.Delivered += c.N
			kt.Delivered += c.N
		} else {
			pt.Failed += c.N
			kt.Failed += c.N
		}
		i, inWindow := index(c.Bucket)
		if !inWindow {
			continue
		}
		s.Throughput[i].Count += c.N
		if ok {
			s.Throughput[i].Delivered += c.N
		} else {
			s.Throughput[i].Failed += c.N
		}
		if s.PlatformSeries[c.Platform] == nil {
			s.PlatformSeries[c.Platform] = newSeries()
		}
		s.PlatformSeries[c.Platform][i].Count += c.N
		if s.KindSeries[c.Kind] == nil {
			s.KindSeries[c.Kind] = newSeries()
		}
		s.KindSeries[c.Kind][i].Count += c.N
	}
	s.Overview.Attempts = s.Overview.Delivered + s.Overview.Failed
	if s.Overview.Attempts > 0 {
		rate := float64(s.Overview.Delivered) / float64(s.Overview.Attempts)
		s.Overview.SuccessRate = &rate
	}

	s.Platforms = make([]PlatformTotal, 0, len(platforms))
	for _, p := range Platforms {
		if pt := platforms[p]; pt != nil {
			s.Platforms = append(s.Platforms, *pt)
			delete(platforms, p)
		}
	}
	s.Platforms = append(s.Platforms, sortedRest(platforms, func(t *PlatformTotal) string { return string(t.Platform) })...)

	s.Kinds = make([]KindTotal, 0, len(kinds))
	for _, k := range Kinds {
		if kt := kinds[k]; kt != nil && kt.Delivered+kt.Failed > 0 {
			s.Kinds = append(s.Kinds, *kt)
			delete(kinds, k)
		}
	}
	s.Kinds = append(s.Kinds, sortedRest(kinds, func(t *KindTotal) string { return string(t.Kind) })...)

	s.TopFailureReasons = nonNil(reasons)
	s.LiveActivityFailureReasons = nonNil(liveReasons)
	return s
}

// sortedRest returns any values a known-order pass left behind (a value
// outside the CHECK constraint can only come from a future migration),
// sorted by key so the response stays stable.
func sortedRest[K comparable, V any](m map[K]*V, key func(*V) string) []V {
	out := make([]V, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return key(&out[i]) < key(&out[j]) })
	return out
}

func nonNil(r []ReasonCount) []ReasonCount {
	if r == nil {
		return []ReasonCount{}
	}
	return r
}
