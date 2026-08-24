# olympus-gps-tagging

Phone → camera GPS geotagging for wifi Olympus / OM System cameras, reverse
engineered from the OM Image Share / OI.Share Android app (package
`com.omdigitalsolutions.oishare`).

This is the missing counterpart to [`joergmlpts/olympus-wifi`](https://github.com/joergmlpts/olympus-wifi)'s
`log2gpx.py`. That script reads the NMEA `.LOG` files the *camera* records and
turns them into GPX. This tool goes the other way: it takes a GPS track from
your phone (or any source) and

1. writes latitude/longitude into the EXIF of the photos already on the camera's
   card (`req_attachexifgps.cgi`), and
2. optionally stores the track as a `.LOG` on the card (`req_storegpsinfo.cgi`),
   exactly as the app's "Add geotag" flow does.

It also exposes the camera's A-GPS ("assist data") endpoints, which warm up the
camera's own GPS receiver and are independent of geotagging.

[`olympus_gps_protocol.md`](olympus_gps_protocol.md) is the full protocol
writeup this implements.

## Build

No dependencies beyond the Go standard library — no virtualenv, no `requests`,
no `olympus-wifi` install.

```bash
go build -o olympus-gps-tagging .
```

Or install it onto your `PATH`:

```bash
go install github.com/pudelkoM/olympus-gps-tagging@latest
```

## Use

Connect to the camera's wifi AP, then point the tool at a GPX track:

```bash
./olympus-gps-tagging hike.gpx
```

```
req_attachexifgps [####################] chunk 12/12 (37 pt) - 48 photo(s) geotagged
48 photo(s) geotagged from 431 track point(s).
```

The camera matches each track point's timestamp against each photo's EXIF
capture time, so the camera and the device that recorded the track must agree on
the clock. Track points without a timestamp are skipped.

| Flag | Meaning |
|---|---|
| `-no-store` | only write EXIF; do not archive the `.LOG` on the card |
| `-slot N` | select card slot 1 or 2 first (dual-slot bodies) |
| `-force` | skip the `gpslink` capability check and try anyway |
| `-quiet` | suppress the per-chunk progress output |
| `-nmea-out FILE` | write the generated NMEA to `FILE` and exit; does not contact the camera |
| `-host URL` | camera base URL (default `http://192.168.0.10/`) |

Flags must come before the GPX path.

`-nmea-out` is the offline path: it renders the track to the exact NMEA the
camera would receive, which is useful for inspecting what would be uploaded.

## As a library

The `olympus` package is importable on its own:

```go
cam := olympus.NewCamera("")          // defaults to http://192.168.0.10/
if err := cam.LoadCommandList(ctx); err != nil {
        return err
}
gps := olympus.NewGPS(cam)
if !gps.IsSupported() {
        return errors.New("camera does not advertise the GPS-link feature")
}

points, err := olympus.ParseGPX("hike.gpx")
if err != nil {
        return err
}
n, err := gps.Geotag(ctx, points, olympus.GeotagOptions{})
```

The zero `GeotagOptions` reproduces the app's defaults: archive the `.LOG`, check
the card's free space first, and refuse to run on a camera that does not
advertise `gpslink`. Points can come from anywhere — `olympus.Point` is just a
latitude, a longitude and a time — so `ParseGPX` is a convenience, not a
requirement.

`GPS` also exposes the A-GPS endpoints (`AGPSInfo`, `SendAGPSAssistData`,
`UpdateAGPSExpiration`). The assist blob itself is fetched by the app from OM's
servers and forwarded verbatim; this package sends bytes you already have.

## Notes

* The NMEA on the wire is byte-for-byte what the app sends, including its
  non-standard checksum spelling (lowercase, not zero-padded, e.g. `*a`). See
  §5 of the protocol writeup before feeding this output to a conventional NMEA
  parser.
* `req_attachexifgps` (phase 1) is what writes EXIF; `req_storegpsinfo`
  (phase 2) only archives the track. They run attach-all-then-store-all, not
  interleaved.
* Because phase 1 has already finished by the time phase 2 runs, a phase-2
  failure is reported as a warning and the tool still exits 0 — the photos are
  geotagged either way. The library returns a `*StoreError` for this case, so
  `errors.As` distinguishes it from a phase-1 failure. A `4001` is skipped
  entirely, as the app does, and the remaining chunks are still sent.
* Query parameters go on the wire in the app's order (`?mode=…&date=…`), not
  the sorted order `url.Values.Encode` would produce. Use `olympus.Query` rather
  than `url.Values` when adding endpoints.
* The chunk size is queried from the camera (`get_gpsdivunit.cgi`), never
  assumed — different bodies report different limits.

## Troubleshooting

**"the camera refused to archive the track as a .LOG"** — your photos were
geotagged; only the optional archival step failed. Use `-no-store` and the run
stays clean.

This is expected on a body with no built-in GPS receiver, and is not a fault in
the track, the card, or the connection. Confirmed on an **E-M10 Mark II**, which
geotags perfectly while answering:

| Command | Reply |
|---|---|
| `req_attachexifgps.cgi` | works — the photos get their coordinates |
| `req_storegpsinfo.cgi` | HTTP 520, `<errorcode>1004</errorcode>` |
| `check_gpsrecording.cgi` | `<errorcode>1001</errorcode>` |

`check_gpsrecording` is a read-only status query, so the cause is not a full,
unmounted or write-protected card. Both failing commands belong to the camera's
*own* GPS-logging subsystem — the thing a body without a GPS receiver does not
have, and precisely why the phone-side `gpslink` flow exists for it. Issuing
`switch_cammode.cgi?mode=play` first does not change the outcome, so it is not a
camera-mode precondition either. The commands are still listed in
`get_commandlist`, which is why the capability check passes and they only refuse
at call time.

To check what your body reports:

```bash
curl -H 'User-Agent: OI.Share v2' http://192.168.0.10/get_caminfo.cgi
```

## Tests

```bash
go test ./...
```

The NMEA test vectors were generated by the Python implementation this replaces,
so the wire format is verified byte-for-byte. The geotag flow is exercised
against a fake camera that asserts the request sequence, chunking, content types
and query parameters.
