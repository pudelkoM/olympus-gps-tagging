package olympus

import (
	"strings"
	"testing"
	"time"
)

func TestParseGPX(t *testing.T) {
	const doc = `<?xml version="1.0" encoding="UTF-8"?>
<gpx version="1.1" xmlns="http://www.topografix.com/GPX/1/1">
  <wpt lat="10.0" lon="20.0"><time>2024-06-26T21:24:37Z</time></wpt>
  <trk><trkseg>
    <trkpt lat="47.123456" lon="8.5">
      <ele>500.2</ele>
      <time>2024-06-26T21:24:35.4Z</time>
    </trkpt>
    <trkpt lat="-33.8688" lon="151.2093"><time>2024-06-26T23:24:36+02:00</time></trkpt>
    <trkpt lat="1.0" lon="2.0"></trkpt>
    <trkpt lon="2.0"><time>2024-06-26T21:24:34Z</time></trkpt>
  </trkseg></trk>
  <rte><rtept lat="0.5" lon="0.25"><time>2024-06-26T21:24:38</time></rtept></rte>
</gpx>`

	points, err := parseGPX(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("parseGPX: %v", err)
	}
	// The two points without a usable lat or time are dropped; the rest come back
	// sorted by time.
	want := []Point{
		{47.123456, 8.5, time.Date(2024, 6, 26, 21, 24, 35, 400000000, time.UTC)},
		{-33.8688, 151.2093, time.Date(2024, 6, 26, 21, 24, 36, 0, time.UTC)},
		{10.0, 20.0, time.Date(2024, 6, 26, 21, 24, 37, 0, time.UTC)},
		{0.5, 0.25, time.Date(2024, 6, 26, 21, 24, 38, 0, time.UTC)},
	}
	if len(points) != len(want) {
		t.Fatalf("got %d points, want %d: %+v", len(points), len(want), points)
	}
	for i, w := range want {
		got := points[i]
		if got.Lat != w.Lat || got.Lon != w.Lon || !got.Time.Equal(w.Time) {
			t.Errorf("point %d = %v/%v @ %s, want %v/%v @ %s",
				i, got.Lat, got.Lon, got.Time, w.Lat, w.Lon, w.Time)
		}
	}
}

func TestParseGPXNamespaceAgnostic(t *testing.T) {
	const doc = `<g:gpx xmlns:g="http://www.topografix.com/GPX/1/0">
  <g:trkpt lat="1.5" lon="2.5"><g:time>2024-01-01T00:00:00Z</g:time></g:trkpt>
</g:gpx>`
	points, err := parseGPX(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("parseGPX: %v", err)
	}
	if len(points) != 1 || points[0].Lat != 1.5 || points[0].Lon != 2.5 {
		t.Fatalf("got %+v, want one point at 1.5/2.5", points)
	}
}

func TestParseGPXMalformed(t *testing.T) {
	tests := []struct{ name, doc string }{
		{"bad lat", `<gpx><trkpt lat="north" lon="2"><time>2024-01-01T00:00:00Z</time></trkpt></gpx>`},
		{"bad time", `<gpx><trkpt lat="1" lon="2"><time>yesterday</time></trkpt></gpx>`},
		{"truncated", `<gpx><trkpt lat="1" lon="2">`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseGPX(strings.NewReader(tc.doc)); err == nil {
				t.Error("expected an error, got nil")
			}
		})
	}
}

func TestParseGPXTime(t *testing.T) {
	want := time.Date(2024, 6, 26, 21, 24, 35, 0, time.UTC)
	for _, in := range []string{
		"2024-06-26T21:24:35Z",
		"2024-06-26T21:24:35+00:00",
		"2024-06-26T23:24:35+02:00",
		"2024-06-26T21:24:35", // no zone: read as UTC
		"2024-06-26 21:24:35",
	} {
		got, err := parseGPXTime(in)
		if err != nil {
			t.Errorf("parseGPXTime(%q): %v", in, err)
			continue
		}
		if !got.Equal(want) {
			t.Errorf("parseGPXTime(%q) = %s, want %s", in, got, want)
		}
	}
}
