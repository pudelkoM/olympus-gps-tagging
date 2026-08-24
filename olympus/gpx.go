package olympus

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ParseGPX reads a GPX file into Points, sorted by time. Track points, route
// points and waypoints are all accepted, in any XML namespace. Points without a
// timestamp are skipped: without one the camera cannot match a photo.
func ParseGPX(path string) ([]Point, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	points, err := parseGPX(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return points, nil
}

// gpxPoint mirrors a <trkpt>/<rtept>/<wpt> element. The struct tags carry no
// namespace, so they match those names in whatever namespace the file uses.
type gpxPoint struct {
	Lat  string `xml:"lat,attr"`
	Lon  string `xml:"lon,attr"`
	Time string `xml:"time"`
}

func parseGPX(r io.Reader) ([]Point, error) {
	dec := xml.NewDecoder(r)
	// We only ever read ASCII numbers and timestamps out of the document, so an
	// exotic declared encoding is no reason to refuse the file.
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }

	var points []Point
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "trkpt", "rtept", "wpt":
		default:
			continue
		}

		var el gpxPoint
		if err := dec.DecodeElement(&el, &start); err != nil {
			return nil, fmt.Errorf("<%s>: %w", start.Name.Local, err)
		}
		if el.Lat == "" || el.Lon == "" {
			continue
		}
		when := strings.TrimSpace(el.Time)
		if when == "" {
			continue // without a timestamp the camera cannot match a photo
		}

		lat, err := strconv.ParseFloat(strings.TrimSpace(el.Lat), 64)
		if err != nil {
			return nil, fmt.Errorf("<%s lat=%q>: %w", start.Name.Local, el.Lat, err)
		}
		lon, err := strconv.ParseFloat(strings.TrimSpace(el.Lon), 64)
		if err != nil {
			return nil, fmt.Errorf("<%s lon=%q>: %w", start.Name.Local, el.Lon, err)
		}
		t, err := parseGPXTime(when)
		if err != nil {
			return nil, fmt.Errorf("<%s>: %w", start.Name.Local, err)
		}
		points = append(points, Point{Lat: lat, Lon: lon, Time: t})
	}

	sort.SliceStable(points, func(i, j int) bool { return points[i].Time.Before(points[j].Time) })
	return points, nil
}

// gpxTimeLayouts are tried in order. GPX times are UTC, usually "...Z", but an
// explicit offset and a missing zone are both tolerated; a missing zone is read
// as UTC.
var gpxTimeLayouts = []string{
	time.RFC3339Nano, // fractional seconds optional; handles "Z" and "+02:00"
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
}

func parseGPXTime(text string) (time.Time, error) {
	for _, layout := range gpxTimeLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised timestamp %q", text)
}
