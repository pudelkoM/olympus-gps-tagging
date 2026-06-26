"""
olympuswifi.gps - phone -> camera GPS geotagging for wifi Olympus / OM System
cameras, reverse-engineered from the OM Image Share / OI.Share Android app
(package com.omdigitalsolutions.oishare).

This is the missing counterpart to ``log2gpx.py``.  ``log2gpx.py`` reads the
NMEA ``.LOG`` files the *camera* records and turns them into GPX.  This module
goes the other way: it takes a GPS track from the *phone* (or any source) and

  1. writes latitude/longitude into the EXIF of the photos already on the
     camera's card (``req_attachexifgps.cgi``), and
  2. optionally stores the track as a ``.LOG`` on the card
     (``req_storegpsinfo.cgi``), exactly as the app's "Add geotag" flow does.

It also exposes the camera's A-GPS ("assist data") endpoints, which warm up the
camera's own GPS receiver and are independent of geotagging.

See ``olympus_gps_protocol.md`` for the full protocol writeup this implements.

Transport note
--------------
``OlympusCamera.send_command`` only sets ``Content-Type: text/plain;charset=
utf-8`` when the POST body begins with ``<?xml `` (see camera.py).  The GPS
upload bodies are raw NMEA, not XML, so this module issues the uploads itself
using the camera's ``URL_PREFIX`` and ``HEADERS`` and sets the content type
explicitly - that is what the app does on the wire.

Typical use
-----------
    from olympuswifi.camera import OlympusCamera
    from olympuswifi.gps import OlympusGPS, parse_gpx

    camera = OlympusCamera()                 # connected to the camera's wifi
    gps    = OlympusGPS(camera)
    points = parse_gpx("hike.gpx")
    n = gps.geotag(points)                   # also stores the .LOG by default
    print(f"{n} photo(s) geotagged")
"""

import datetime
import re
import sys
import xml.etree.ElementTree as ElementTree
from dataclasses import dataclass
from typing import Callable, Iterable, List, Optional, Sequence, Tuple

import requests

# Drop this file into src/olympuswifi/ and the relative import is used; if run
# from a checkout / standalone, fall back to a top-level import.
try:
    from .camera import OlympusCamera, RequestError, ResultError
except ImportError:  # pragma: no cover - convenience for standalone use
    try:
        from camera import OlympusCamera, RequestError, ResultError
    except ImportError:
        OlympusCamera = object  # type: ignore

        class RequestError(Exception):
            pass

        class ResultError(Exception):
            pass


# Support function the camera must advertise in get_commandlist, plus the
# commands the app additionally checks for, before it offers the geotag UI.
GPSLINK_SUPPORT_FUNC = "gpslink"
REQUIRED_GPS_COMMANDS = (
    "get_agpsinfo",
    "send_agpsassistdata",
    "update_agpsassistdata",
    "check_gpsrecording",
    "get_gpsloglist",
    "get_gpsimglist",
    "get_gpsrecordinglog",
)

# Camera-side error code that the app treats as non-fatal for req_storegpsinfo
# (the EXIF geotagging in phase 1 has already happened at that point).
STOREGPSINFO_SOFT_ERROR = 4001

# Header lines the app strips off a local .LOG before sending its NMEA body.
_LOG_HEADER_PREFIXES = ("@Olympus", "@OM Digital Solutions")


@dataclass
class GpsPoint:
    """A single track point.

    :param lat: latitude in decimal degrees (positive North).
    :param lon: longitude in decimal degrees (positive East).
    :param time: the fix time.  May be timezone-aware (recommended) or naive.
                 It is converted to UTC for the NMEA sentences; the camera
                 matches this against each photo's EXIF capture time, so it must
                 be the real time the point was recorded.
    """

    lat: float
    lon: float
    time: datetime.datetime


# ---------------------------------------------------------------------------
# NMEA generation (mirrors LocationToNmea in the app's j6.b)
# ---------------------------------------------------------------------------

def nmea_checksum(sentence: str) -> str:
    """Return the NMEA checksum hex digits for ``sentence``.

    XOR of every character strictly between ``$`` and ``*`` (the leading ``$``
    and anything from ``*`` on are ignored).

    The app emits this **lowercase and without zero padding**
    (Java ``Integer.toHexString``), e.g. ``a`` or ``4f``.  The camera accepts
    that, and we reproduce it for byte-for-byte fidelity.  Standard NMEA tools
    expect two uppercase digits; if you ever feed this output to such a tool,
    upper-case and zero-pad it (``f"{int(cs,16):02X}"``).
    """
    body = sentence
    if body.startswith("$"):
        body = body[1:]
    star = body.find("*")
    if star != -1:
        body = body[:star]
    checksum = 0
    for ch in body:
        checksum ^= ord(ch)
    return format(checksum, "x")  # lowercase, not zero-padded - as the app does


def _deg_to_ddmm(value: float, deg_digits: int) -> Tuple[str, float]:
    """Convert decimal degrees to NMEA ``ddmm.mmmm`` form.

    Returns ``(string, abs_value)``; the caller uses the sign of ``value`` for
    the hemisphere.  ``deg_digits`` is 2 for latitude (``ddmm.mmmm``) and 3 for
    longitude (``dddmm.mmmm``).
    """
    av = abs(value)
    degrees = int(av)
    minutes = (av - degrees) * 60.0
    # Guard against 59.99996 -> "60.0000" rounding rolling into the next degree.
    if round(minutes, 4) >= 60.0:
        degrees += 1
        minutes = 0.0
    return f"{degrees:0{deg_digits}d}{minutes:07.4f}", av


def point_to_nmea(point: GpsPoint) -> str:
    """Render one :class:`GpsPoint` as a ``$GPGGA`` + ``$GPRMC`` pair.

    Two CRLF-terminated sentences, matching the app's exact field layout. All
    non-positional fields are the same fixed placeholders the app sends; only
    position and time carry information.
    """
    t = point.time
    if t.tzinfo is not None:
        t = t.astimezone(datetime.timezone.utc)
    # else: assume the naive datetime is already UTC.

    lat_str, _ = _deg_to_ddmm(point.lat, 2)   # ddmm.mmmm
    lon_str, _ = _deg_to_ddmm(point.lon, 3)   # dddmm.mmmm
    ns = "S" if point.lat < 0 else "N"
    ew = "W" if point.lon < 0 else "E"

    hhmmss = t.strftime("%H%M%S")
    hhmmss_s = f"{hhmmss}.{t.microsecond // 100000}"   # tenths, as "hhmmss.s"
    ddmmyy = t.strftime("%d%m%y")

    gga = (f"$GPGGA,{hhmmss_s},{lat_str},{ns},{lon_str},{ew},"
           f"1,00,00.00,0.0,M,0,M,0,*")
    rmc = (f"$GPRMC,{hhmmss},A,{lat_str},{ns},{lon_str},{ew},"
           f"000.0,000.0,{ddmmyy},00,*")
    gga += nmea_checksum(gga)
    rmc += nmea_checksum(rmc)
    return f"{gga}\r\n{rmc}\r\n"


def track_to_nmea(points: Iterable[GpsPoint]) -> str:
    """Render a whole track to one NMEA string ($GPGGA+$GPRMC per point)."""
    return "".join(point_to_nmea(p) for p in points)


def _chunk(seq: Sequence, size: int) -> List[Sequence]:
    if size <= 0:
        return [seq]
    return [seq[i:i + size] for i in range(0, len(seq), size)]


# ---------------------------------------------------------------------------
# Parsers for common track sources
# ---------------------------------------------------------------------------

def parse_gpx(path: str) -> List[GpsPoint]:
    """Parse a GPX file into :class:`GpsPoint` objects (namespace-agnostic)."""
    tree = ElementTree.parse(path)
    points: List[GpsPoint] = []
    for el in tree.getroot().iter():
        tag = el.tag.rsplit("}", 1)[-1]
        if tag not in ("trkpt", "rtept", "wpt"):
            continue
        lat = el.get("lat")
        lon = el.get("lon")
        if lat is None or lon is None:
            continue
        when: Optional[datetime.datetime] = None
        for child in el:
            if child.tag.rsplit("}", 1)[-1] == "time" and child.text:
                when = _parse_iso8601(child.text.strip())
                break
        if when is None:
            continue  # without a timestamp the camera cannot match a photo
        points.append(GpsPoint(float(lat), float(lon), when))
    points.sort(key=lambda p: p.time)
    return points


def _parse_iso8601(text: str) -> datetime.datetime:
    # GPX times are UTC, usually "...Z"; tolerate an explicit offset too.
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    try:
        dt = datetime.datetime.fromisoformat(text)
    except ValueError:
        # strip fractional seconds if fromisoformat is unhappy with them
        dt = datetime.datetime.fromisoformat(re.sub(r"\.\d+", "", text))
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=datetime.timezone.utc)
    return dt


# ---------------------------------------------------------------------------
# The camera client
# ---------------------------------------------------------------------------

class OlympusGPS:
    """GPS / geotag operations layered on top of an :class:`OlympusCamera`.

    :param camera: a connected ``OlympusCamera`` instance.  Only its
        ``URL_PREFIX``, ``HEADERS``, ``get_supported()`` and ``get_commands()``
        are used, so any object exposing those works (handy for testing).
    """

    NMEA_CONTENT_TYPE = "text/plain;charset=utf-8"
    AGPS_CONTENT_TYPE = "application/octet-stream"

    def __init__(self, camera: "OlympusCamera"):
        self.camera = camera
        self.url_prefix = getattr(camera, "URL_PREFIX", "http://192.168.0.10/")
        self.headers = dict(getattr(camera, "HEADERS",
                                    {"Host": "192.168.0.10",
                                     "User-Agent": "OI.Share v2"}))

    # -- capability check ---------------------------------------------------

    def is_supported(self) -> bool:
        """True if this camera advertises the geotag/GPS-link feature."""
        try:
            supported = self.camera.get_supported()
            commands = self.camera.get_commands()
        except Exception:
            return False
        if GPSLINK_SUPPORT_FUNC not in supported:
            return False
        return all(cmd in commands for cmd in REQUIRED_GPS_COMMANDS)

    # -- low-level HTTP (kept separate from send_command on purpose) ---------

    def _get(self, command: str, **params) -> requests.Response:
        url = f"{self.url_prefix}{command}.cgi"
        resp = requests.get(url, headers=self.headers, params=params)
        return resp

    def _post(self, command: str, body, content_type: str,
              **params) -> requests.Response:
        url = f"{self.url_prefix}{command}.cgi"
        headers = dict(self.headers)
        headers["Content-Type"] = content_type
        data = body.encode("utf-8") if isinstance(body, str) else body
        resp = requests.post(url, headers=headers, params=params, data=data)
        return resp

    @staticmethod
    def _first_int(xml_text: str, tag: str) -> Optional[int]:
        """Pull the integer out of a ``<tag>N</tag>`` reply."""
        m = re.search(rf"<{tag}>\s*(-?\d+)\s*</{tag}>", xml_text)
        if m:
            return int(m.group(1))
        # Some firmwares answer with a bare number or attribute; be lenient.
        m = re.search(r"(-?\d+)", xml_text)
        return int(m.group(1)) if m else None

    # -- queries ------------------------------------------------------------

    def get_div_unit(self) -> int:
        """Max number of track *points* the camera accepts per upload POST."""
        val = self._first_int(self._get("get_gpsdivunit").text, "divunit")
        if not val or val <= 0:
            raise RequestError("camera did not return a usable <divunit>")
        return val

    def get_unused_capacity(self) -> int:
        """Free space on the card in bytes."""
        val = self._first_int(self._get("get_unusedcapacity").text, "unused")
        return val if val is not None else 0

    def get_dcf_file_num(self) -> int:
        """Number of DCF (photo/movie) files on the card."""
        val = self._first_int(self._get("get_dcffilenum").text, "dcffile")
        return val if val is not None else 0

    def set_target_slot(self, slot: int) -> None:
        """Select card slot ``slot`` (1 or 2) on dual-slot bodies."""
        if slot not in (1, 2):
            raise ValueError("slot must be 1 or 2")
        self._get("set_playtargetslot", targetslot=slot)

    # -- the geotag flow ----------------------------------------------------

    @staticmethod
    def _resolve_progress(progress) -> Callable[[int, int, int, int], None]:
        """Normalise the ``progress`` argument into a single callback.

        The returned callable is invoked as ``emit(index, total, n_points,
        geotagged_so_far)`` once per attached chunk.  ``index == -1`` is a
        sentinel used to emit the "forced past the capability check" warning.
        """
        if callable(progress):
            return progress
        if not progress:
            return lambda *_: None

        def _printer(index: int, total: int, n_points: int,
                     geotagged: int) -> None:
            if index == -1:
                print(f"warning: camera does not advertise "
                      f"'{GPSLINK_SUPPORT_FUNC}'; proceeding anyway (force=True)",
                      file=sys.stderr)
                return
            bar_width = 20
            filled = int(bar_width * index / total) if total else bar_width
            bar = "#" * filled + "-" * (bar_width - filled)
            print(f"\rreq_attachexifgps [{bar}] chunk {index}/{total} "
                  f"({n_points} pt) - {geotagged} photo(s) geotagged",
                  end="" if index < total else "\n", file=sys.stderr,
                  flush=True)

        return _printer

    def geotag(self, points: Sequence[GpsPoint], store: bool = True,
               slot: Optional[int] = None,
               track_base_time: Optional[datetime.datetime] = None,
               check_capacity: bool = True, force: bool = False,
               progress=True) -> int:
        """Write the track into the photos' EXIF (and optionally store it).

        Reproduces the app's two-phase sequence:

        * **Phase 1** POST ``req_attachexifgps`` for every chunk - this is what
          actually geotags the pictures.  The per-chunk CSV replies are tallied
          to a "photos geotagged" count.
        * **Phase 2** (when ``store`` is true, the app's default) POST
          ``req_storegpsinfo`` for every chunk - ``mode=new`` for the first,
          ``mode=append`` after - archiving the track as a ``.LOG`` on the card.

        :param points: the track, ordered or not (it is rendered as given).
        :param store: also persist the track on the card (app default: True).
        :param slot: select this card slot first, if given.
        :param track_base_time: value behind the ``date=`` param of
            ``req_storegpsinfo`` (local time, formatted ``yyyyMMddHHmmss``).
            Defaults to the earliest point's time in local time.
        :param check_capacity: refuse to upload when the NMEA is larger than the
            card's free space, as the app does.
        :param force: skip the ``gpslink`` capability check.  By default
            :meth:`geotag` refuses to run on a camera that does not advertise
            the GPS-link feature; set ``force=True`` to try anyway (useful for
            firmware that supports the endpoints without advertising them).
        :param progress: per-chunk progress reporting for phase 1.  ``True``
            (default) prints to stderr; ``False``/``None`` is silent; or pass a
            callable ``progress(chunk_index, total_chunks, points_in_chunk,
            geotagged_so_far)`` to handle it yourself.
        :returns: number of photos the camera reported as geotagged.
        """
        if not points:
            return 0

        emit = self._resolve_progress(progress)

        if not self.is_supported():
            if not force:
                raise RequestError(
                    "camera does not advertise the GPS-link feature "
                    f"('{GPSLINK_SUPPORT_FUNC}'); pass force=True to override")
            emit(-1, 0, 0, 0)  # signals the "forced anyway" warning line

        if slot is not None:
            self.set_target_slot(slot)

        # sanity / progress only - the app queries it but does not gate on it
        try:
            self.get_dcf_file_num()
        except Exception:
            pass

        div = self.get_div_unit()
        chunks = _chunk(list(points), div)

        if check_capacity:
            nbytes = sum(len(point_to_nmea(p).encode("utf-8")) for p in points)
            free = self.get_unused_capacity()
            if free and nbytes > free:
                raise RequestError(
                    f"track is {nbytes} bytes but only {free} bytes free on "
                    f"the card; free space or pass check_capacity=False")

        # Phase 1: geotag every chunk.
        geotagged = 0
        total = len(chunks)
        for i, ch in enumerate(chunks, start=1):
            resp = self._post("req_attachexifgps", track_to_nmea(ch),
                              self.NMEA_CONTENT_TYPE)
            if resp.status_code not in (200, 202):
                raise ResultError(
                    f"req_attachexifgps failed: HTTP {resp.status_code} "
                    f"{resp.text.strip()[:200]}", resp)
            geotagged += self._count_geotagged(resp.text)
            emit(i, total, len(ch), geotagged)

        # Phase 2: persist the track (optional, but on by default like the app).
        if store:
            base = track_base_time or min(p.time for p in points)
            if base.tzinfo is not None:
                base = base.astimezone()        # camera files it under local time
            date = base.strftime("%Y%m%d%H%M%S")
            for i, ch in enumerate(chunks):
                mode = "new" if i == 0 else "append"
                resp = self._post("req_storegpsinfo", track_to_nmea(ch),
                                  self.NMEA_CONTENT_TYPE, mode=mode, date=date)
                if resp.status_code not in (200, 202):
                    code = self._first_int(resp.text, "code")
                    if code == STOREGPSINFO_SOFT_ERROR:
                        continue   # non-fatal; EXIF was already written above
                    raise ResultError(
                        f"req_storegpsinfo({mode}) failed: HTTP "
                        f"{resp.status_code} {resp.text.strip()[:200]}", resp)
        return geotagged

    @staticmethod
    def _count_geotagged(csv_text: str) -> int:
        """Count successfully geotagged photos in a req_attachexifgps reply.

        The reply is CSV with a header line (skipped).  A row counts when field
        index 2 (the DCF file number) is present and not ``"0"``.
        """
        count = 0
        lines = csv_text.replace("\r\n", "\n").split("\n")
        for line in lines[1:]:          # skip header
            if not line.strip():
                continue
            fields = line.split(",")
            if len(fields) > 2 and fields[2].strip() not in ("", "0"):
                count += 1
        return count

    # -- A-GPS (assist data) - independent of geotagging --------------------

    def get_agps_info(self) -> str:
        """Return the camera's current assist-data validity reply (raw text)."""
        return self._get("get_agpsinfo").text

    def send_agps_assist_data(self, blob: bytes,
                              chunk_size: int = 0) -> None:
        """Upload a binary A-GPS assist blob (octet-stream).

        The app fetches this blob from OM's servers and forwards it verbatim;
        this method just sends bytes you already have.  Pass ``chunk_size`` > 0
        to split a large blob across several POSTs the way the app does.
        """
        if chunk_size and chunk_size > 0:
            pieces = [blob[i:i + chunk_size]
                      for i in range(0, len(blob), chunk_size)]
        else:
            pieces = [blob]
        for piece in pieces:
            resp = self._post("send_agpsassistdata", piece,
                              self.AGPS_CONTENT_TYPE)
            if resp.status_code not in (200, 202):
                raise ResultError(
                    f"send_agpsassistdata failed: HTTP {resp.status_code}",
                    resp)

    def update_agps_expiration(self, expiration: datetime.date) -> None:
        """Set the assist-data expiry (``expiration-date=yyyyMMdd``, local)."""
        self._get("update_agpsassistdata",
                  **{"expiration-date": expiration.strftime("%Y%m%d")})


# ---------------------------------------------------------------------------
# CLI - mirrors the spirit of the library's other entry points
# ---------------------------------------------------------------------------

def main(argv: Optional[List[str]] = None) -> int:
    import argparse

    parser = argparse.ArgumentParser(
        description="Geotag photos on a wifi Olympus/OM camera from a GPS "
                    "track on this machine (phone->camera direction).")
    parser.add_argument("track", help="GPX file with timestamped track points")
    parser.add_argument("--no-store", action="store_true",
                        help="only write EXIF; do not archive the .LOG on card")
    parser.add_argument("--slot", type=int, choices=(1, 2),
                        help="select this card slot first (dual-slot bodies)")
    parser.add_argument("--force", action="store_true",
                        help="skip the gpslink capability check and try anyway")
    parser.add_argument("--quiet", action="store_true",
                        help="suppress per-chunk progress output")
    parser.add_argument("--nmea-out",
                        help="write the generated NMEA here and exit (offline; "
                             "does not contact the camera)")
    args = parser.parse_args(argv)

    points = parse_gpx(args.track)
    if not points:
        print("No timestamped track points found.", file=sys.stderr)
        return 2

    if args.nmea_out:
        with open(args.nmea_out, "w", newline="") as fh:
            fh.write(track_to_nmea(points))
        print(f"Wrote {len(points)} points of NMEA to {args.nmea_out}")
        return 0

    camera = OlympusCamera()
    gps = OlympusGPS(camera)
    if not gps.is_supported() and not args.force:
        print("This camera does not advertise the GPS-link feature; "
              "re-run with --force to try anyway.", file=sys.stderr)
        return 1

    n = gps.geotag(points, store=not args.no_store, slot=args.slot,
                   force=args.force, progress=not args.quiet)
    print(f"{n} photo(s) geotagged from {len(points)} track point(s).")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
