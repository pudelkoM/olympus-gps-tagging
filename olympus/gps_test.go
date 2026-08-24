package olympus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// commandListXML advertises gpslink plus every command in RequiredGPSCommands.
func commandListXML() string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><oi_cmdlist><oi_ver>1.0</oi_ver>`)
	for _, cmd := range append([]string{"get_gpsdivunit", "req_attachexifgps"}, RequiredGPSCommands...) {
		fmt.Fprintf(&b, `<cgi name="%s"><http_method type="get"/></cgi>`, cmd)
	}
	b.WriteString(`<support func="mfshutter"/><support func="gpslink"/></oi_cmdlist>`)
	return b.String()
}

type recordedRequest struct {
	path        string
	query       string
	contentType string
	body        string
}

// fakeCamera serves the endpoints the geotag flow touches and records every
// request it received.
type fakeCamera struct {
	mu       sync.Mutex
	requests []recordedRequest

	divUnit int
	unused  int64
	// attachFn and storeFn return the status and body for the nth call to that
	// endpoint, counting from 1.
	attachFn func(n int) (int, string)
	storeFn  func(n int) (int, string)
}

func (f *fakeCamera) record(r *http.Request) string {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, recordedRequest{
		path:        r.URL.Path,
		query:       r.URL.RawQuery,
		contentType: r.Header.Get("Content-Type"),
		body:        string(body),
	})
	return string(body)
}

func (f *fakeCamera) countOf(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, req := range f.requests {
		if req.path == path {
			n++
		}
	}
	return n
}

func (f *fakeCamera) requestsTo(path string) []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedRequest
	for _, req := range f.requests {
		if req.path == path {
			out = append(out, req)
		}
	}
	return out
}

func newFakeCamera(t *testing.T) (*fakeCamera, *Camera) {
	t.Helper()
	f := &fakeCamera{divUnit: 2, unused: 1 << 20}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		if r.Header.Get("User-Agent") != UserAgent {
			t.Errorf("%s: User-Agent = %q, want %q", r.URL.Path, r.Header.Get("User-Agent"), UserAgent)
		}
		switch r.URL.Path {
		case "/get_commandlist.cgi":
			io.WriteString(w, commandListXML())
		case "/get_gpsdivunit.cgi":
			fmt.Fprintf(w, "<divunit>%d</divunit>", f.divUnit)
		case "/get_unusedcapacity.cgi":
			fmt.Fprintf(w, "<unused>%d</unused>", f.unused)
		case "/get_dcffilenum.cgi":
			io.WriteString(w, "<dcffile>42</dcffile>")
		case "/set_playtargetslot.cgi":
			io.WriteString(w, "<ok/>")
		case "/req_attachexifgps.cgi":
			status, body := f.attachFn(f.countOf("/req_attachexifgps.cgi"))
			w.WriteHeader(status)
			io.WriteString(w, body)
		case "/req_storegpsinfo.cgi":
			status, body := f.storeFn(f.countOf("/req_storegpsinfo.cgi"))
			w.WriteHeader(status)
			io.WriteString(w, body)
		default:
			http.Error(w, "unexpected endpoint "+r.URL.Path, http.StatusNotFound)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Two photos geotagged per chunk (a header line plus three rows, one of which
	// reports DCF file number "0" and does not count).
	f.attachFn = func(int) (int, string) {
		return 200, "no,result,dcf\r\n1,OK,0100\r\n2,OK,0101\r\n3,NG,0\r\n"
	}
	f.storeFn = func(int) (int, string) { return 200, "<ok/>" }

	cam := NewCamera(srv.URL)
	if err := cam.LoadCommandList(context.Background()); err != nil {
		t.Fatalf("LoadCommandList: %v", err)
	}
	return f, cam
}

func testPoints(n int) []Point {
	base := time.Date(2024, 6, 26, 21, 24, 35, 0, time.UTC)
	points := make([]Point, n)
	for i := range points {
		points[i] = Point{47.0 + float64(i)/1000, 8.0, base.Add(time.Duration(i) * time.Second)}
	}
	return points
}

func TestGeotag(t *testing.T) {
	fake, cam := newFakeCamera(t)
	gps := NewGPS(cam)
	points := testPoints(5) // divUnit 2 -> chunks of 2, 2, 1

	var progress [][4]int
	n, err := gps.Geotag(context.Background(), points, GeotagOptions{
		Slot: 2,
		Progress: func(chunk, total, pts, geotagged int) {
			progress = append(progress, [4]int{chunk, total, pts, geotagged})
		},
	})
	if err != nil {
		t.Fatalf("Geotag: %v", err)
	}
	if want := 6; n != want { // 2 per chunk x 3 chunks
		t.Errorf("geotagged = %d, want %d", n, want)
	}

	if got := fake.requestsTo("/set_playtargetslot.cgi"); len(got) != 1 || got[0].query != "targetslot=2" {
		t.Errorf("set_playtargetslot requests = %+v, want one with targetslot=2", got)
	}

	// Phase 1: one POST per chunk, raw NMEA, chunked by divUnit.
	attach := fake.requestsTo("/req_attachexifgps.cgi")
	if len(attach) != 3 {
		t.Fatalf("req_attachexifgps called %d times, want 3", len(attach))
	}
	for i, req := range attach {
		if req.contentType != nmeaContentType {
			t.Errorf("req_attachexifgps[%d] Content-Type = %q, want %q", i, req.contentType, nmeaContentType)
		}
		if req.query != "" {
			t.Errorf("req_attachexifgps[%d] query = %q, want none", i, req.query)
		}
	}
	if got, want := attach[0].body, TrackToNMEA(points[0:2]); got != want {
		t.Errorf("chunk 0 body = %q, want %q", got, want)
	}
	if got, want := attach[2].body, TrackToNMEA(points[4:5]); got != want {
		t.Errorf("chunk 2 body = %q, want %q", got, want)
	}

	// Phase 2: mode=new for the first chunk, append after, same date throughout.
	store := fake.requestsTo("/req_storegpsinfo.cgi")
	if len(store) != 3 {
		t.Fatalf("req_storegpsinfo called %d times, want 3", len(store))
	}
	date := points[0].Time.Local().Format("20060102150405")
	for i, req := range store {
		mode := "append"
		if i == 0 {
			mode = "new"
		}
		if want := "mode=" + mode + "&date=" + date; req.query != want {
			t.Errorf("req_storegpsinfo[%d] query = %q, want %q", i, req.query, want)
		}
	}
	if got, want := store[1].body, TrackToNMEA(points[2:4]); got != want {
		t.Errorf("store chunk 1 body = %q, want %q", got, want)
	}

	// Phase 1 runs to completion before phase 2 starts.
	var order []string
	for _, req := range fake.requests {
		if req.path == "/req_attachexifgps.cgi" || req.path == "/req_storegpsinfo.cgi" {
			order = append(order, req.path)
		}
	}
	if got := strings.Join(order, " "); got != strings.Join([]string{
		"/req_attachexifgps.cgi", "/req_attachexifgps.cgi", "/req_attachexifgps.cgi",
		"/req_storegpsinfo.cgi", "/req_storegpsinfo.cgi", "/req_storegpsinfo.cgi",
	}, " ") {
		t.Errorf("upload order = %v, want all attaches then all stores", order)
	}

	want := [][4]int{{1, 3, 2, 2}, {2, 3, 2, 4}, {3, 3, 1, 6}}
	if len(progress) != len(want) {
		t.Fatalf("progress calls = %v, want %v", progress, want)
	}
	for i := range want {
		if progress[i] != want[i] {
			t.Errorf("progress[%d] = %v, want %v", i, progress[i], want[i])
		}
	}
}

func TestGeotagNoStore(t *testing.T) {
	fake, cam := newFakeCamera(t)
	if _, err := NewGPS(cam).Geotag(context.Background(), testPoints(3), GeotagOptions{NoStore: true}); err != nil {
		t.Fatalf("Geotag: %v", err)
	}
	if n := fake.countOf("/req_storegpsinfo.cgi"); n != 0 {
		t.Errorf("req_storegpsinfo called %d times with NoStore, want 0", n)
	}
	if n := fake.countOf("/req_attachexifgps.cgi"); n != 2 {
		t.Errorf("req_attachexifgps called %d times, want 2", n)
	}
}

func TestGeotagStoreSoftError(t *testing.T) {
	// 4001 from req_storegpsinfo is non-fatal: EXIF was already written. Real
	// replies open with an XML declaration and spell the element <errorcode>.
	for _, body := range []string{
		"<code>4001</code>",
		"<?xml version=\"1.0\"?>\n<errorcode>4001</errorcode>",
	} {
		fake, cam := newFakeCamera(t)
		fake.storeFn = func(int) (int, string) { return 500, body }
		n, err := NewGPS(cam).Geotag(context.Background(), testPoints(3), GeotagOptions{})
		if err != nil {
			t.Errorf("Geotag: %v, want the 4001 reply %q to be tolerated", err, body)
		}
		if n != 4 {
			t.Errorf("geotagged = %d, want 4", n)
		}
	}

	fake2, cam2 := newFakeCamera(t)
	fake2.storeFn = func(int) (int, string) { return 500, "<code>1234</code>" }
	if _, err := NewGPS(cam2).Geotag(context.Background(), testPoints(3), GeotagOptions{}); err == nil {
		t.Error("expected an error for a non-4001 store failure")
	}
}

// The reply a real body sent when it refused to archive the .LOG: HTTP 520 with
// an <errorcode> element. Phase 1 has already geotagged the photos by then, so
// the count must survive and the failure must be distinguishable from a phase-1
// error.
func TestGeotagStoreErrorIsPartialSuccess(t *testing.T) {
	fake, cam := newFakeCamera(t)
	fake.storeFn = func(int) (int, string) {
		return 520, "<?xml version=\"1.0\"?>\n<errorcode>1004</errorcode>"
	}

	n, err := NewGPS(cam).Geotag(context.Background(), testPoints(3), GeotagOptions{})
	if n != 4 {
		t.Errorf("geotagged = %d, want the 4 photos of phase 1", n)
	}

	var storeErr *StoreError
	if !errors.As(err, &storeErr) {
		t.Fatalf("err = %v (%T), want a *StoreError", err, err)
	}
	if storeErr.Code != 1004 {
		t.Errorf("StoreError.Code = %d, want 1004", storeErr.Code)
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 520 {
		t.Errorf("wrapped error = %v, want an *HTTPError with status 520", err)
	}

	// A phase-1 failure must not be mistaken for one.
	fake2, cam2 := newFakeCamera(t)
	fake2.attachFn = func(int) (int, string) { return 500, "boom" }
	_, err = NewGPS(cam2).Geotag(context.Background(), testPoints(3), GeotagOptions{})
	if errors.As(err, &storeErr) {
		t.Errorf("phase-1 failure reported as a *StoreError: %v", err)
	}
}

func TestGeotagAttachFailureStops(t *testing.T) {
	fake, cam := newFakeCamera(t)
	fake.attachFn = func(n int) (int, string) {
		if n == 1 {
			return 200, "hdr\r\n1,OK,0100\r\n"
		}
		return 503, "camera busy"
	}
	n, err := NewGPS(cam).Geotag(context.Background(), testPoints(5), GeotagOptions{})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("err = %v, want an *HTTPError", err)
	}
	if httpErr.StatusCode != 503 || httpErr.Command != "req_attachexifgps" {
		t.Errorf("err = %+v, want req_attachexifgps / 503", httpErr)
	}
	if n != 1 {
		t.Errorf("geotagged = %d, want the 1 counted before the failure", n)
	}
	if got := fake.countOf("/req_storegpsinfo.cgi"); got != 0 {
		t.Errorf("req_storegpsinfo called %d times after a phase-1 failure, want 0", got)
	}
}

func TestGeotagCapacityCheck(t *testing.T) {
	fake, cam := newFakeCamera(t)
	fake.unused = 10 // far smaller than the track
	gps := NewGPS(cam)

	if _, err := gps.Geotag(context.Background(), testPoints(5), GeotagOptions{}); err == nil {
		t.Error("expected Geotag to refuse a track larger than the free space")
	}
	if n := fake.countOf("/req_attachexifgps.cgi"); n != 0 {
		t.Errorf("uploaded %d chunks despite the capacity check, want 0", n)
	}

	if _, err := gps.Geotag(context.Background(), testPoints(5), GeotagOptions{SkipCapacityCheck: true}); err != nil {
		t.Errorf("Geotag with SkipCapacityCheck: %v", err)
	}
}

func TestGeotagUnsupported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/get_commandlist.cgi":
			// gpslink is absent.
			io.WriteString(w, `<oi_cmdlist><cgi name="get_caminfo"/><support func="mfshutter"/></oi_cmdlist>`)
		case "/get_gpsdivunit.cgi":
			io.WriteString(w, "<divunit>2</divunit>")
		case "/get_unusedcapacity.cgi":
			io.WriteString(w, "<unused>1048576</unused>")
		case "/req_attachexifgps.cgi", "/req_storegpsinfo.cgi":
			io.WriteString(w, "hdr\r\n1,OK,0100\r\n")
		default:
			io.WriteString(w, "<ok/>")
		}
	}))
	defer srv.Close()

	cam := NewCamera(srv.URL)
	if err := cam.LoadCommandList(context.Background()); err != nil {
		t.Fatalf("LoadCommandList: %v", err)
	}
	gps := NewGPS(cam)
	if gps.IsSupported() {
		t.Error("IsSupported() = true for a camera without gpslink")
	}
	if _, err := gps.Geotag(context.Background(), testPoints(2), GeotagOptions{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("err = %v, want ErrNotSupported", err)
	}
	if _, err := gps.Geotag(context.Background(), testPoints(2), GeotagOptions{Force: true}); err != nil {
		t.Errorf("Geotag with Force: %v", err)
	}
}

func TestGeotagNoPoints(t *testing.T) {
	_, cam := newFakeCamera(t)
	n, err := NewGPS(cam).Geotag(context.Background(), nil, GeotagOptions{})
	if n != 0 || err != nil {
		t.Errorf("Geotag(nil) = %d, %v; want 0, nil", n, err)
	}
}

func TestIsSupportedRequiresEveryCommand(t *testing.T) {
	cam := NewCamera("http://camera.invalid/")
	gps := NewGPS(cam)
	if gps.IsSupported() {
		t.Error("IsSupported() = true before the command list was loaded")
	}

	// gpslink advertised, but one required command missing.
	xml := `<oi_cmdlist><support func="gpslink"/>`
	for _, cmd := range RequiredGPSCommands[1:] {
		xml += fmt.Sprintf(`<cgi name="%s"/>`, cmd)
	}
	xml += `</oi_cmdlist>`
	supported, commands, err := parseCommandList([]byte(xml))
	if err != nil {
		t.Fatalf("parseCommandList: %v", err)
	}
	cam.supported, cam.commands, cam.loaded = supported, commands, true
	if gps.IsSupported() {
		t.Errorf("IsSupported() = true while %q is missing", RequiredGPSCommands[0])
	}
}

func TestParseCommandList(t *testing.T) {
	supported, commands, err := parseCommandList([]byte(commandListXML()))
	if err != nil {
		t.Fatalf("parseCommandList: %v", err)
	}
	if !supported["gpslink"] || !supported["mfshutter"] {
		t.Errorf("supported = %v, want gpslink and mfshutter", supported)
	}
	if !commands["get_agpsinfo"] || !commands["req_attachexifgps"] {
		t.Errorf("commands = %v, want the gps commands", commands)
	}
	if commands["get_caminfo"] {
		t.Error("commands contains a command that was not advertised")
	}
}

func TestCountGeotagged(t *testing.T) {
	tests := []struct {
		name string
		csv  string
		want int
	}{
		{"header skipped, zero does not count", "no,result,dcf\r\n1,OK,0100\r\n2,OK,0101\r\n3,NG,0\r\n", 2},
		{"empty reply", "", 0},
		{"header only", "no,result,dcf\r\n", 0},
		{"blank lines ignored", "hdr\n1,OK,0100\n\n\n2,OK,0102\n", 2},
		{"short rows ignored", "hdr\r\n1,OK\r\n2,OK,0101\r\n", 1},
		{"empty field does not count", "hdr\r\n1,OK,\r\n", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := countGeotagged(tc.csv); got != tc.want {
				t.Errorf("countGeotagged() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFirstInt(t *testing.T) {
	tests := []struct {
		text, tag string
		want      int64
		wantOK    bool
	}{
		{"<divunit>100</divunit>", "divunit", 100, true},
		{"<divunit> 100 </divunit>", "divunit", 100, true},
		{"<?xml version=\"1.0\"?><unused>1234567890</unused>", "unused", 1234567890, true},
		{"<code>-1</code>", "code", -1, true},
		{"250", "divunit", 250, true},            // bare number, lenient fallback
		{"<other>7</other>", "divunit", 7, true}, // wrong tag, lenient fallback
		{"no numbers here", "divunit", 0, false},
		// The XML declaration must not be mistaken for a value by the fallback.
		{"<?xml version=\"1.0\"?><divunit>200</divunit>", "divunit", 200, true},
		{"<?xml version=\"1.0\"?><unused>4096</unused>", "unused", 4096, true},
		{"<?xml version=\"1.0\"?><other>7</other>", "divunit", 7, true},
		{"<?xml version=\"1.0\"?>", "divunit", 0, false},
	}
	for _, tc := range tests {
		got, ok := firstInt(tc.text, tc.tag)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("firstInt(%q, %q) = %d, %v; want %d, %v", tc.text, tc.tag, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestDivUnitRejectsUnusable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "<divunit>0</divunit>")
	}))
	defer srv.Close()
	if _, err := NewGPS(NewCamera(srv.URL)).DivUnit(context.Background()); err == nil {
		t.Error("expected an error for <divunit>0</divunit>")
	}
}

func TestSetTargetSlotValidation(t *testing.T) {
	gps := NewGPS(NewCamera("http://camera.invalid/"))
	for _, slot := range []int{0, 3, -1} {
		if err := gps.SetTargetSlot(context.Background(), slot); err == nil {
			t.Errorf("SetTargetSlot(%d) = nil, want an error", slot)
		}
	}
}

func TestSendAGPSAssistData(t *testing.T) {
	var bodies []string
	var contentTypes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		contentTypes = append(contentTypes, r.Header.Get("Content-Type"))
	}))
	defer srv.Close()

	gps := NewGPS(NewCamera(srv.URL))
	if err := gps.SendAGPSAssistData(context.Background(), []byte("abcdefg"), 3); err != nil {
		t.Fatalf("SendAGPSAssistData: %v", err)
	}
	if want := []string{"abc", "def", "g"}; strings.Join(bodies, "|") != strings.Join(want, "|") {
		t.Errorf("bodies = %v, want %v", bodies, want)
	}
	for _, ct := range contentTypes {
		if ct != agpsContentType {
			t.Errorf("Content-Type = %q, want %q", ct, agpsContentType)
		}
	}

	bodies = nil
	if err := gps.SendAGPSAssistData(context.Background(), []byte("abcdefg"), 0); err != nil {
		t.Fatalf("SendAGPSAssistData unchunked: %v", err)
	}
	if len(bodies) != 1 || bodies[0] != "abcdefg" {
		t.Errorf("bodies = %v, want one full blob", bodies)
	}
}

func TestUpdateAGPSExpiration(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
	}))
	defer srv.Close()

	err := NewGPS(NewCamera(srv.URL)).UpdateAGPSExpiration(context.Background(), time.Date(2024, 6, 26, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("UpdateAGPSExpiration: %v", err)
	}
	if want := "expiration-date=20240626"; query != want {
		t.Errorf("query = %q, want %q", query, want)
	}
}

func TestNewCameraBaseURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", DefaultBaseURL},
		{"http://10.0.0.1", "http://10.0.0.1/"},
		{"http://10.0.0.1/", "http://10.0.0.1/"},
	}
	for _, tc := range tests {
		if got := NewCamera(tc.in).BaseURL; got != tc.want {
			t.Errorf("NewCamera(%q).BaseURL = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestErrorCode(t *testing.T) {
	tests := []struct {
		text   string
		want   int64
		wantOK bool
	}{
		{"<?xml version=\"1.0\"?>\n<errorcode>1004</errorcode>", 1004, true},
		{"<?xml version=\"1.0\"?>\n<errorcode>4001</errorcode>", 4001, true},
		{"<code>4001</code>", 4001, true},
		{"<errorcode> 4001 </errorcode>", 4001, true},
		// Never guess: a wrong code would misclassify a hard failure as soft.
		{"<?xml version=\"1.0\"?>", 0, false},
		{"camera busy", 0, false},
		{"<errorcode>oops</errorcode>", 0, false},
	}
	for _, tc := range tests {
		got, ok := errorCode(tc.text)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("errorCode(%q) = %d, %v; want %d, %v", tc.text, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestQueryPreservesOrder(t *testing.T) {
	// url.Values.Encode would sort these to "date=...&mode=new"; the app sends
	// mode first, and the camera's CGI parsing is not known to be order-insensitive.
	if got, want := Query("mode", "new", "date", "20240626101500"), "mode=new&date=20240626101500"; got != want {
		t.Errorf("Query() = %q, want %q", got, want)
	}
	if got, want := Query("expiration-date", "20240626"), "expiration-date=20240626"; got != want {
		t.Errorf("Query() = %q, want %q", got, want)
	}
	if got := Query(); got != "" {
		t.Errorf("Query() = %q, want empty", got)
	}
	if got, want := Query("k", "a b&c"), "k=a+b%26c"; got != want {
		t.Errorf("Query() = %q, want %q", got, want)
	}
	defer func() {
		if recover() == nil {
			t.Error("Query with an odd number of arguments did not panic")
		}
	}()
	Query("lonely")
}

// A camera that refuses a query answers <errorcode>N</errorcode> in place of the
// documented element. That must never be scraped as a value.
func TestQueryEndpointsRejectErrorReplies(t *testing.T) {
	const refusal = "<?xml version=\"1.0\"?>\n<errorcode>1001</errorcode>"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, refusal)
	}))
	defer srv.Close()

	gps := NewGPS(NewCamera(srv.URL))

	if n, err := gps.DivUnit(context.Background()); err == nil {
		t.Errorf("DivUnit() = %d, nil; want an error, not the error code as a chunk size", n)
	} else {
		var camErr *CameraError
		if !errors.As(err, &camErr) || camErr.Code != 1001 {
			t.Errorf("DivUnit() err = %v, want a *CameraError with code 1001", err)
		}
	}
	if n, err := gps.UnusedCapacity(context.Background()); err == nil {
		t.Errorf("UnusedCapacity() = %d, nil; want an error", n)
	}
	if n, err := gps.DCFFileNum(context.Background()); err == nil {
		t.Errorf("DCFFileNum() = %d, nil; want an error", n)
	}
}

// An unreadable free-space figure is not a reason to refuse to geotag: the
// capacity gate is a courtesy, and phase 1 is what the user actually wants.
func TestGeotagProceedsWhenCapacityUnreadable(t *testing.T) {
	fake, cam := newFakeCamera(t)
	fake.unused = -1 // renders as <unused>-1</unused>; treated as unknown

	n, err := NewGPS(cam).Geotag(context.Background(), testPoints(3), GeotagOptions{})
	if err != nil {
		t.Fatalf("Geotag: %v", err)
	}
	if n != 4 {
		t.Errorf("geotagged = %d, want 4", n)
	}
	if got := fake.countOf("/req_attachexifgps.cgi"); got != 2 {
		t.Errorf("req_attachexifgps called %d times, want 2", got)
	}
}
