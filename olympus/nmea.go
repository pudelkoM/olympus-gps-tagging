// Package olympus implements phone -> camera GPS geotagging for wifi Olympus /
// OM System cameras, reverse-engineered from the OM Image Share / OI.Share
// Android app (package com.omdigitalsolutions.oishare).
//
// This is the missing counterpart to olympus-wifi's log2gpx.py. That script
// reads the NMEA .LOG files the *camera* records and turns them into GPX. This
// package goes the other way: it takes a GPS track from the *phone* (or any
// source) and
//
//  1. writes latitude/longitude into the EXIF of the photos already on the
//     camera's card (req_attachexifgps.cgi), and
//  2. optionally stores the track as a .LOG on the card (req_storegpsinfo.cgi),
//     exactly as the app's "Add geotag" flow does.
//
// It also exposes the camera's A-GPS ("assist data") endpoints, which warm up
// the camera's own GPS receiver and are independent of geotagging.
//
// See olympus_gps_protocol.md for the full protocol writeup this implements.
//
// Typical use:
//
//	cam := olympus.NewCamera("")            // connected to the camera's wifi
//	if err := cam.LoadCommandList(ctx); err != nil { ... }
//	points, err := olympus.ParseGPX("hike.gpx")
//	n, err := olympus.NewGPS(cam).Geotag(ctx, points, olympus.GeotagOptions{})
package olympus

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Point is a single track point.
type Point struct {
	// Lat is the latitude in decimal degrees (positive North).
	Lat float64
	// Lon is the longitude in decimal degrees (positive East).
	Lon float64
	// Time is the fix time. It is converted to UTC for the NMEA sentences; the
	// camera matches it against each photo's EXIF capture time, so it must be
	// the real time the point was recorded.
	Time time.Time
}

// Checksum returns the NMEA checksum hex digits for sentence: the XOR of every
// character strictly between '$' and '*' (the leading '$' and anything from '*'
// on are ignored).
//
// The app emits this lowercase and without zero padding (Java
// Integer.toHexString), e.g. "a" or "4f". The camera accepts that, and we
// reproduce it for byte-for-byte fidelity. Standard NMEA tools expect two
// uppercase digits; upper-case and zero-pad before feeding this output to one.
func Checksum(sentence string) string {
	body := strings.TrimPrefix(sentence, "$")
	if star := strings.IndexByte(body, '*'); star != -1 {
		body = body[:star]
	}
	var sum byte
	for i := 0; i < len(body); i++ {
		sum ^= body[i]
	}
	return fmt.Sprintf("%x", sum) // lowercase, not zero-padded - as the app does
}

// degToDDMM converts decimal degrees to the NMEA ddmm.mmmm form. degDigits is 2
// for latitude (ddmm.mmmm) and 3 for longitude (dddmm.mmmm). The caller uses the
// sign of value for the hemisphere.
func degToDDMM(value float64, degDigits int) string {
	av := math.Abs(value)
	degrees := int(av)
	minutes := (av - float64(degrees)) * 60.0
	// Guard against 59.99996 -> "60.0000" rounding rolling into the next degree.
	if math.Round(minutes*1e4)/1e4 >= 60.0 {
		degrees++
		minutes = 0.0
	}
	return fmt.Sprintf("%0*d%07.4f", degDigits, degrees, minutes)
}

// PointToNMEA renders one Point as a $GPGGA + $GPRMC pair: two CRLF-terminated
// sentences matching the app's exact field layout. All non-positional fields are
// the same fixed placeholders the app sends; only position and time carry
// information.
func PointToNMEA(p Point) string {
	t := p.Time.UTC()

	lat := degToDDMM(p.Lat, 2) // ddmm.mmmm
	lon := degToDDMM(p.Lon, 3) // dddmm.mmmm
	ns, ew := "N", "E"
	if p.Lat < 0 {
		ns = "S"
	}
	if p.Lon < 0 {
		ew = "W"
	}

	hhmmss := t.Format("150405")
	tenths := t.Nanosecond() / 100000000 // "hhmmss.s"
	ddmmyy := t.Format("020106")

	gga := fmt.Sprintf("$GPGGA,%s.%d,%s,%s,%s,%s,1,00,00.00,0.0,M,0,M,0,*",
		hhmmss, tenths, lat, ns, lon, ew)
	rmc := fmt.Sprintf("$GPRMC,%s,A,%s,%s,%s,%s,000.0,000.0,%s,00,*",
		hhmmss, lat, ns, lon, ew, ddmmyy)

	return gga + Checksum(gga) + "\r\n" + rmc + Checksum(rmc) + "\r\n"
}

// TrackToNMEA renders a whole track to one NMEA string ($GPGGA+$GPRMC per point).
func TrackToNMEA(points []Point) string {
	var b strings.Builder
	for _, p := range points {
		b.WriteString(PointToNMEA(p))
	}
	return b.String()
}

// chunk splits points into slices of at most size elements.
func chunk(points []Point, size int) [][]Point {
	if size <= 0 {
		return [][]Point{points}
	}
	var chunks [][]Point
	for i := 0; i < len(points); i += size {
		end := min(i+size, len(points))
		chunks = append(chunks, points[i:end])
	}
	return chunks
}
