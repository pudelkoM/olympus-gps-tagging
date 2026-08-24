package olympus

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the camera's address on its own wifi AP.
	DefaultBaseURL = "http://192.168.0.10/"

	// UserAgent is the only header the camera requires. The x-api-key /
	// X-OISHARE-CLIENT headers seen elsewhere in the app are added for its cloud
	// endpoints only, never for the camera.
	UserAgent = "OI.Share v2"

	// GPSLinkSupportFunc is the support function the camera must advertise in
	// get_commandlist before the app offers the geotag UI.
	GPSLinkSupportFunc = "gpslink"
)

// RequiredGPSCommands are the commands the app additionally checks for, on top
// of GPSLinkSupportFunc, before it offers the geotag UI.
var RequiredGPSCommands = []string{
	"get_agpsinfo",
	"send_agpsassistdata",
	"update_agpsassistdata",
	"check_gpsrecording",
	"get_gpsloglist",
	"get_gpsimglist",
	"get_gpsrecordinglog",
}

// CameraError reports a command the camera refused, answering
// <errorcode>N</errorcode> in place of the documented reply. Codes are
// firmware-specific and not documented here; 1001 and 1004 have both been seen
// from GPS commands on bodies that geotag successfully.
type CameraError struct {
	Command string
	Code    int64
}

func (e *CameraError) Error() string {
	return fmt.Sprintf("%s: camera returned error code %d", e.Command, e.Code)
}

// replyError returns a *CameraError if text is an error reply rather than the
// documented one. Callers must check this before scraping a value out of a
// reply: the lenient parsing in firstInt would otherwise read the error code
// itself as the value, turning a refused get_gpsdivunit into a chunk size.
func replyError(command, text string) error {
	if code, ok := intInTag(text, "errorcode"); ok {
		return &CameraError{Command: command, Code: code}
	}
	return nil
}

// HTTPError reports a camera endpoint that answered with an unexpected status.
type HTTPError struct {
	Command    string
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	// Replies are multi-line XML; collapse them so the error stays one line.
	body := strings.Join(strings.Fields(e.Body), " ")
	if len(body) > 200 {
		body = body[:200]
	}
	return fmt.Sprintf("%s failed: HTTP %d %s", e.Command, e.StatusCode, body)
}

// Camera is a minimal client for the camera's OPC endpoints: enough to learn
// what the body supports and to issue the raw GET/POST calls the GPS commands
// need. It deliberately does not wrap the XML command protocol the rest of
// olympus-wifi implements - the GPS upload bodies are raw NMEA, not XML, and
// carry their own content types.
type Camera struct {
	// BaseURL is the camera's URL prefix, ending in a slash.
	BaseURL string
	// HTTP is the client used for every request.
	HTTP *http.Client

	supported map[string]bool
	commands  map[string]bool
	loaded    bool
}

// NewCamera returns a Camera for baseURL, or for DefaultBaseURL when baseURL is
// empty. It performs no I/O; call LoadCommandList to learn the camera's
// capabilities.
func NewCamera(baseURL string) *Camera {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}
	return &Camera{
		BaseURL: baseURL,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
	}
}

// LoadCommandList queries get_commandlist.cgi and records the support functions
// and command names the camera advertises.
func (c *Camera) LoadCommandList(ctx context.Context) error {
	status, body, err := c.getWithStatus(ctx, "get_commandlist", "")
	if err != nil {
		return err
	}
	// Unlike the query endpoints, a bad status here means we are not talking to
	// a camera at all, so it is worth reporting rather than parsing past.
	if status != http.StatusOK {
		return &HTTPError{Command: "get_commandlist", StatusCode: status, Body: string(body)}
	}
	supported, commands, err := parseCommandList(body)
	if err != nil {
		return fmt.Errorf("get_commandlist: %w", err)
	}
	c.supported, c.commands, c.loaded = supported, commands, true
	return nil
}

// Supported reports whether the camera advertises the given support function.
// It is false until LoadCommandList has succeeded.
func (c *Camera) Supported(name string) bool { return c.supported[name] }

// HasCommand reports whether the camera advertises the given cgi command.
// It is false until LoadCommandList has succeeded.
func (c *Camera) HasCommand(name string) bool { return c.commands[name] }

// CommandListLoaded reports whether LoadCommandList has succeeded.
func (c *Camera) CommandListLoaded() bool { return c.loaded }

// parseCommandList pulls the advertised support functions and cgi command names
// out of a get_commandlist reply, which nests <cgi name="..."> and
// <support func="..."/> elements under a version root. We walk tokens rather
// than bind a struct so that firmware differences in the surrounding elements do
// not matter.
func parseCommandList(b []byte) (supported, commands map[string]bool, err error) {
	supported, commands = map[string]bool{}, map[string]bool{}
	dec := xml.NewDecoder(bytes.NewReader(b))
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "cgi":
			if v := attr(start, "name"); v != "" {
				commands[v] = true
			}
		case "support":
			if v := attr(start, "func"); v != "" {
				supported[v] = true
			}
		}
	}
	return supported, commands, nil
}

func attr(start xml.StartElement, name string) string {
	for _, a := range start.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// Query builds a query string from key/value pairs, preserving the order given.
// The camera's CGI parsing is not known to be order-insensitive, so parameters
// go on the wire in the order the app sends them rather than the sorted order
// url.Values.Encode would produce. It panics if pairs is not even in length.
func Query(pairs ...string) string {
	if len(pairs)%2 != 0 {
		panic("olympus.Query: odd number of arguments")
	}
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		if b.Len() > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(pairs[i]))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(pairs[i+1]))
	}
	return b.String()
}

func (c *Camera) endpoint(command, query string) string {
	u := c.BaseURL + command + ".cgi"
	if query != "" {
		u += "?" + query
	}
	return u
}

func (c *Camera) do(req *http.Request, command string) (int, []byte, error) {
	req.Header.Set("User-Agent", UserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", command, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s: reading response: %w", command, err)
	}
	return resp.StatusCode, body, nil
}

// Get issues a GET to <command>.cgi with the given query string (see Query) and
// returns the response body. Like the app's query calls, it does not treat a
// non-200 status as an error; the callers parse whatever came back.
func (c *Camera) Get(ctx context.Context, command, query string) ([]byte, error) {
	_, body, err := c.getWithStatus(ctx, command, query)
	return body, err
}

func (c *Camera) getWithStatus(ctx context.Context, command, query string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(command, query), nil)
	if err != nil {
		return 0, nil, err
	}
	return c.do(req, command)
}

// Post issues a POST to <command>.cgi with the given body, content type and
// query string (see Query), and returns the response status and body.
func (c *Camera) Post(ctx context.Context, command string, body []byte, contentType, query string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(command, query), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return c.do(req, command)
}
