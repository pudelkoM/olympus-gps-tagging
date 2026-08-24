package olympus

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// nmeaContentType is what the app sends for req_attachexifgps and
	// req_storegpsinfo; the body is raw NMEA text, not XML.
	nmeaContentType = "text/plain;charset=utf-8"
	// agpsContentType is what the app sends for the binary assist blob.
	agpsContentType = "application/octet-stream"

	// storeGPSInfoSoftError is the camera-side code the app treats as non-fatal
	// for req_storegpsinfo: the EXIF geotagging of phase 1 has already happened
	// at that point.
	storeGPSInfoSoftError = 4001
)

// ErrNotSupported is returned by Geotag when the camera does not advertise the
// GPS-link feature and GeotagOptions.Force is not set.
var ErrNotSupported = errors.New("camera does not advertise the GPS-link feature ('" +
	GPSLinkSupportFunc + "'); set Force to override")

// StoreError reports a failure of phase 2, archiving the track as a .LOG on the
// card. Phase 1 has already written the photos' EXIF by the time it can occur,
// so the count Geotag returns alongside it is valid and the photos are geotagged
// either way; callers that only care about geotagging can treat it as a warning.
// Use errors.As to distinguish it from a phase-1 failure.
type StoreError struct {
	// Err is the underlying failure, usually an *HTTPError.
	Err error
	// Code is the camera-side error code from the reply, or 0 if it carried none.
	Code int64
}

func (e *StoreError) Error() string {
	return "storing the track on the card failed: " + e.Err.Error()
}

func (e *StoreError) Unwrap() error { return e.Err }

// GPS provides the geotag and A-GPS operations, layered on a Camera.
type GPS struct {
	Camera *Camera
}

// NewGPS returns a GPS bound to cam.
func NewGPS(cam *Camera) *GPS { return &GPS{Camera: cam} }

// IsSupported reports whether the camera advertises the geotag/GPS-link feature:
// the gpslink support function plus every command in RequiredGPSCommands. It is
// false until Camera.LoadCommandList has succeeded.
func (g *GPS) IsSupported() bool {
	if !g.Camera.CommandListLoaded() || !g.Camera.Supported(GPSLinkSupportFunc) {
		return false
	}
	for _, cmd := range RequiredGPSCommands {
		if !g.Camera.HasCommand(cmd) {
			return false
		}
	}
	return true
}

var (
	bareIntRe = regexp.MustCompile(`-?\d+`)
	// xmlDeclRe matches an XML declaration or processing instruction. Replies
	// open with <?xml version="1.0"?>, whose "1" and "0" would otherwise be the
	// first integers the lenient fallback in firstInt finds.
	xmlDeclRe = regexp.MustCompile(`<\?[^?]*\?>`)
)

// intInTag pulls the integer out of a <tag>N</tag> element, or reports false if
// the element is absent or does not hold an integer.
func intInTag(text, tag string) (int64, bool) {
	open, close := "<"+tag+">", "</"+tag+">"
	start := strings.Index(text, open)
	if start < 0 {
		return 0, false
	}
	rest := text[start+len(open):]
	end := strings.Index(rest, close)
	if end < 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(rest[:end]), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// firstInt returns the integer the camera reported for tag. Some firmwares
// answer with a bare number instead of the documented element, so it falls back
// to the first integer in the reply - but only after the XML declaration has
// been stripped, so that the "1.0" of <?xml version="1.0"?> cannot be mistaken
// for a value.
func firstInt(text, tag string) (int64, bool) {
	if n, ok := intInTag(text, tag); ok {
		return n, true
	}
	m := bareIntRe.FindString(xmlDeclRe.ReplaceAllString(text, ""))
	if m == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(m, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// errorCode extracts the camera-side error code from a failure reply. Firmware
// spells it both <errorcode> and <code>. Unlike firstInt this never guesses: a
// wrong code here would misclassify a hard failure as a soft one.
func errorCode(text string) (int64, bool) {
	if n, ok := intInTag(text, "errorcode"); ok {
		return n, true
	}
	return intInTag(text, "code")
}

// DivUnit returns the maximum number of track points the camera accepts per
// upload POST.
func (g *GPS) DivUnit(ctx context.Context) (int, error) {
	body, err := g.Camera.Get(ctx, "get_gpsdivunit", "")
	if err != nil {
		return 0, err
	}
	if err := replyError("get_gpsdivunit", string(body)); err != nil {
		return 0, err
	}
	n, ok := firstInt(string(body), "divunit")
	if !ok || n <= 0 {
		return 0, errors.New("camera did not return a usable <divunit>")
	}
	return int(n), nil
}

// UnusedCapacity returns the free space on the card in bytes.
func (g *GPS) UnusedCapacity(ctx context.Context) (int64, error) {
	body, err := g.Camera.Get(ctx, "get_unusedcapacity", "")
	if err != nil {
		return 0, err
	}
	if err := replyError("get_unusedcapacity", string(body)); err != nil {
		return 0, err
	}
	n, _ := firstInt(string(body), "unused")
	return n, nil
}

// DCFFileNum returns the number of DCF (photo/movie) files on the card.
func (g *GPS) DCFFileNum(ctx context.Context) (int64, error) {
	body, err := g.Camera.Get(ctx, "get_dcffilenum", "")
	if err != nil {
		return 0, err
	}
	if err := replyError("get_dcffilenum", string(body)); err != nil {
		return 0, err
	}
	n, _ := firstInt(string(body), "dcffile")
	return n, nil
}

// SetTargetSlot selects card slot 1 or 2 on dual-slot bodies.
func (g *GPS) SetTargetSlot(ctx context.Context, slot int) error {
	if slot != 1 && slot != 2 {
		return fmt.Errorf("slot must be 1 or 2, got %d", slot)
	}
	_, err := g.Camera.Get(ctx, "set_playtargetslot", Query("targetslot", strconv.Itoa(slot)))
	return err
}

// GeotagOptions configures Geotag. The zero value reproduces the app's "Add
// geotag" defaults: store the track on the card, check the card's free space
// first, leave the card slot alone, and refuse to run on a camera that does not
// advertise the GPS-link feature.
type GeotagOptions struct {
	// NoStore skips phase 2, writing EXIF without archiving the .LOG on the card.
	NoStore bool

	// Slot selects this card slot (1 or 2) before uploading. Zero leaves the
	// camera's current selection alone.
	Slot int

	// TrackBaseTime is the value behind the date= param of req_storegpsinfo
	// (local time, formatted yyyyMMddHHmmss). The zero time uses the earliest
	// point's time.
	TrackBaseTime time.Time

	// SkipCapacityCheck uploads even when the NMEA is larger than the card's free
	// space. The app refuses in that case, and so does Geotag by default.
	SkipCapacityCheck bool

	// Force proceeds even when the camera does not advertise the GPS-link
	// feature - useful for firmware that supports the endpoints without
	// advertising them.
	Force bool

	// Progress, when set, is called once per attached chunk during phase 1 with
	// the 1-based chunk index, the total number of chunks, the number of points
	// in that chunk, and the running count of geotagged photos.
	Progress func(chunk, total, points, geotagged int)
}

// Geotag writes the track into the photos' EXIF and, unless opts.NoStore is set,
// stores it on the card. It returns the number of photos the camera reported as
// geotagged.
//
// It reproduces the app's two-phase sequence:
//
//   - Phase 1 POSTs req_attachexifgps for every chunk - this is what actually
//     geotags the pictures. The per-chunk CSV replies are tallied into the
//     returned count.
//   - Phase 2 (unless opts.NoStore) POSTs req_storegpsinfo for every chunk -
//     mode=new for the first, mode=append after - archiving the track as a .LOG
//     on the card.
//
// The points are rendered in the order given.
func (g *GPS) Geotag(ctx context.Context, points []Point, opts GeotagOptions) (int, error) {
	if len(points) == 0 {
		return 0, nil
	}

	if !g.IsSupported() && !opts.Force {
		return 0, ErrNotSupported
	}

	if opts.Slot != 0 {
		if err := g.SetTargetSlot(ctx, opts.Slot); err != nil {
			return 0, err
		}
	}

	// Sanity / progress only - the app queries it but does not gate on it.
	_, _ = g.DCFFileNum(ctx)

	div, err := g.DivUnit(ctx)
	if err != nil {
		return 0, err
	}
	chunks := chunk(points, div)

	if !opts.SkipCapacityCheck {
		var nbytes int64
		for _, p := range points {
			nbytes += int64(len(PointToNMEA(p)))
		}
		// This gate is a courtesy the app performs, not a precondition. A camera
		// that will not report its free space is no reason to refuse to geotag,
		// so an unreadable capacity skips the check rather than failing the run.
		free, err := g.UnusedCapacity(ctx)
		if err == nil && free > 0 && nbytes > free {
			return 0, fmt.Errorf("track is %d bytes but only %d bytes free on the card; "+
				"free space or set SkipCapacityCheck", nbytes, free)
		}
	}

	// Phase 1: geotag every chunk.
	geotagged := 0
	for i, ch := range chunks {
		status, body, err := g.Camera.Post(ctx, "req_attachexifgps", []byte(TrackToNMEA(ch)), nmeaContentType, "")
		if err != nil {
			return geotagged, err
		}
		if status != 200 && status != 202 {
			return geotagged, &HTTPError{Command: "req_attachexifgps", StatusCode: status, Body: string(body)}
		}
		geotagged += countGeotagged(string(body))
		if opts.Progress != nil {
			opts.Progress(i+1, len(chunks), len(ch), geotagged)
		}
	}

	// Phase 2: persist the track (optional, but on by default like the app).
	if !opts.NoStore {
		base := opts.TrackBaseTime
		if base.IsZero() {
			base = points[0].Time
			for _, p := range points[1:] {
				if p.Time.Before(base) {
					base = p.Time
				}
			}
		}
		// The camera files the stored log under local time.
		date := base.Local().Format("20060102150405")

		for i, ch := range chunks {
			mode := "append"
			if i == 0 {
				mode = "new"
			}
			// Parameter order follows the app: mode first, then date.
			query := Query("mode", mode, "date", date)
			status, body, err := g.Camera.Post(ctx, "req_storegpsinfo", []byte(TrackToNMEA(ch)), nmeaContentType, query)
			if err != nil {
				return geotagged, &StoreError{Err: err}
			}
			if status != 200 && status != 202 {
				code, _ := errorCode(string(body))
				if code == storeGPSInfoSoftError {
					continue // non-fatal; EXIF was already written above
				}
				return geotagged, &StoreError{
					Code: code,
					Err: &HTTPError{
						Command:    "req_storegpsinfo(" + mode + ")",
						StatusCode: status,
						Body:       string(body),
					},
				}
			}
		}
	}

	return geotagged, nil
}

// countGeotagged counts successfully geotagged photos in a req_attachexifgps
// reply. The reply is CSV with a header line (skipped). A row counts when field
// index 2 (the DCF file number) is present and not "0".
func countGeotagged(csv string) int {
	lines := strings.Split(strings.ReplaceAll(csv, "\r\n", "\n"), "\n")
	if len(lines) < 2 {
		return 0
	}
	count := 0
	for _, line := range lines[1:] { // skip header
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) > 2 {
			switch strings.TrimSpace(fields[2]) {
			case "", "0":
			default:
				count++
			}
		}
	}
	return count
}

// AGPSInfo returns the camera's current assist-data validity reply (raw text).
func (g *GPS) AGPSInfo(ctx context.Context) (string, error) {
	body, err := g.Camera.Get(ctx, "get_agpsinfo", "")
	return string(body), err
}

// SendAGPSAssistData uploads a binary A-GPS assist blob. The app fetches this
// blob from OM's servers and forwards it verbatim; this method just sends bytes
// you already have. Pass a chunkSize > 0 to split a large blob across several
// POSTs the way the app does.
func (g *GPS) SendAGPSAssistData(ctx context.Context, blob []byte, chunkSize int) error {
	pieces := [][]byte{blob}
	if chunkSize > 0 {
		pieces = nil
		for i := 0; i < len(blob); i += chunkSize {
			pieces = append(pieces, blob[i:min(i+chunkSize, len(blob))])
		}
	}
	for _, piece := range pieces {
		status, body, err := g.Camera.Post(ctx, "send_agpsassistdata", piece, agpsContentType, "")
		if err != nil {
			return err
		}
		if status != 200 && status != 202 {
			return &HTTPError{Command: "send_agpsassistdata", StatusCode: status, Body: string(body)}
		}
	}
	return nil
}

// UpdateAGPSExpiration sets the assist-data expiry (expiration-date=yyyyMMdd,
// local date).
func (g *GPS) UpdateAGPSExpiration(ctx context.Context, expiration time.Time) error {
	query := Query("expiration-date", expiration.Format("20060102"))
	_, err := g.Camera.Get(ctx, "update_agpsassistdata", query)
	return err
}
