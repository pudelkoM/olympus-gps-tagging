// Command olympus-gps-tagging geotags photos on a wifi Olympus/OM camera from a
// GPS track on this machine (the phone -> camera direction).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/pudelkoM/olympus-gps-tagging/olympus"
)

func main() {
	os.Exit(run())
}

func run() int {
	var (
		noStore = flag.Bool("no-store", false, "only write EXIF; do not archive the .LOG on card")
		slot    = flag.Int("slot", 0, "select this card slot (1 or 2) first (dual-slot bodies)")
		force   = flag.Bool("force", false, "skip the gpslink capability check and try anyway")
		quiet   = flag.Bool("quiet", false, "suppress per-chunk progress output")
		nmeaOut = flag.String("nmea-out", "", "write the generated NMEA here and exit (offline; does not contact the camera)")
		host    = flag.String("host", olympus.DefaultBaseURL, "camera base URL")
	)
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(),
			"Geotag photos on a wifi Olympus/OM camera from a GPS track on this\n"+
				"machine (phone->camera direction).\n\n"+
				"Usage: %s [flags] <track.gpx>\n\nFlags:\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() != 1 {
		flag.Usage()
		return 2
	}
	if *slot != 0 && *slot != 1 && *slot != 2 {
		fmt.Fprintln(os.Stderr, "error: -slot must be 1 or 2")
		return 2
	}

	points, err := olympus.ParseGPX(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	if len(points) == 0 {
		fmt.Fprintln(os.Stderr, "No timestamped track points found.")
		return 2
	}

	if *nmeaOut != "" {
		if err := os.WriteFile(*nmeaOut, []byte(olympus.TrackToNMEA(points)), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		fmt.Printf("Wrote %d points of NMEA to %s\n", len(points), *nmeaOut)
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cam := olympus.NewCamera(*host)
	gps := olympus.NewGPS(cam)
	if err := cam.LoadCommandList(ctx); err != nil {
		if !*force {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "warning: could not read the camera's command list (%v); "+
			"proceeding anyway (-force)\n", err)
	} else if !gps.IsSupported() {
		if !*force {
			fmt.Fprintln(os.Stderr, "This camera does not advertise the GPS-link feature; "+
				"re-run with -force to try anyway.")
			return 1
		}
		fmt.Fprintf(os.Stderr, "warning: camera does not advertise 'gpslink'; "+
			"proceeding anyway (-force)\n")
	}

	opts := olympus.GeotagOptions{
		NoStore: *noStore,
		Slot:    *slot,
		Force:   *force,
	}
	if !*quiet {
		opts.Progress = printProgress
	}

	n, err := gps.Geotag(ctx, points, opts)

	// A phase-2 failure is not a failed run: the photos were geotagged before the
	// archival step ran at all. Report it, but report the success too.
	var storeErr *olympus.StoreError
	if errors.As(err, &storeErr) {
		fmt.Printf("%d photo(s) geotagged from %d track point(s).\n", n, len(points))
		fmt.Fprintf(os.Stderr, "\nwarning: the photos were geotagged, but the camera refused to "+
			"archive the track as a .LOG on the card:\n  %v\n", storeErr.Err)
		if storeErr.Code != 0 {
			fmt.Fprintf(os.Stderr, "  (camera error code %d)\n", storeErr.Code)
		}
		fmt.Fprintln(os.Stderr, "Bodies without a built-in GPS receiver have no GPS log to file the track "+
			"into and\nrefuse this step permanently; pass -no-store to skip it. The geotagging "+
			"above is\nunaffected either way.")
		return 0
	}

	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "\ninterrupted after %d photo(s) geotagged.\n", n)
			return 130
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	fmt.Printf("%d photo(s) geotagged from %d track point(s).\n", n, len(points))
	return 0
}

// printProgress renders the per-chunk progress bar for phase 1 on stderr.
func printProgress(index, total, nPoints, geotagged int) {
	const barWidth = 20
	filled := barWidth
	if total > 0 {
		filled = barWidth * index / total
	}
	bar := strings.Repeat("#", filled) + strings.Repeat("-", barWidth-filled)
	end := ""
	if index >= total {
		end = "\n"
	}
	fmt.Fprintf(os.Stderr, "\rreq_attachexifgps [%s] chunk %d/%d (%d pt) - %d photo(s) geotagged%s",
		bar, index, total, nPoints, geotagged, end)
}
