# Olympus / OM System "GPS link" protocol (reverse-engineered)

This documents the camera-side Wi‑Fi protocol used by the **OM Image Share /
OI.Share** Android app (analysed: `OM_Image_Share_1_2_3`, package
`com.omdigitalsolutions.oishare`) to (a) write the phone's GPS track into the
EXIF of photos already on the camera card, and (b) keep the camera's built‑in
GPS receiver warm via A‑GPS assist data.

It fills the gap left open by `joergmlpts/olympus-wifi`, whose `log2gpx.py`
only covers the *opposite* direction (reading the NMEA `.LOG` files the camera
records itself). Everything below is the **phone → camera** direction.

All endpoints live on the camera's Wi‑Fi AP at `http://192.168.0.10/` and share
the same transport as the rest of the OPC protocol.

---

## 1. Transport

Identical to the commands already documented in `camera.py`:

| | |
|---|---|
| Base URL | `http://192.168.0.10/` |
| Endpoint shape | `<command>.cgi`, query args in the URL |
| Required header | `User-Agent: OI.Share v2` |
| Query commands | HTTP `GET` |
| Upload commands | HTTP `POST` |

Content types observed for the upload commands (this is the one place the GPS
commands differ from the XML commands in the existing library):

* `req_storegpsinfo.cgi`, `req_attachexifgps.cgi` → body sent as
  `Content-Type: text/plain;charset=utf-8`. The body is raw NMEA text.
* `send_agpsassistdata.cgi` → body sent as
  `Content-Type: application/octet-stream`. The body is the raw binary assist
  blob.

No other headers are set for these requests (the `x-api-key` /
`X-OISHARE-CLIENT` headers seen elsewhere in the app are only added for its
cloud endpoints, never for the camera).

---

## 2. Capability detection

The app only exposes the geotag feature when the camera advertises the support
function **`gpslink`** in `get_commandlist`, *and* the command list contains all
of:

```
get_agpsinfo  send_agpsassistdata  update_agpsassistdata
check_gpsrecording  get_gpsloglist  get_gpsimglist  get_gpsrecordinglog
```

In `olympus-wifi` terms: check `'gpslink' in camera.get_supported()` and that
the relevant command names are keys of `camera.get_commands()`.

---

## 3. Endpoint reference

### Query endpoints (GET, no body)

| Endpoint | Returns | Notes |
|---|---|---|
| `get_gpsdivunit.cgi` | `<divunit>N</divunit>` | **chunk size** — max track points the camera accepts per upload (see §4). |
| `get_dcffilenum.cgi` | `<dcffile>N</dcffile>` | number of DCF (photo/movie) files on the card. |
| `get_unusedcapacity.cgi` | `<unused>N</unused>` | free space in bytes; the app refuses to upload if the local log file is larger. |
| `check_gpsrecording.cgi` | recording state | non‑zero while the camera is recording its own GPS log. |
| `check_snsrecording.cgi` | recording state | same, for the sensor (`.SNS`) log. |
| `check_mountmedia.cgi` | media state | card mounted / writable. |
| `get_gpsloglist.cgi` | list | GPS `.LOG` files the camera itself recorded. |
| `get_snsloglist.cgi` | list | sensor logs. |
| `set_playtargetslot.cgi?targetslot=N` | — | select card slot `N` (1 or 2) on dual‑slot bodies before the above. |

### Upload endpoints

#### `req_attachexifgps.cgi` — write GPS into photo EXIF

```
POST /req_attachexifgps.cgi
Content-Type: text/plain;charset=utf-8

<NMEA chunk>            # $GPGGA + $GPRMC pairs, CRLF separated (see §5)
```

This is the operation that actually geotags the pictures. The camera matches
each track point's timestamp against the capture time stored in each photo's
EXIF and writes latitude/longitude/altitude into the matching files.

**Response** is a small CSV report, one line per processed entry (line 0 is a
header that the app skips):

```
<header line>
<field0>,<field1>,<dcffile_no>,...
...
```

The app counts a photo as successfully geotagged when **field index 2**
(the DCF file number) is present and not `"0"`. Summing that across all chunks
gives the "N photos geotagged" total shown to the user.

#### `req_storegpsinfo.cgi` — persist the track on the card

```
POST /req_storegpsinfo.cgi?mode=<mode>&date=<yyyyMMddHHmmss>
Content-Type: text/plain;charset=utf-8

<NMEA chunk>
```

Optionally saves the uploaded track as a `.LOG` file on the camera's card (so it
shows up later under the camera's own GPS log list). Parameters:

* `mode` — `new` for the **first** chunk (creates/overwrites the stored log),
  `append` for every chunk after that.
* `date` — the track's base date‑time as a 14‑digit **local**-time string
  `yyyyMMddHHmmss`. Same value for every chunk of one upload. It is the
  timestamp the camera files the stored log under; the per‑point time of day /
  date still comes from the NMEA itself.

In the app this step is gated by a "store on camera too" flag; the photo‑map
"Add geotag" entry point always passes it as **true**, so a faithful client
should do both phases. A status code of `4001` from this endpoint is treated
specially by the app (storage full / already exists) and is not a hard error.

### A‑GPS endpoints (warm the camera's own GPS — independent of geotagging)

| Endpoint | Method | Body / args |
|---|---|---|
| `get_agpsinfo.cgi` | GET | — — returns the validity/expiration of the assist data currently on the camera. |
| `send_agpsassistdata.cgi` | POST | raw `application/octet-stream` assist blob (uploaded one downloaded chunk at a time). |
| `update_agpsassistdata.cgi?expiration-date=<yyyyMMdd>` | GET | sets the expiry date (8‑digit local date) after all assist chunks are sent. |

The assist blob itself is fetched by the app from OM's servers (cached locally as
`AGPS_DATA_*` files) and merely forwarded to the camera verbatim; the camera
protocol only sees the three calls above.

---

## 4. The geotag sequence (state machine)

Reconstructed from `track.b` (orchestrator) + `n6.d` (HTTP) + their callbacks.
Wi‑Fi connection to the camera is assumed already established.

```
1.  get_dcffilenum.cgi          -> photo count (sanity / progress only)
2.  get_unusedcapacity.cgi      -> ensure <unused> >= size(local .LOG)
3.  get_gpsdivunit.cgi          -> divUnit = max track points per POST

    split the local NMEA log into chunks of `divUnit` track points
    (= 2*divUnit NMEA sentences, since each point is a $GPGGA + $GPRMC pair)

4.  PHASE 1 — geotag, for every chunk in order:
        POST req_attachexifgps.cgi   (body = chunk)
        accumulate "geotagged" count from each CSV response

5.  PHASE 2 — persist (only if "store on camera" is on):
        first chunk:  POST req_storegpsinfo.cgi?mode=new&date=<base>   (body = chunk)
        next chunks:  POST req_storegpsinfo.cgi?mode=append&date=<base>
```

Notes / gotchas:

* Phase 1 (`req_attachexifgps`) is what writes EXIF; phase 2
  (`req_storegpsinfo`) only archives the track. They run **attach‑all‑then‑
  store‑all**, not interleaved.
* `divUnit` is queried, not assumed — different bodies report different limits.
* Before uploading, the app strips a leading header line if the file starts with
  `@Olympus` or `@OM Digital Solutions`; only the NMEA sentences are sent.

---

## 5. NMEA wire format (what goes in the upload body)

Each GPS fix becomes **two** sentences, CRLF‑terminated, in this exact shape
(produced by `LocationToNmea` in `j6.b`):

```
$GPGGA,<hhmmss.s>,<ddmm.mmmm>,<N|S>,<dddmm.mmmm>,<E|W>,1,00,00.00,0.0,M,0,M,0,*<cs>\r\n
$GPRMC,<hhmmss>,A,<ddmm.mmmm>,<N|S>,<dddmm.mmmm>,<E|W>,000.0,000.0,<ddmmyy>,00,*<cs>\r\n
```

Field details:

* **Latitude** `ddmm.mmmm` — degrees + decimal minutes, integer part zero‑padded
  to 4 digits, 4 fractional digits. `N`/`S` from the sign.
* **Longitude** `dddmm.mmmm` — same but zero‑padded to 5 integer digits. `E`/`W`.
  (The app derives these via `android.location.Location.convert(x, FORMAT_MINUTES)`
  then reformats, so any standard decimal‑degrees → ddmm.mmmm conversion matches.)
* **Time** is taken from the device clock **in UTC/GMT** at the moment the fix is
  logged — *not* from the fix's own timestamp. `$GPGGA` uses `hhmmss.s` (tenths),
  `$GPRMC` uses `hhmmss`, and the `$GPRMC` date field is `ddmmyy` (also GMT).
  Because the timestamp is wall‑clock, the phone and camera clocks must agree for
  matching to land on the right photos. Note this is the app's *live‑logging*
  behaviour, where wall‑clock time and the fix time coincide. When replaying an
  already‑recorded track (the geotag use case), each sentence must carry **that
  point's own UTC time**, since the camera matches the NMEA time against each
  photo's EXIF capture time — stamping every point with "now" would match
  nothing. The companion `olympus` package does this.
* Everything else is a fixed placeholder: GGA fix‑quality `1`, sats `00`, HDOP
  `00.00`, altitude `0.0 M`, geoid `0 M`, DGPS age `0`; RMC status `A`, speed
  `000.0`, course `000.0`, magnetic variation `00`.
* **Checksum** `<cs>`: XOR of every character between `$` and `*` (standard NMEA),
  but emitted by the app as **lowercase, not zero‑padded**
  (`Integer.toHexString`), e.g. `*a` or `*4f`. The camera accepts this; a
  conventional two‑digit uppercase checksum is the safer choice for a
  reimplementation but the app's exact output is known‑good.

> Caution: this is **not** the same checksum convention as the camera's *own*
> `.LOG` files parsed by `log2gpx.py` (which that script reads with a seed of 8
> up to the last comma). The two directions use different rules; don't reuse one
> validator for the other.

---

## 6. Minimal client recipe

```
connect to camera Wi-Fi (192.168.0.10)
assert 'gpslink' supported and the gps commands exist
slot select if dual-slot:   GET set_playtargetslot.cgi?targetslot=1
div = int(GET get_gpsdivunit.cgi  -> <divunit>)
free = int(GET get_unusedcapacity.cgi -> <unused>);  assert free >= len(nmea_bytes)

points = [ (gpgga_line, gprmc_line), ... ]              # your track, as NMEA
chunks = [ points[i:i+div] for i in range(0, len(points), div) ]

for ch in chunks:                                        # PHASE 1: geotag
    POST req_attachexifgps.cgi   body="".join(l+"\r\n" for p in ch for l in p)

for i, ch in enumerate(chunks):                          # PHASE 2: persist (optional)
    mode = "new" if i == 0 else "append"
    POST req_storegpsinfo.cgi?mode={mode}&date={yyyymmddhhmmss}  body=<same chunk>
```

See the companion `olympus` Go package for a runnable implementation, and
`README.md` for the command-line tool built on it.
