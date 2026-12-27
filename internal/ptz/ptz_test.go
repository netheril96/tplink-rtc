package ptz

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/config"
)

const testPTZTimeout = 15 * time.Second

type recordedMove struct {
	ProfileToken string
	Pan          float64
	Tilt         float64
	Zoom         float64
	Username     string
	RawBody      string
}

type fakeONVIFServer struct {
	srv  *httptest.Server
	host string
	port int

	capabilitiesCalls atomic.Int32
	profilesCalls     atomic.Int32
	moveCalls         atomic.Int32
	statusCalls       atomic.Int32
	absMoveCalls      atomic.Int32

	mu             sync.Mutex
	moves          []recordedMove
	absMoves       []recordedMove
	profiles       []string
	includePTZ     bool
	capStatus      int
	capBody        string
	profStatus     int
	profBody       string
	moveStatus     int
	moveBody       string
	statusStatus   int
	statusBody     string
	absMoveStatus  int
	absMoveBody    string
	pan            float64
	tilt           float64
	zoom           float64
	quantizeZoom   bool
	capStall       chan struct{}
	capEntered     chan struct{}
	moveStall      chan struct{}
	moveEntered    chan struct{}
	statusStall    chan struct{}
	statusEntered  chan struct{}
	absMoveStall   chan struct{}
	absMoveEntered chan struct{}
	oversizedCap   bool
}

func newFakeONVIFServer(t *testing.T) *fakeONVIFServer {
	t.Helper()
	f := &fakeONVIFServer{
		profiles:      []string{"profile_1", "profile_2"},
		includePTZ:    true,
		capStatus:     http.StatusOK,
		profStatus:    http.StatusOK,
		moveStatus:    http.StatusOK,
		statusStatus:  http.StatusOK,
		absMoveStatus: http.StatusOK,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)

	host, portStr, err := net.SplitHostPort(f.srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split fake server addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse fake server port: %v", err)
	}
	f.host = host
	f.port = port
	return f
}

func (f *fakeONVIFServer) cameraConfig(user, pass, profile string, enabled bool) config.CameraConfig {
	return config.CameraConfig{
		Host:     f.host,
		RTSPPort: config.DefaultRTSPPort,
		RTSPPath: config.DefaultRTSPPath,
		User:     user,
		Password: config.NewSecretString(pass),
		PTZ: config.PTZConfig{
			Enabled: enabled,
			Port:    f.port,
			Profile: profile,
		},
	}
}

func (f *fakeONVIFServer) totalCalls() int32 {
	return f.capabilitiesCalls.Load() + f.profilesCalls.Load() + f.moveCalls.Load() + f.statusCalls.Load() + f.absMoveCalls.Load()
}

func (f *fakeONVIFServer) recordedMoves() []recordedMove {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedMove, len(f.moves))
	copy(out, f.moves)
	return out
}

func (f *fakeONVIFServer) recordedAbsMoves() []recordedMove {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedMove, len(f.absMoves))
	copy(out, f.absMoves)
	return out
}

func quantizeTPLinkZoom(z float64) float64 {
	for _, lvl := range opticalZoomLevels {
		if lvl >= z-1e-6 {
			return lvl
		}
	}
	return 1.0
}

func (f *fakeONVIFServer) handle(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	body := string(bodyBytes)

	switch r.URL.Path {
	case "/onvif/device_service":
		f.handleCapabilities(w, r)
	case "/onvif/media_service":
		f.handleGetProfiles(w, r)
	case "/onvif/ptz_service":
		switch {
		case strings.Contains(body, "GetStatus"):
			f.handleGetStatus(w, r, body)
		case strings.Contains(body, "AbsoluteMove"):
			f.handleAbsoluteMove(w, r, body)
		default:
			f.handleRelativeMove(w, r, body)
		}
	default:
		http.Error(w, "unknown ONVIF endpoint: "+r.URL.Path, http.StatusNotFound)
	}
}

func writeCustomStatus(w http.ResponseWriter, status int, body string) {
	if status >= 300 && status < 400 {
		w.Header().Set("Location", "/redirected")
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (f *fakeONVIFServer) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	f.capabilitiesCalls.Add(1)

	f.mu.Lock()
	stall := f.capStall
	entered := f.capEntered
	status := f.capStatus
	customBody := f.capBody
	includePTZ := f.includePTZ
	oversized := f.oversizedCap
	f.mu.Unlock()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if stall != nil {
		select {
		case <-stall:
		case <-r.Context().Done():
			return
		}
	}

	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	if oversized {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(strings.Repeat("x", int(maxONVIFResponseBytes)+64)))
		return
	}
	if status != http.StatusOK || customBody != "" {
		writeCustomStatus(w, status, customBody)
		return
	}

	ptzBlock := ""
	if includePTZ {
		// Deliberately use a different host to verify use-go/onvif rewrites XAddr host.
		ptzBlock = `<tt:PTZ><tt:XAddr>http://192.0.2.1:2020/onvif/ptz_service</tt:XAddr></tt:PTZ>`
	}
	resp := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
            xmlns:tds="http://www.onvif.org/ver10/device/wsdl"
            xmlns:tt="http://www.onvif.org/ver10/schema">
  <s:Body>
    <tds:GetCapabilitiesResponse>
      <tds:Capabilities>
        <tt:Media><tt:XAddr>http://192.0.2.1:2020/onvif/media_service</tt:XAddr></tt:Media>
        %s
      </tds:Capabilities>
    </tds:GetCapabilitiesResponse>
  </s:Body>
</s:Envelope>`, ptzBlock)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, resp)
}

func (f *fakeONVIFServer) handleGetProfiles(w http.ResponseWriter, r *http.Request) {
	f.profilesCalls.Add(1)

	f.mu.Lock()
	status := f.profStatus
	customBody := f.profBody
	profiles := append([]string(nil), f.profiles...)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	if status != http.StatusOK || customBody != "" {
		writeCustomStatus(w, status, customBody)
		return
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
            xmlns:trt="http://www.onvif.org/ver10/media/wsdl"
            xmlns:tt="http://www.onvif.org/ver10/schema">
  <s:Body>
    <trt:GetProfilesResponse>`)
	for i, token := range profiles {
		fmt.Fprintf(&b, `<trt:Profiles token="%s" fixed="true"><tt:Name>stream%d</tt:Name></trt:Profiles>`, token, i+1)
	}
	b.WriteString(`
    </trt:GetProfilesResponse>
  </s:Body>
</s:Envelope>`)

	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (f *fakeONVIFServer) handleRelativeMove(w http.ResponseWriter, r *http.Request, body string) {
	f.moveCalls.Add(1)

	f.mu.Lock()
	stall := f.moveStall
	entered := f.moveEntered
	status := f.moveStatus
	customBody := f.moveBody
	f.mu.Unlock()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if stall != nil {
		select {
		case <-stall:
		case <-r.Context().Done():
			return
		}
	}

	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	if status != http.StatusOK || customBody != "" {
		writeCustomStatus(w, status, customBody)
		return
	}

	parsed, err := parseRelativeMoveRequest(body)
	if err != nil {
		http.Error(w, "invalid RelativeMove XML: "+err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.moves = append(f.moves, parsed)
	f.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
            xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl">
  <s:Body>
    <tptz:RelativeMoveResponse/>
  </s:Body>
</s:Envelope>`)
}

func (f *fakeONVIFServer) handleGetStatus(w http.ResponseWriter, r *http.Request, body string) {
	f.statusCalls.Add(1)

	f.mu.Lock()
	stall := f.statusStall
	entered := f.statusEntered
	status := f.statusStatus
	customBody := f.statusBody
	pan := f.pan
	tilt := f.tilt
	zoom := f.zoom
	f.mu.Unlock()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if stall != nil {
		select {
		case <-stall:
		case <-r.Context().Done():
			return
		}
	}

	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	if status != http.StatusOK || customBody != "" {
		writeCustomStatus(w, status, customBody)
		return
	}

	if _, err := parseGetStatusRequest(body); err != nil {
		http.Error(w, "invalid GetStatus XML: "+err.Error(), http.StatusBadRequest)
		return
	}

	resp := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
            xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"
            xmlns:tt="http://www.onvif.org/ver10/schema">
  <s:Body>
    <tptz:GetStatusResponse>
      <tptz:PTZStatus>
        <tt:Position>
          <tt:PanTilt x="%s" y="%s" space="http://www.onvif.org/ver10/tptz/PanTiltSpaces/PositionGenericSpace"/>
          <tt:Zoom x="%s" space="http://www.onvif.org/ver10/tptz/ZoomSpaces/PositionGenericSpace"/>
        </tt:Position>
      </tptz:PTZStatus>
    </tptz:GetStatusResponse>
  </s:Body>
</s:Envelope>`,
		strconv.FormatFloat(pan, 'f', 6, 64),
		strconv.FormatFloat(tilt, 'f', 6, 64),
		strconv.FormatFloat(zoom, 'f', 6, 64),
	)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, resp)
}

func (f *fakeONVIFServer) handleAbsoluteMove(w http.ResponseWriter, r *http.Request, body string) {
	f.absMoveCalls.Add(1)

	f.mu.Lock()
	stall := f.absMoveStall
	entered := f.absMoveEntered
	status := f.absMoveStatus
	customBody := f.absMoveBody
	quantize := f.quantizeZoom
	f.mu.Unlock()

	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if stall != nil {
		select {
		case <-stall:
		case <-r.Context().Done():
			return
		}
	}

	w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
	if status != http.StatusOK || customBody != "" {
		writeCustomStatus(w, status, customBody)
		return
	}

	parsed, err := parseAbsoluteMoveRequest(body)
	if err != nil {
		http.Error(w, "invalid AbsoluteMove XML: "+err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.absMoves = append(f.absMoves, parsed)
	f.pan = parsed.Pan
	f.tilt = parsed.Tilt
	if quantize {
		f.zoom = quantizeTPLinkZoom(parsed.Zoom)
	} else {
		f.zoom = parsed.Zoom
	}
	f.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
            xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl">
  <s:Body>
    <tptz:AbsoluteMoveResponse/>
  </s:Body>
</s:Envelope>`)
}

func parseGetStatusRequest(raw string) (string, error) {
	var env struct {
		Body struct {
			GetStatus *struct {
				ProfileToken string `xml:"ProfileToken"`
			} `xml:"GetStatus"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal([]byte(raw), &env); err != nil {
		return "", err
	}
	if env.Body.GetStatus == nil || env.Body.GetStatus.ProfileToken == "" {
		return "", errors.New("missing GetStatus ProfileToken")
	}
	return env.Body.GetStatus.ProfileToken, nil
}

func parseAbsoluteMoveRequest(raw string) (recordedMove, error) {
	var env struct {
		Header struct {
			Security struct {
				UsernameToken struct {
					Username string `xml:"Username"`
				} `xml:"UsernameToken"`
			} `xml:"Security"`
		} `xml:"Header"`
		Body struct {
			AbsoluteMove *struct {
				ProfileToken string `xml:"ProfileToken"`
				Position     struct {
					PanTilt struct {
						X float64 `xml:"x,attr"`
						Y float64 `xml:"y,attr"`
					} `xml:"PanTilt"`
					Zoom struct {
						X float64 `xml:"x,attr"`
					} `xml:"Zoom"`
				} `xml:"Position"`
			} `xml:"AbsoluteMove"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal([]byte(raw), &env); err != nil {
		return recordedMove{}, err
	}
	if env.Body.AbsoluteMove == nil {
		return recordedMove{}, errors.New("missing AbsoluteMove element")
	}
	am := env.Body.AbsoluteMove
	return recordedMove{
		ProfileToken: am.ProfileToken,
		Pan:          am.Position.PanTilt.X,
		Tilt:         am.Position.PanTilt.Y,
		Zoom:         am.Position.Zoom.X,
		Username:     env.Header.Security.UsernameToken.Username,
		RawBody:      raw,
	}, nil
}

func parseRelativeMoveRequest(raw string) (recordedMove, error) {
	var env struct {
		Header struct {
			Security struct {
				UsernameToken struct {
					Username string `xml:"Username"`
				} `xml:"UsernameToken"`
			} `xml:"Security"`
		} `xml:"Header"`
		Body struct {
			RelativeMove struct {
				ProfileToken string `xml:"ProfileToken"`
				Translation  struct {
					PanTilt struct {
						X float64 `xml:"x,attr"`
						Y float64 `xml:"y,attr"`
					} `xml:"PanTilt"`
					Zoom struct {
						X float64 `xml:"x,attr"`
					} `xml:"Zoom"`
				} `xml:"Translation"`
			} `xml:"RelativeMove"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal([]byte(raw), &env); err != nil {
		return recordedMove{}, err
	}
	rm := env.Body.RelativeMove
	return recordedMove{
		ProfileToken: rm.ProfileToken,
		Pan:          rm.Translation.PanTilt.X,
		Tilt:         rm.Translation.PanTilt.Y,
		Zoom:         rm.Translation.Zoom.X,
		Username:     env.Header.Security.UsernameToken.Username,
		RawBody:      raw,
	}, nil
}

const soapFaultSample = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">
  <s:Body>
    <s:Fault>
      <s:Code><s:Value>s:Sender</s:Value></s:Code>
      <s:Reason><s:Text xml:lang="en">Invalid Args</s:Text></s:Reason>
    </s:Fault>
  </s:Body>
</s:Envelope>`

func TestNewManagerLazyConnectAndConfigSnapshot(t *testing.T) {
	t.Parallel()

	srv := newFakeONVIFServer(t)
	camName := config.CameraName("living_room")
	cams := map[config.CameraName]config.CameraConfig{
		camName: srv.cameraConfig("admin", "secret-pass", "", true),
	}

	mgr := NewManager(cams, WithHTTPClient(srv.srv.Client()))

	// Mutating caller's map must not affect Manager.
	cams[camName] = config.CameraConfig{
		Host: "192.0.2.254",
		PTZ:  config.PTZConfig{Enabled: false, Port: 1},
	}
	cams[config.CameraName("added_later")] = srv.cameraConfig("admin", "secret-pass", "", true)

	if got := srv.totalCalls(); got != 0 {
		t.Fatalf("NewManager should be lazy, got %d network calls", got)
	}

	if err := mgr.Move(context.Background(), camName, 0.1, 0, 0); err != nil {
		t.Fatalf("Move on original camera failed after caller map mutation: %v", err)
	}

	if err := mgr.Move(context.Background(), config.CameraName("added_later"), 0, 0, 0); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("expected ErrCameraNotFound for camera added after NewManager, got %v", err)
	}
}

func TestMoveCachesDeviceAndProfile(t *testing.T) {
	t.Parallel()

	srv := newFakeONVIFServer(t)
	cam := config.CameraName("front_door")
	mgr := NewManager(
		map[config.CameraName]config.CameraConfig{
			cam: srv.cameraConfig("admin", "pass123", "", true),
		},
		WithHTTPClient(srv.srv.Client()),
	)

	negZero := math.Copysign(0, -1)
	inputs := [][3]float64{
		{0.05, -0.1, 0.25},
		{-1, 1, -1},
		{negZero, 0, 1},
	}
	for i, in := range inputs {
		if err := mgr.Move(context.Background(), cam, in[0], in[1], in[2]); err != nil {
			t.Fatalf("Move #%d failed: %v", i+1, err)
		}
	}

	if got := srv.capabilitiesCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetCapabilities call (cached device), got %d", got)
	}
	if got := srv.profilesCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetProfiles call (cached profile), got %d", got)
	}
	if got := srv.moveCalls.Load(); got != 3 {
		t.Fatalf("expected 3 RelativeMove calls, got %d", got)
	}

	moves := srv.recordedMoves()
	if len(moves) != 3 {
		t.Fatalf("expected 3 recorded moves, got %d", len(moves))
	}
	for i, m := range moves {
		if m.ProfileToken != "profile_1" {
			t.Errorf("move #%d profile token = %q, want %q", i+1, m.ProfileToken, "profile_1")
		}
		if m.Username != "admin" {
			t.Errorf("move #%d username = %q, want %q", i+1, m.Username, "admin")
		}
	}
	if moves[0].Pan != 0.05 || moves[0].Tilt != -0.1 || moves[0].Zoom != 0.25 {
		t.Errorf("move #1 coords = (%v, %v, %v), want (0.05, -0.1, 0.25)", moves[0].Pan, moves[0].Tilt, moves[0].Zoom)
	}
	if moves[1].Pan != -1 || moves[1].Tilt != 1 || moves[1].Zoom != -1 {
		t.Errorf("move #2 coords = (%v, %v, %v), want (-1, 1, -1)", moves[1].Pan, moves[1].Tilt, moves[1].Zoom)
	}
	if moves[2].Pan != 0 || math.Signbit(moves[2].Pan) || moves[2].Tilt != 0 || moves[2].Zoom != 1 {
		t.Errorf("move #3 coords = (%v, %v, %v), want (+0, 0, 1)", moves[2].Pan, moves[2].Tilt, moves[2].Zoom)
	}
}

func TestMoveZoomOnlyAndNegativeZero(t *testing.T) {
	t.Parallel()

	type soapVector2DAttrs struct {
		X *string `xml:"x,attr"`
		Y *string `xml:"y,attr"`
	}
	type soapVector1DAttrs struct {
		X *string `xml:"x,attr"`
	}
	type soapRelativeMoveAttrs struct {
		Body struct {
			RelativeMove *struct {
				ProfileToken string `xml:"ProfileToken"`
				Translation  *struct {
					PanTilt *soapVector2DAttrs `xml:"PanTilt"`
					Zoom    *soapVector1DAttrs `xml:"Zoom"`
				} `xml:"Translation"`
			} `xml:"RelativeMove"`
		} `xml:"Body"`
	}

	assertSOAPTranslation := func(t *testing.T, raw, wantProfile, wantPan, wantTilt, wantZoom string) {
		t.Helper()
		var env soapRelativeMoveAttrs
		if err := xml.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("unmarshal raw SOAP XML: %v\nraw=%s", err, raw)
		}
		rm := env.Body.RelativeMove
		if rm == nil || rm.Translation == nil || rm.Translation.PanTilt == nil || rm.Translation.Zoom == nil {
			t.Fatalf("missing RelativeMove/Translation/PanTilt/Zoom elements in SOAP XML:\n%s", raw)
		}
		if rm.ProfileToken != wantProfile {
			t.Errorf("SOAP ProfileToken = %q, want %q", rm.ProfileToken, wantProfile)
		}
		if rm.Translation.PanTilt.X == nil || *rm.Translation.PanTilt.X != wantPan {
			t.Errorf("SOAP PanTilt@x = %v, want %q (raw=%s)", rm.Translation.PanTilt.X, wantPan, raw)
		}
		if rm.Translation.PanTilt.Y == nil || *rm.Translation.PanTilt.Y != wantTilt {
			t.Errorf("SOAP PanTilt@y = %v, want %q (raw=%s)", rm.Translation.PanTilt.Y, wantTilt, raw)
		}
		if rm.Translation.Zoom.X == nil || *rm.Translation.Zoom.X != wantZoom {
			t.Errorf("SOAP Zoom@x = %v, want %q (raw=%s)", rm.Translation.Zoom.X, wantZoom, raw)
		}
	}

	t.Run("zoom_only_and_negative_zero_normalization", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("living_room")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		negZero := math.Copysign(0, -1)
		cases := []struct {
			zoom     float64
			wantZoom float64
			wantAttr string
		}{
			{zoom: 0.1, wantZoom: 0.1, wantAttr: "0.1"},
			{zoom: -0.1, wantZoom: -0.1, wantAttr: "-0.1"},
			{zoom: negZero, wantZoom: 0, wantAttr: "0"},
		}
		for i, tc := range cases {
			if err := mgr.Move(context.Background(), cam, 0, 0, tc.zoom); err != nil {
				t.Fatalf("zoom Move #%d (z=%v) failed: %v", i+1, tc.zoom, err)
			}
		}

		if got := srv.capabilitiesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetCapabilities call, got %d", got)
		}
		if got := srv.profilesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetProfiles call, got %d", got)
		}
		if got := srv.moveCalls.Load(); got != 3 {
			t.Fatalf("expected 3 RelativeMove calls, got %d", got)
		}

		moves := srv.recordedMoves()
		if len(moves) != len(cases) {
			t.Fatalf("expected %d recorded moves, got %d", len(cases), len(moves))
		}
		for i, tc := range cases {
			m := moves[i]
			if m.Pan != 0 || math.Signbit(m.Pan) || m.Tilt != 0 || math.Signbit(m.Tilt) || m.Zoom != tc.wantZoom {
				t.Errorf("move #%d coords = (%v, %v, %v), want (0, 0, %v)", i+1, m.Pan, m.Tilt, m.Zoom, tc.wantZoom)
			}
			assertSOAPTranslation(t, m.RawBody, "profile_1", "0", "0", tc.wantAttr)
		}
		if math.Signbit(moves[2].Zoom) {
			t.Fatalf("negative-zero zoom was not normalized: signbit=true (raw=%s)", moves[2].RawBody)
		}
		if strings.Contains(moves[2].RawBody, `x="-0"`) {
			t.Fatalf("raw SOAP XML unexpectedly contains x=\"-0\": %s", moves[2].RawBody)
		}
	})

	t.Run("soap_fault_on_zoom_invalidates_cache_and_recovers", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("living_room")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		// Warm device + profile cache with a zoom-in move.
		if err := mgr.Move(context.Background(), cam, 0, 0, 0.1); err != nil {
			t.Fatalf("initial zoom Move failed: %v", err)
		}

		// Inject ONVIF SOAP Fault on zoom move.
		srv.mu.Lock()
		srv.moveStatus = http.StatusOK
		srv.moveBody = soapFaultSample
		srv.mu.Unlock()

		err := mgr.Move(context.Background(), cam, 0, 0, 0.1)
		if err == nil {
			t.Fatal("expected error on SOAP Fault during zoom move, got nil")
		}
		if !strings.Contains(err.Error(), "SOAP fault") {
			t.Fatalf("expected SOAP fault error, got %v", err)
		}

		// Clear fault and rotate profile to prove cached device/profile were invalidated.
		srv.mu.Lock()
		srv.moveBody = ""
		srv.profiles = []string{"profile_zoom_reinit"}
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0, 0, -0.1); err != nil {
			t.Fatalf("recovery zoom Move failed: %v", err)
		}

		if got := srv.capabilitiesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetCapabilities calls after zoom SOAP Fault invalidation, got %d", got)
		}
		if got := srv.profilesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetProfiles calls after zoom SOAP Fault invalidation, got %d", got)
		}
		moves := srv.recordedMoves()
		if len(moves) != 2 {
			t.Fatalf("expected 2 successful recorded moves, got %d", len(moves))
		}
		if moves[1].ProfileToken != "profile_zoom_reinit" || moves[1].Pan != 0 || moves[1].Tilt != 0 || moves[1].Zoom != -0.1 {
			t.Fatalf("unexpected recovery zoom move: %+v", moves[1])
		}
	})
}

func TestMoveWithConfiguredProfileSkipsGetProfiles(t *testing.T) {
	t.Parallel()

	srv := newFakeONVIFServer(t)
	cam := config.CameraName("garage")
	mgr := NewManager(
		map[config.CameraName]config.CameraConfig{
			cam: srv.cameraConfig("admin", "pass123", "custom_tok_42", true),
		},
		WithHTTPClient(srv.srv.Client()),
	)

	for i := range 3 {
		if err := mgr.Move(context.Background(), cam, 0.2, -0.2, 0); err != nil {
			t.Fatalf("Move #%d failed: %v", i+1, err)
		}
	}

	if got := srv.capabilitiesCalls.Load(); got != 1 {
		t.Fatalf("expected 1 GetCapabilities call, got %d", got)
	}
	if got := srv.profilesCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GetProfiles calls when PTZ.Profile is configured, got %d", got)
	}
	moves := srv.recordedMoves()
	if len(moves) != 3 {
		t.Fatalf("expected 3 moves, got %d", len(moves))
	}
	for i, m := range moves {
		if m.ProfileToken != "custom_tok_42" {
			t.Errorf("move #%d profile token = %q, want %q", i+1, m.ProfileToken, "custom_tok_42")
		}
	}
}

func TestMoveStrictSOAPValidationAndCacheInvalidation(t *testing.T) {
	t.Parallel()

	badPayloads := []struct {
		name string
		body string
	}{
		{
			name: "http200_non_soap_html",
			body: `<html><body>Login</body></html>`,
		},
		{
			name: "empty_soap_body",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body/></s:Envelope>`,
		},
		{
			name: "unexpected_soap_response_element",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"><s:Body><tptz:UnexpectedResponse/></s:Body></s:Envelope>`,
		},
		{
			name: "truncated_corrupt_xml",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope><s:Body><tptz:RelativeMoveResponse`,
		},
	}

	for _, tc := range badPayloads {
		t.Run("RelativeMove_"+tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newFakeONVIFServer(t)
			cam := config.CameraName("cam")
			mgr := NewManager(
				map[config.CameraName]config.CameraConfig{
					cam: srv.cameraConfig("admin", "pass123", "", true),
				},
				WithHTTPClient(srv.srv.Client()),
			)

			// Warm cache.
			if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
				t.Fatalf("warmup Move failed: %v", err)
			}

			// Inject malformed/unexpected HTTP 200 payload on RelativeMove.
			srv.mu.Lock()
			srv.moveStatus = http.StatusOK
			srv.moveBody = tc.body
			srv.mu.Unlock()

			if err := mgr.Move(context.Background(), cam, 0.2, 0, 0); err == nil {
				t.Fatalf("expected RelativeMove to fail on %s, got nil", tc.name)
			}

			// Recover and verify cache was invalidated (GetCapabilities + GetProfiles re-run).
			srv.mu.Lock()
			srv.moveBody = ""
			srv.mu.Unlock()

			if err := mgr.Move(context.Background(), cam, 0.3, 0, 0); err != nil {
				t.Fatalf("Move after recovery failed: %v", err)
			}
			if got := srv.capabilitiesCalls.Load(); got != 2 {
				t.Fatalf("expected 2 GetCapabilities calls after invalidation, got %d", got)
			}
			if got := srv.profilesCalls.Load(); got != 2 {
				t.Fatalf("expected 2 GetProfiles calls after invalidation, got %d", got)
			}
		})

		t.Run("GetProfiles_"+tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newFakeONVIFServer(t)
			srv.mu.Lock()
			srv.profStatus = http.StatusOK
			srv.profBody = tc.body
			srv.mu.Unlock()

			cam := config.CameraName("cam")
			mgr := NewManager(
				map[config.CameraName]config.CameraConfig{
					cam: srv.cameraConfig("admin", "pass123", "", true),
				},
				WithHTTPClient(srv.srv.Client()),
			)

			if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err == nil {
				t.Fatalf("expected GetProfiles to fail on %s, got nil", tc.name)
			}

			srv.mu.Lock()
			srv.profBody = ""
			srv.mu.Unlock()

			if err := mgr.Move(context.Background(), cam, 0.2, 0, 0); err != nil {
				t.Fatalf("Move after GetProfiles recovery failed: %v", err)
			}
			if got := srv.capabilitiesCalls.Load(); got != 2 {
				t.Fatalf("expected 2 GetCapabilities calls after invalidation, got %d", got)
			}
			if got := srv.profilesCalls.Load(); got != 2 {
				t.Fatalf("expected 2 GetProfiles calls after invalidation, got %d", got)
			}
		})
	}
}

func TestMoveCacheInvalidationAndRecovery(t *testing.T) {
	t.Parallel()

	t.Run("transient HTTP 500 on RelativeMove invalidates and reconnects", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("initial Move failed: %v", err)
		}

		srv.mu.Lock()
		srv.moveStatus = http.StatusInternalServerError
		srv.moveBody = "internal error"
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.2, 0, 0); err == nil {
			t.Fatal("expected error on HTTP 500 RelativeMove, got nil")
		}

		srv.mu.Lock()
		srv.moveStatus = http.StatusOK
		srv.moveBody = ""
		srv.profiles = []string{"profile_after_reboot"}
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.3, 0, 0); err != nil {
			t.Fatalf("Move after recovery failed: %v", err)
		}

		if got := srv.capabilitiesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetCapabilities calls after invalidation, got %d", got)
		}
		if got := srv.profilesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetProfiles calls after invalidation, got %d", got)
		}
		moves := srv.recordedMoves()
		if len(moves) != 2 || moves[1].ProfileToken != "profile_after_reboot" {
			t.Fatalf("expected second move with refreshed profile, got %+v", moves)
		}
	})

	t.Run("SOAP fault on HTTP 200 RelativeMove invalidates and reconnects", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("initial Move failed: %v", err)
		}

		srv.mu.Lock()
		srv.moveStatus = http.StatusOK
		srv.moveBody = soapFaultSample
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.2, 0, 0); err == nil {
			t.Fatal("expected error on SOAP Fault, got nil")
		}

		srv.mu.Lock()
		srv.moveBody = ""
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.3, 0, 0); err != nil {
			t.Fatalf("Move after SOAP Fault recovery failed: %v", err)
		}
		if got := srv.capabilitiesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetCapabilities calls after SOAP Fault, got %d", got)
		}
		if got := srv.profilesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetProfiles calls after SOAP Fault, got %d", got)
		}
	})

	t.Run("GetCapabilities SOAP Fault and non-2xx fail fast and recover", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			status    int
			body      string
			oversized bool
			wantSub   string
		}{
			{"soap_fault_200", http.StatusOK, soapFaultSample, false, "SOAP fault"},
			{"http_401", http.StatusUnauthorized, "unauthorized", false, "HTTP status 401"},
			{"http_302_redirect", http.StatusFound, "redirect", false, "HTTP status 302"},
			{"http_500_oversized_body", http.StatusInternalServerError, "", true, "HTTP status 500"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := newFakeONVIFServer(t)
				srv.mu.Lock()
				srv.capStatus = tc.status
				srv.capBody = tc.body
				srv.oversizedCap = tc.oversized
				srv.mu.Unlock()

				cam := config.CameraName("cam")
				mgr := NewManager(
					map[config.CameraName]config.CameraConfig{
						cam: srv.cameraConfig("admin", "pass123", "", true),
					},
					WithHTTPClient(srv.srv.Client()),
				)

				err := mgr.Move(context.Background(), cam, 0.1, 0, 0)
				if err == nil {
					t.Fatalf("expected error for GetCapabilities %s, got nil", tc.name)
				}
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
				}

				srv.mu.Lock()
				srv.capStatus = http.StatusOK
				srv.capBody = ""
				srv.oversizedCap = false
				srv.mu.Unlock()

				if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
					t.Fatalf("recovery after GetCapabilities %s failed: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("GetProfiles SOAP Fault and non-2xx invalidate device and recover", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			status  int
			body    string
			wantSub string
		}{
			{"soap_fault_200", http.StatusOK, soapFaultSample, "SOAP fault"},
			{"http_401", http.StatusUnauthorized, "unauthorized", "HTTP status 401"},
			{"http_302_redirect", http.StatusFound, "redirect", "HTTP status 302"},
			{"http_500", http.StatusInternalServerError, "server err", "HTTP status 500"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := newFakeONVIFServer(t)
				srv.mu.Lock()
				srv.profStatus = tc.status
				srv.profBody = tc.body
				srv.mu.Unlock()

				cam := config.CameraName("cam")
				mgr := NewManager(
					map[config.CameraName]config.CameraConfig{
						cam: srv.cameraConfig("admin", "pass123", "", true),
					},
					WithHTTPClient(srv.srv.Client()),
				)

				err := mgr.Move(context.Background(), cam, 0.1, 0, 0)
				if err == nil {
					t.Fatalf("expected error for GetProfiles %s, got nil", tc.name)
				}
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
				}

				srv.mu.Lock()
				srv.profStatus = http.StatusOK
				srv.profBody = ""
				srv.mu.Unlock()

				if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
					t.Fatalf("recovery after GetProfiles %s failed: %v", tc.name, err)
				}
				if got := srv.capabilitiesCalls.Load(); got != 2 {
					t.Fatalf("expected 2 GetCapabilities calls after invalidation, got %d", got)
				}
			})
		}
	})

	t.Run("empty GetProfiles list invalidates device cache and recovers", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		srv.mu.Lock()
		srv.profiles = nil
		srv.mu.Unlock()

		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err == nil {
			t.Fatal("expected error when GetProfiles returns empty list")
		}

		srv.mu.Lock()
		srv.profiles = []string{"recovered_profile"}
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("Move after profiles recovery failed: %v", err)
		}
		if got := srv.capabilitiesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetCapabilities calls, got %d", got)
		}
		moves := srv.recordedMoves()
		if len(moves) != 1 || moves[0].ProfileToken != "recovered_profile" {
			t.Fatalf("unexpected moves: %+v", moves)
		}
	})

	t.Run("empty first profile token invalidates device cache and recovers", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		srv.mu.Lock()
		srv.profiles = []string{"", "profile_2"}
		srv.mu.Unlock()

		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err == nil {
			t.Fatal("expected error when Profiles[0].Token is empty")
		}

		srv.mu.Lock()
		srv.profiles = []string{"non_empty_profile"}
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("Move after non-empty token recovery failed: %v", err)
		}
		if got := srv.capabilitiesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetCapabilities calls, got %d", got)
		}
		moves := srv.recordedMoves()
		if len(moves) != 1 || moves[0].ProfileToken != "non_empty_profile" {
			t.Fatalf("unexpected moves: %+v", moves)
		}
	})

	t.Run("missing PTZ endpoint invalidates device cache and recovers", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		srv.mu.Lock()
		srv.includePTZ = false
		srv.mu.Unlock()

		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "fixed_profile", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err == nil {
			t.Fatal("expected error when GetCapabilities omits PTZ service")
		}

		srv.mu.Lock()
		srv.includePTZ = true
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("Move after PTZ endpoint appears failed: %v", err)
		}
		if got := srv.capabilitiesCalls.Load(); got != 2 {
			t.Fatalf("expected 2 GetCapabilities calls, got %d", got)
		}
	})
}

func TestOptionTimeoutBoundariesAndPrecedence(t *testing.T) {
	t.Parallel()

	cam := config.CameraName("cam")
	cams := map[config.CameraName]config.CameraConfig{
		cam: {
			Host:     "127.0.0.1",
			User:     "admin",
			Password: config.NewSecretString("pass"),
			PTZ:      config.PTZConfig{Enabled: true, Port: 2020},
		},
	}

	t.Run("non-positive WithTimeout is ignored and keeps DefaultTimeout", func(t *testing.T) {
		t.Parallel()
		for _, d := range []time.Duration{0, -1, -5 * time.Second} {
			mgr := NewManager(cams, WithTimeout(d))
			if got := mgr.cameras[cam].rt.timeout; got != DefaultTimeout {
				t.Fatalf("WithTimeout(%v): timeout = %v, want DefaultTimeout (%v)", d, got, DefaultTimeout)
			}
		}
	})

	t.Run("non-positive WithTimeout preserves WithHTTPClient.Timeout", func(t *testing.T) {
		t.Parallel()
		client := &http.Client{Timeout: 75 * time.Millisecond}
		mgr := NewManager(cams, WithHTTPClient(client), WithTimeout(0), WithTimeout(-time.Second))
		if got := mgr.cameras[cam].rt.timeout; got != 75*time.Millisecond {
			t.Fatalf("timeout = %v, want 75ms", got)
		}
	})

	t.Run("WithTimeout overrides WithHTTPClient.Timeout regardless of option order", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		stall := make(chan struct{})
		srv.mu.Lock()
		srv.capStall = stall
		srv.mu.Unlock()
		defer close(stall)

		longClient := &http.Client{
			Transport: srv.srv.Client().Transport,
			Timeout:   10 * time.Second,
		}
		shortTimeout := 60 * time.Millisecond

		orders := []struct {
			name string
			opts []Option
		}{
			{"client_then_timeout", []Option{WithHTTPClient(longClient), WithTimeout(shortTimeout)}},
			{"timeout_then_client", []Option{WithTimeout(shortTimeout), WithHTTPClient(longClient)}},
		}

		for _, tc := range orders {
			t.Run(tc.name, func(t *testing.T) {
				mgr := NewManager(
					map[config.CameraName]config.CameraConfig{
						cam: srv.cameraConfig("admin", "pass", "", true),
					},
					tc.opts...,
				)
				if got := mgr.cameras[cam].rt.timeout; got != shortTimeout {
					t.Fatalf("timeout = %v, want %v", got, shortTimeout)
				}
				start := time.Now()
				err := mgr.Move(context.Background(), cam, 0.1, 0, 0)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected DeadlineExceeded, got %v", err)
				}
				if elapsed := time.Since(start); elapsed > 5*time.Second {
					t.Fatalf("override timeout did not take effect; elapsed = %v", elapsed)
				}
			})
		}
	})
}

func TestMoveTimeoutAndContextCancellation(t *testing.T) {
	t.Parallel()

	t.Run("WithTimeout enforces timeout during cold connect and recovers", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		stall := make(chan struct{})
		srv.mu.Lock()
		srv.capStall = stall
		srv.mu.Unlock()
		defer close(stall)

		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
			WithTimeout(500*time.Millisecond),
		)

		start := time.Now()
		err := mgr.Move(context.Background(), cam, 0.1, 0, 0)
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded on stalled connect, got %v", err)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("timeout took too long: %v", elapsed)
		}

		srv.mu.Lock()
		srv.capStall = nil
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("Move after timeout recovery failed: %v", err)
		}
	})

	t.Run("WithHTTPClient timeout enforced on stalled RelativeMove", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("cam")
		customClient := &http.Client{
			Transport: srv.srv.Client().Transport,
			Timeout:   500 * time.Millisecond,
		}
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(customClient),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("warmup Move failed: %v", err)
		}

		stall := make(chan struct{})
		srv.mu.Lock()
		srv.moveStall = stall
		srv.mu.Unlock()
		defer close(stall)

		err := mgr.Move(context.Background(), cam, 0.2, 0, 0)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded on stalled RelativeMove, got %v", err)
		}

		srv.mu.Lock()
		srv.moveStall = nil
		srv.mu.Unlock()

		if err := mgr.Move(context.Background(), cam, 0.3, 0, 0); err != nil {
			t.Fatalf("recovery Move failed: %v", err)
		}
		if got := srv.capabilitiesCalls.Load(); got != 2 {
			t.Fatalf("expected cache invalidation after timeout (2 GetCapabilities), got %d", got)
		}
	})

	t.Run("caller context cancellation aborts stalled RelativeMove", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
			WithTimeout(testPTZTimeout),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("warmup Move failed: %v", err)
		}

		stall := make(chan struct{})
		entered := make(chan struct{}, 1)
		srv.mu.Lock()
		srv.moveStall = stall
		srv.moveEntered = entered
		srv.mu.Unlock()
		defer close(stall)

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- mgr.Move(ctx, cam, 0.2, 0, 0)
		}()

		select {
		case <-entered:
		case <-time.After(testPTZTimeout):
			t.Fatal("timed out waiting for RelativeMove to reach server")
		}
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(testPTZTimeout):
			t.Fatal("Move did not abort promptly after context cancel")
		}
	})

	t.Run("already-cancelled context does not hit network or invalidate cache", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
			t.Fatalf("warmup Move failed: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := mgr.Move(ctx, cam, 0.2, 0, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		if err := mgr.Move(context.Background(), cam, 0.3, 0, 0); err != nil {
			t.Fatalf("subsequent Move failed: %v", err)
		}
		if got := srv.capabilitiesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetCapabilities call, got %d", got)
		}
		if got := srv.profilesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetProfiles call, got %d", got)
		}
		if got := srv.moveCalls.Load(); got != 2 {
			t.Fatalf("expected 2 RelativeMove calls, got %d", got)
		}
	})

	t.Run("waiting caller aborts on context cancel while same camera is busy", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		stall := make(chan struct{})
		entered := make(chan struct{}, 1)
		srv.mu.Lock()
		srv.capStall = stall
		srv.capEntered = entered
		srv.mu.Unlock()

		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
			WithTimeout(testPTZTimeout),
		)

		firstDone := make(chan error, 1)
		go func() {
			firstDone <- mgr.Move(context.Background(), cam, 0.1, 0, 0)
		}()

		select {
		case <-entered:
		case <-time.After(testPTZTimeout):
			t.Fatal("first Move did not enter server")
		}

		ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel2()
		err2 := mgr.Move(ctx2, cam, 0.2, 0, 0)
		if !errors.Is(err2, context.DeadlineExceeded) {
			t.Fatalf("expected queued Move to fail with DeadlineExceeded, got %v", err2)
		}

		close(stall)
		if err := <-firstDone; err != nil {
			t.Fatalf("first Move failed after unblocking: %v", err)
		}
	})
}

func TestMoveValidationAndSentinelErrors(t *testing.T) {
	t.Parallel()

	srv := newFakeONVIFServer(t)
	enabledCam := config.CameraName("enabled_cam")
	disabledCam := config.CameraName("disabled_cam")
	mgr := NewManager(
		map[config.CameraName]config.CameraConfig{
			enabledCam:  srv.cameraConfig("admin", "pass123", "", true),
			disabledCam: srv.cameraConfig("admin", "pass123", "", false),
		},
		WithHTTPClient(srv.srv.Client()),
	)

	if err := mgr.Move(context.Background(), config.CameraName("missing"), 0, 0, 0); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("expected ErrCameraNotFound, got %v", err)
	}
	if err := mgr.Move(context.Background(), disabledCam, 0, 0, 0); !errors.Is(err, ErrPTZDisabled) {
		t.Fatalf("expected ErrPTZDisabled, got %v", err)
	}

	invalidCases := []struct {
		name            string
		pan, tilt, zoom float64
	}{
		{"pan_below_min", -1.0001, 0, 0},
		{"pan_above_max", 1.0001, 0, 0},
		{"pan_nan", math.NaN(), 0, 0},
		{"pan_pos_inf", math.Inf(1), 0, 0},
		{"pan_neg_inf", math.Inf(-1), 0, 0},
		{"tilt_below_min", 0, -1.0001, 0},
		{"tilt_above_max", 0, 1.0001, 0},
		{"tilt_nan", 0, math.NaN(), 0},
		{"tilt_pos_inf", 0, math.Inf(1), 0},
		{"tilt_neg_inf", 0, math.Inf(-1), 0},
		{"zoom_below_min", 0, 0, -1.0001},
		{"zoom_above_max", 0, 0, 1.0001},
		{"zoom_nan", 0, 0, math.NaN()},
		{"zoom_pos_inf", 0, 0, math.Inf(1)},
		{"zoom_neg_inf", 0, 0, math.Inf(-1)},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := mgr.Move(context.Background(), enabledCam, tc.pan, tc.tilt, tc.zoom)
			if !errors.Is(err, ErrInvalidMove) {
				t.Fatalf("Move(%v, %v, %v): expected ErrInvalidMove, got %v", tc.pan, tc.tilt, tc.zoom, err)
			}
		})
	}

	if got := srv.totalCalls(); got != 0 {
		t.Fatalf("expected 0 network calls on validation/lookup errors, got %d", got)
	}

	validBoundaries := [][3]float64{
		{-1, -1, -1},
		{0, 0, 0},
		{1, 1, 1},
		{-1, 0, 1},
	}
	for _, b := range validBoundaries {
		if err := mgr.Move(context.Background(), enabledCam, b[0], b[1], b[2]); err != nil {
			t.Fatalf("Move(%v, %v, %v) failed unexpectedly: %v", b[0], b[1], b[2], err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type opaqueWrapperErr struct {
	msg   string
	inner error
}

func (e *opaqueWrapperErr) Error() string { return e.msg }
func (e *opaqueWrapperErr) Unwrap() error { return e.inner }

func TestMoveNeverLeaksPassword(t *testing.T) {
	t.Parallel()

	const secret = "SuperSecretCamPass!9876"
	cam := config.CameraName("secret_cam")

	var assertChainNoSecret func(t *testing.T, err error)
	assertChainNoSecret = func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			return
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("password leaked in error chain: %q", err.Error())
		}
		switch u := err.(type) {
		case interface{ Unwrap() error }:
			assertChainNoSecret(t, u.Unwrap())
		case interface{ Unwrap() []error }:
			for _, child := range u.Unwrap() {
				assertChainNoSecret(t, child)
			}
		}
	}
	assertNoSecret := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected non-nil error")
		}
		assertChainNoSecret(t, err)
	}

	t.Run("HTTP 500 body echoing password", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		srv.mu.Lock()
		srv.capStatus = http.StatusInternalServerError
		srv.capBody = "auth failed for password=" + secret
		srv.mu.Unlock()

		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", secret, "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)
		assertNoSecret(t, mgr.Move(context.Background(), cam, 0.1, 0, 0))
	})

	t.Run("SOAP Fault reason echoing password", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		srv.mu.Lock()
		srv.moveBody = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope">
  <s:Body>
    <s:Fault>
      <s:Reason><s:Text>bad credentials %s</s:Text></s:Reason>
    </s:Fault>
  </s:Body>
</s:Envelope>`, secret)
		srv.mu.Unlock()

		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", secret, "prof1", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)
		assertNoSecret(t, mgr.Move(context.Background(), cam, 0.1, 0, 0))
	})

	t.Run("transport error containing password is redacted", func(t *testing.T) {
		t.Parallel()
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: {
					Host:     "127.0.0.1",
					User:     "admin",
					Password: config.NewSecretString(secret),
					PTZ:      config.PTZConfig{Enabled: true, Port: 2020},
				},
			},
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("dial failed with password %s: %w", secret, context.DeadlineExceeded)
				}),
			}),
		)

		err := mgr.Move(context.Background(), cam, 0.1, 0, 0)
		assertNoSecret(t, err)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded to remain matchable via errors.Is, got %v", err)
		}
	})

	t.Run("nested unwrapped error containing password is never exposed", func(t *testing.T) {
		t.Parallel()
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: {
					Host:     "127.0.0.1",
					User:     "admin",
					Password: config.NewSecretString(secret),
					PTZ:      config.PTZConfig{Enabled: true, Port: 2020},
				},
			},
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					// Outer error omits secret, but inner unwrapped error carries it.
					return nil, &opaqueWrapperErr{
						msg:   "opaque transport failure",
						inner: errors.New("underlying cause with " + secret),
					}
				}),
			}),
		)

		err := mgr.Move(context.Background(), cam, 0.1, 0, 0)
		assertNoSecret(t, err)
	})

	t.Run("multi-unwrap joined error containing password is redacted while preserving sentinel", func(t *testing.T) {
		t.Parallel()
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: {
					Host:     "127.0.0.1",
					User:     "admin",
					Password: config.NewSecretString(secret),
					PTZ:      config.PTZConfig{Enabled: true, Port: 2020},
				},
			},
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, &opaqueWrapperErr{
						msg:   "joined failure",
						inner: errors.Join(context.Canceled, errors.New("secret="+secret)),
					}
				}),
			}),
		)

		err := mgr.Move(context.Background(), cam, 0.1, 0, 0)
		assertNoSecret(t, err)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled to remain matchable via errors.Is, got %v", err)
		}
	})
}

func TestMoveOversizedResponseRejected(t *testing.T) {
	t.Parallel()

	srv := newFakeONVIFServer(t)
	srv.mu.Lock()
	srv.oversizedCap = true
	srv.mu.Unlock()

	cam := config.CameraName("oversized")
	mgr := NewManager(
		map[config.CameraName]config.CameraConfig{
			cam: srv.cameraConfig("admin", "pass123", "", true),
		},
		WithHTTPClient(srv.srv.Client()),
	)

	if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err == nil {
		t.Fatal("expected error for oversized ONVIF response")
	}

	srv.mu.Lock()
	srv.oversizedCap = false
	srv.mu.Unlock()

	if err := mgr.Move(context.Background(), cam, 0.1, 0, 0); err != nil {
		t.Fatalf("recovery after oversized response failed: %v", err)
	}
}

func TestMoveConcurrentSameCameraAndIndependentCameras(t *testing.T) {
	t.Parallel()

	t.Run("concurrent moves on same cold camera are race-free and init once", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("shared_cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		const workers = 16
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				pan := float64(idx-workers/2) / float64(workers)
				errs <- mgr.Move(context.Background(), cam, pan, 0, 0)
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent Move failed: %v", err)
			}
		}

		if got := srv.capabilitiesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetCapabilities call across %d concurrent moves, got %d", workers, got)
		}
		if got := srv.profilesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetProfiles call across %d concurrent moves, got %d", workers, got)
		}
		if got := srv.moveCalls.Load(); got != workers {
			t.Fatalf("expected %d RelativeMove calls, got %d", workers, got)
		}
	})

	t.Run("stalled camera A does not block camera B", func(t *testing.T) {
		t.Parallel()
		srvA := newFakeONVIFServer(t)
		srvB := newFakeONVIFServer(t)

		stallA := make(chan struct{})
		enteredA := make(chan struct{}, 1)
		srvA.mu.Lock()
		srvA.capStall = stallA
		srvA.capEntered = enteredA
		srvA.mu.Unlock()

		camA := config.CameraName("cam_a")
		camB := config.CameraName("cam_b")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				camA: srvA.cameraConfig("admin", "passA", "", true),
				camB: srvB.cameraConfig("admin", "passB", "", true),
			},
			WithTimeout(testPTZTimeout),
		)

		doneA := make(chan error, 1)
		go func() {
			doneA <- mgr.Move(context.Background(), camA, 0.1, 0, 0)
		}()

		select {
		case <-enteredA:
		case <-time.After(testPTZTimeout):
			t.Fatal("cam_a did not reach server")
		}

		if err := mgr.Move(context.Background(), camB, -0.5, 0.5, 0); err != nil {
			t.Fatalf("cam_b Move failed while cam_a was stalled: %v", err)
		}

		close(stallA)
		if err := <-doneA; err != nil {
			t.Fatalf("cam_a Move failed after release: %v", err)
		}
	})
}

func TestParseZoomDirection(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw  string
		want ZoomDirection
	}{
		{"in", ZoomIn},
		{"out", ZoomOut},
	} {
		got, err := ParseZoomDirection(tc.raw)
		if err != nil {
			t.Fatalf("ParseZoomDirection(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseZoomDirection(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	for _, invalid := range []string{"", "IN", "OUT", "In", "up", "down", " in", "out ", "zoom_in"} {
		got, err := ParseZoomDirection(invalid)
		if !errors.Is(err, ErrInvalidZoomDirection) {
			t.Fatalf("ParseZoomDirection(%q) = (%q, %v), want ErrInvalidZoomDirection", invalid, got, err)
		}
	}
}

func TestNearestAndNextZoomLevel(t *testing.T) {
	t.Parallel()

	// Exact stops map 1-to-1 and step cleanly.
	for i, lvl := range opticalZoomLevels {
		if got := nearestZoomLevel(lvl); got != i {
			t.Errorf("nearestZoomLevel(%v) = %d, want %d", lvl, got, i)
		}

		inIdx, inLimit := nextZoomLevel(lvl, ZoomIn)
		if i == maxZoomLevel {
			if inIdx != maxZoomLevel || !inLimit {
				t.Errorf("nextZoomLevel(%v, in) = (%d, %v), want (%d, true)", lvl, inIdx, inLimit, maxZoomLevel)
			}
		} else {
			if inIdx != i+1 || inLimit {
				t.Errorf("nextZoomLevel(%v, in) = (%d, %v), want (%d, false)", lvl, inIdx, inLimit, i+1)
			}
		}

		outIdx, outLimit := nextZoomLevel(lvl, ZoomOut)
		if i == 0 {
			if outIdx != 0 || !outLimit {
				t.Errorf("nextZoomLevel(%v, out) = (%d, %v), want (0, true)", lvl, outIdx, outLimit)
			}
		} else {
			if outIdx != i-1 || outLimit {
				t.Errorf("nextZoomLevel(%v, out) = (%d, %v), want (%d, false)", lvl, outIdx, outLimit, i-1)
			}
		}
	}

	// Interior mid-travel floats must never falsely collapse to 0 or maxZoomLevel.
	midCases := []struct {
		name         string
		cur          float64
		wantNearest  int
		wantInIdx    int
		wantInLimit  bool
		wantOutIdx   int
		wantOutLimit bool
	}{
		{"below_zero_clamped", -0.5, 0, 1, false, 0, true},
		{"neg_zero", math.Copysign(0, -1), 0, 1, false, 0, true},
		{"within_zero_eps", 0.00005, 0, 1, false, 0, true},
		{"just_above_zero_eps", 0.0002, 1, 1, false, 0, false},
		{"mid_travel_low_0.03", 0.03, 1, 1, false, 0, false},
		{"mid_travel_0.12", 0.12, 2, 2, false, 1, false},
		{"mid_travel_high_0.96", 0.96, 10, 11, false, 10, false},
		{"just_below_max_eps", 0.9998, 10, 11, false, 10, false},
		{"within_max_eps", 0.99995, 11, 11, true, 10, false},
		{"above_one_clamped", 1.5, 11, 11, true, 10, false},
	}

	for _, tc := range midCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nearestZoomLevel(tc.cur); got != tc.wantNearest {
				t.Errorf("nearestZoomLevel(%v) = %d, want %d", tc.cur, got, tc.wantNearest)
			}
			inIdx, inLimit := nextZoomLevel(tc.cur, ZoomIn)
			if inIdx != tc.wantInIdx || inLimit != tc.wantInLimit {
				t.Errorf("nextZoomLevel(%v, in) = (%d, %v), want (%d, %v)", tc.cur, inIdx, inLimit, tc.wantInIdx, tc.wantInLimit)
			}
			outIdx, outLimit := nextZoomLevel(tc.cur, ZoomOut)
			if outIdx != tc.wantOutIdx || outLimit != tc.wantOutLimit {
				t.Errorf("nextZoomLevel(%v, out) = (%d, %v), want (%d, %v)", tc.cur, outIdx, outLimit, tc.wantOutIdx, tc.wantOutLimit)
			}
		})
	}
}

func TestGetZoomAllLevelsAndMalformedStatusFailClosed(t *testing.T) {
	t.Parallel()

	t.Run("all_12_levels_and_clamping_with_cache", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("living_room")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		for i, lvl := range opticalZoomLevels {
			srv.mu.Lock()
			srv.pan = -0.0816
			srv.tilt = 0.5272
			srv.zoom = lvl
			srv.mu.Unlock()

			got, err := mgr.GetZoom(context.Background(), cam)
			if err != nil {
				t.Fatalf("GetZoom level %d failed: %v", i, err)
			}
			want := ZoomStatus{Zoom: lvl, Level: i, MaxLevel: maxZoomLevel}
			if got != want {
				t.Fatalf("GetZoom level %d = %+v, want %+v", i, got, want)
			}
		}

		// Mid-travel and out-of-range coordinates.
		extraCases := []struct {
			raw  float64
			want ZoomStatus
		}{
			{-0.25, ZoomStatus{Zoom: 0, Level: 0, MaxLevel: maxZoomLevel}},
			{0.03, ZoomStatus{Zoom: 0.03, Level: 1, MaxLevel: maxZoomLevel}},
			{0.96, ZoomStatus{Zoom: 0.96, Level: 10, MaxLevel: maxZoomLevel}},
			{1.25, ZoomStatus{Zoom: 1, Level: maxZoomLevel, MaxLevel: maxZoomLevel}},
		}
		for _, tc := range extraCases {
			srv.mu.Lock()
			srv.zoom = tc.raw
			srv.mu.Unlock()

			got, err := mgr.GetZoom(context.Background(), cam)
			if err != nil {
				t.Fatalf("GetZoom(%v) failed: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("GetZoom(%v) = %+v, want %+v", tc.raw, got, tc.want)
			}
		}

		if got := srv.capabilitiesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 cached GetCapabilities call, got %d", got)
		}
		if got := srv.profilesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 cached GetProfiles call, got %d", got)
		}
	})

	malformedPayloads := []struct {
		name string
		body string
	}{
		{
			name: "missing_get_status_response",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body/></s:Envelope>`,
		},
		{
			name: "missing_ptz_status",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"><s:Body><tptz:GetStatusResponse/></s:Body></s:Envelope>`,
		},
		{
			name: "missing_position",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus/></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "missing_pantilt_element",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:Zoom x="0.24"/></tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "missing_pantilt_x_attr",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt y="0.5"/><tt:Zoom x="0.24"/></tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "missing_pantilt_y_attr",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt x="0.5"/><tt:Zoom x="0.24"/></tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "missing_zoom_element",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt x="0.1" y="0.2"/></tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "missing_zoom_x_attr",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt x="0.1" y="0.2"/><tt:Zoom/></tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "nan_pantilt_x",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt x="NaN" y="0.2"/><tt:Zoom x="0.24"/></tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "inf_zoom_x",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl" xmlns:tt="http://www.onvif.org/ver10/schema"><s:Body><tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt x="0.1" y="0.2"/><tt:Zoom x="+Inf"/></tt:Position></tptz:PTZStatus></tptz:GetStatusResponse></s:Body></s:Envelope>`,
		},
		{
			name: "corrupt_xml",
			body: `<?xml version="1.0" encoding="UTF-8"?><s:Envelope><s:Body><tptz:GetStatusResponse`,
		},
	}

	for _, tc := range malformedPayloads {
		t.Run("malformed_"+tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newFakeONVIFServer(t)
			cam := config.CameraName("cam")
			mgr := NewManager(
				map[config.CameraName]config.CameraConfig{
					cam: srv.cameraConfig("admin", "pass123", "", true),
				},
				WithHTTPClient(srv.srv.Client()),
			)

			// Warm cache.
			if _, err := mgr.GetZoom(context.Background(), cam); err != nil {
				t.Fatalf("warmup GetZoom failed: %v", err)
			}

			srv.mu.Lock()
			srv.statusBody = tc.body
			srv.mu.Unlock()

			// Both GetZoom and StepZoom must fail closed without calling AbsoluteMove.
			if _, err := mgr.GetZoom(context.Background(), cam); err == nil {
				t.Fatalf("GetZoom should fail on %s", tc.name)
			}
			if _, err := mgr.StepZoom(context.Background(), cam, ZoomIn); err == nil {
				t.Fatalf("StepZoom should fail on %s", tc.name)
			}
			if got := srv.absMoveCalls.Load(); got != 0 {
				t.Fatalf("AbsoluteMove must not be called on malformed GetStatus, got %d calls", got)
			}

			// Clear fault and verify cache invalidation occurred.
			srv.mu.Lock()
			srv.statusBody = ""
			srv.mu.Unlock()

			if _, err := mgr.GetZoom(context.Background(), cam); err != nil {
				t.Fatalf("recovery GetZoom failed: %v", err)
			}
			if got := srv.capabilitiesCalls.Load(); got < 2 {
				t.Fatalf("expected cache invalidation (>=2 GetCapabilities calls), got %d", got)
			}
		})
	}
}

func TestStepZoomTwelveLevelsUpDownAndLimits(t *testing.T) {
	t.Parallel()

	t.Run("step_up_0_to_11_and_down_11_to_0_preserving_pantilt", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		srv.mu.Lock()
		srv.pan = -0.0816
		srv.tilt = 0.5272
		srv.zoom = 0
		srv.quantizeZoom = true
		srv.mu.Unlock()

		cam := config.CameraName("living_room")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		// Step UP through levels 1..11.
		for i := 1; i <= maxZoomLevel; i++ {
			got, err := mgr.StepZoom(context.Background(), cam, ZoomIn)
			if err != nil {
				t.Fatalf("StepZoom(in) to level %d failed: %v", i, err)
			}
			want := ZoomStatus{Zoom: opticalZoomLevels[i], Level: i, MaxLevel: maxZoomLevel}
			if got != want {
				t.Fatalf("StepZoom(in) to level %d = %+v, want %+v", i, got, want)
			}
		}

		// Short-circuit at level 11 (ZoomIn) with 0 additional AbsoluteMove calls.
		absBeforeLimit := srv.absMoveCalls.Load()
		gotMax, err := mgr.StepZoom(context.Background(), cam, ZoomIn)
		if err != nil {
			t.Fatalf("StepZoom(in) at max limit failed: %v", err)
		}
		if gotMax != (ZoomStatus{Zoom: 1.0, Level: maxZoomLevel, MaxLevel: maxZoomLevel}) {
			t.Fatalf("StepZoom(in) at max limit = %+v, want level 11", gotMax)
		}
		if after := srv.absMoveCalls.Load(); after != absBeforeLimit {
			t.Fatalf("expected 0 AbsoluteMove calls at max limit, got delta %d", after-absBeforeLimit)
		}

		// Step DOWN through levels 10..0.
		for i := maxZoomLevel - 1; i >= 0; i-- {
			got, err := mgr.StepZoom(context.Background(), cam, ZoomOut)
			if err != nil {
				t.Fatalf("StepZoom(out) to level %d failed: %v", i, err)
			}
			want := ZoomStatus{Zoom: opticalZoomLevels[i], Level: i, MaxLevel: maxZoomLevel}
			if got != want {
				t.Fatalf("StepZoom(out) to level %d = %+v, want %+v", i, got, want)
			}
		}

		// Short-circuit at level 0 (ZoomOut) with 0 additional AbsoluteMove calls.
		absBeforeMin := srv.absMoveCalls.Load()
		gotMin, err := mgr.StepZoom(context.Background(), cam, ZoomOut)
		if err != nil {
			t.Fatalf("StepZoom(out) at min limit failed: %v", err)
		}
		if gotMin != (ZoomStatus{Zoom: 0, Level: 0, MaxLevel: maxZoomLevel}) {
			t.Fatalf("StepZoom(out) at min limit = %+v, want level 0", gotMin)
		}
		if after := srv.absMoveCalls.Load(); after != absBeforeMin {
			t.Fatalf("expected 0 AbsoluteMove calls at min limit, got delta %d", after-absBeforeMin)
		}

		// Verify device & profile were cached and every AbsoluteMove preserved PanTilt verbatim.
		if got := srv.capabilitiesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetCapabilities call, got %d", got)
		}
		if got := srv.profilesCalls.Load(); got != 1 {
			t.Fatalf("expected 1 GetProfiles call, got %d", got)
		}
		absMoves := srv.recordedAbsMoves()
		if len(absMoves) != 22 {
			t.Fatalf("expected 22 AbsoluteMove calls (11 up + 11 down), got %d", len(absMoves))
		}
		for i, m := range absMoves {
			if m.ProfileToken != "profile_1" {
				t.Errorf("absMove #%d profile = %q, want profile_1", i+1, m.ProfileToken)
			}
			if math.Abs(m.Pan-(-0.0816)) > 1e-9 || math.Abs(m.Tilt-0.5272) > 1e-9 {
				t.Errorf("absMove #%d PanTilt = (%v, %v), want (-0.0816, 0.5272)", i+1, m.Pan, m.Tilt)
			}
			if strings.Contains(m.RawBody, `x="-0"`) {
				t.Errorf("absMove #%d contains negative zero attribute: %s", i+1, m.RawBody)
			}
		}
	})

	t.Run("mid_travel_float_steps_cleanly_both_directions", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("kitchen")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "tok_k", true),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		srv.mu.Lock()
		srv.pan = 0.25
		srv.tilt = -0.5
		srv.zoom = 0.12
		srv.mu.Unlock()

		up, err := mgr.StepZoom(context.Background(), cam, ZoomIn)
		if err != nil {
			t.Fatalf("StepZoom(in) from 0.12 failed: %v", err)
		}
		if up != (ZoomStatus{Zoom: 0.1575, Level: 2, MaxLevel: maxZoomLevel}) {
			t.Fatalf("StepZoom(in) from 0.12 = %+v, want level 2 (0.1575)", up)
		}

		srv.mu.Lock()
		srv.zoom = 0.12
		srv.mu.Unlock()

		down, err := mgr.StepZoom(context.Background(), cam, ZoomOut)
		if err != nil {
			t.Fatalf("StepZoom(out) from 0.12 failed: %v", err)
		}
		if down != (ZoomStatus{Zoom: 0.0775, Level: 1, MaxLevel: maxZoomLevel}) {
			t.Fatalf("StepZoom(out) from 0.12 = %+v, want level 1 (0.0775)", down)
		}
	})
}

func TestZoomValidationFaultsRedactionAndLockCancellation(t *testing.T) {
	t.Parallel()

	t.Run("validation_and_sentinel_errors_no_network", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		enabledCam := config.CameraName("enabled")
		disabledCam := config.CameraName("disabled")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				enabledCam:  srv.cameraConfig("admin", "pass", "", true),
				disabledCam: srv.cameraConfig("admin", "pass", "", false),
			},
			WithHTTPClient(srv.srv.Client()),
		)

		if _, err := mgr.GetZoom(context.Background(), config.CameraName("missing")); !errors.Is(err, ErrCameraNotFound) {
			t.Fatalf("GetZoom missing: got %v, want ErrCameraNotFound", err)
		}
		if _, err := mgr.GetZoom(context.Background(), disabledCam); !errors.Is(err, ErrPTZDisabled) {
			t.Fatalf("GetZoom disabled: got %v, want ErrPTZDisabled", err)
		}
		if _, err := mgr.StepZoom(context.Background(), config.CameraName("missing"), ZoomIn); !errors.Is(err, ErrCameraNotFound) {
			t.Fatalf("StepZoom missing: got %v, want ErrCameraNotFound", err)
		}
		if _, err := mgr.StepZoom(context.Background(), disabledCam, ZoomOut); !errors.Is(err, ErrPTZDisabled) {
			t.Fatalf("StepZoom disabled: got %v, want ErrPTZDisabled", err)
		}
		if _, err := mgr.StepZoom(context.Background(), enabledCam, ZoomDirection("sideways")); !errors.Is(err, ErrInvalidZoomDirection) {
			t.Fatalf("StepZoom invalid dir: got %v, want ErrInvalidZoomDirection", err)
		}
		if _, err := mgr.StepZoom(context.Background(), config.CameraName("missing"), ZoomDirection("")); !errors.Is(err, ErrInvalidZoomDirection) {
			t.Fatalf("StepZoom empty dir should fail fast with ErrInvalidZoomDirection, got %v", err)
		}

		if got := srv.totalCalls(); got != 0 {
			t.Fatalf("expected 0 network calls on validation/lookup errors, got %d", got)
		}
	})

	t.Run("soap_fault_and_http_error_on_get_status_and_abs_move_invalidate_redact_and_recover", func(t *testing.T) {
		t.Parallel()
		const secret = "ZoomSecretPass!42"
		cam := config.CameraName("cam")

		cases := []struct {
			name   string
			inject func(*fakeONVIFServer)
			clear  func(*fakeONVIFServer)
			call   func(*Manager) error
		}{
			{
				name: "get_status_soap_fault",
				inject: func(s *fakeONVIFServer) {
					s.statusBody = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><s:Fault><s:Reason><s:Text>bad %s</s:Text></s:Reason></s:Fault></s:Body></s:Envelope>`, secret)
				},
				clear: func(s *fakeONVIFServer) { s.statusBody = "" },
				call:  func(m *Manager) error { _, err := m.GetZoom(context.Background(), cam); return err },
			},
			{
				name: "get_status_http_500",
				inject: func(s *fakeONVIFServer) {
					s.statusStatus = http.StatusInternalServerError
					s.statusBody = "err secret=" + secret
				},
				clear: func(s *fakeONVIFServer) { s.statusStatus = http.StatusOK; s.statusBody = "" },
				call:  func(m *Manager) error { _, err := m.StepZoom(context.Background(), cam, ZoomIn); return err },
			},
			{
				name: "abs_move_soap_fault",
				inject: func(s *fakeONVIFServer) {
					s.absMoveBody = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><s:Fault><s:Reason><s:Text>bad %s</s:Text></s:Reason></s:Fault></s:Body></s:Envelope>`, secret)
				},
				clear: func(s *fakeONVIFServer) { s.absMoveBody = "" },
				call:  func(m *Manager) error { _, err := m.StepZoom(context.Background(), cam, ZoomIn); return err },
			},
			{
				name: "abs_move_http_500",
				inject: func(s *fakeONVIFServer) {
					s.absMoveStatus = http.StatusInternalServerError
					s.absMoveBody = "abs fail " + secret
				},
				clear: func(s *fakeONVIFServer) { s.absMoveStatus = http.StatusOK; s.absMoveBody = "" },
				call:  func(m *Manager) error { _, err := m.StepZoom(context.Background(), cam, ZoomIn); return err },
			},
			{
				name: "abs_move_missing_response_elem",
				inject: func(s *fakeONVIFServer) {
					s.absMoveBody = `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><tptz:OtherResponse xmlns:tptz="http://www.onvif.org/ver20/ptz/wsdl"/></s:Body></s:Envelope>`
				},
				clear: func(s *fakeONVIFServer) { s.absMoveBody = "" },
				call:  func(m *Manager) error { _, err := m.StepZoom(context.Background(), cam, ZoomIn); return err },
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := newFakeONVIFServer(t)
				mgr := NewManager(
					map[config.CameraName]config.CameraConfig{
						cam: srv.cameraConfig("admin", secret, "", true),
					},
					WithHTTPClient(srv.srv.Client()),
				)

				// Warm cache.
				if _, err := mgr.GetZoom(context.Background(), cam); err != nil {
					t.Fatalf("warmup GetZoom failed: %v", err)
				}

				srv.mu.Lock()
				tc.inject(srv)
				srv.mu.Unlock()

				err := tc.call(mgr)
				if err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("password leaked in error %q", err.Error())
				}

				srv.mu.Lock()
				tc.clear(srv)
				srv.profiles = []string{"profile_recovered"}
				srv.mu.Unlock()

				if _, err := mgr.StepZoom(context.Background(), cam, ZoomIn); err != nil {
					t.Fatalf("recovery StepZoom failed: %v", err)
				}
				if got := srv.capabilitiesCalls.Load(); got != 2 {
					t.Fatalf("expected 2 GetCapabilities calls after invalidation, got %d", got)
				}
				if got := srv.profilesCalls.Load(); got != 2 {
					t.Fatalf("expected 2 GetProfiles calls after invalidation, got %d", got)
				}
				absMoves := srv.recordedAbsMoves()
				if len(absMoves) != 1 || absMoves[0].ProfileToken != "profile_recovered" {
					t.Fatalf("expected recovery AbsoluteMove with refreshed profile, got %+v", absMoves)
				}
			})
		}
	})

	t.Run("transport_error_redacts_secret_on_zoom", func(t *testing.T) {
		t.Parallel()
		const secret = "TransportZoomSecret!99"
		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: {
					Host:     "127.0.0.1",
					User:     "admin",
					Password: config.NewSecretString(secret),
					PTZ:      config.PTZConfig{Enabled: true, Port: 2020},
				},
			},
			WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("dial failed secret=%s: %w", secret, context.DeadlineExceeded)
				}),
			}),
		)

		_, err := mgr.GetZoom(context.Background(), cam)
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("secret leaked in GetZoom error: %q", err.Error())
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
	})

	t.Run("context_cancellation_while_queued_on_entry_lock", func(t *testing.T) {
		t.Parallel()
		srv := newFakeONVIFServer(t)
		cam := config.CameraName("cam")
		mgr := NewManager(
			map[config.CameraName]config.CameraConfig{
				cam: srv.cameraConfig("admin", "pass123", "", true),
			},
			WithHTTPClient(srv.srv.Client()),
			WithTimeout(testPTZTimeout),
		)

		// Warm cache first.
		if _, err := mgr.GetZoom(context.Background(), cam); err != nil {
			t.Fatalf("warmup GetZoom failed: %v", err)
		}

		stall := make(chan struct{})
		entered := make(chan struct{}, 1)
		srv.mu.Lock()
		srv.statusStall = stall
		srv.statusEntered = entered
		srv.mu.Unlock()

		firstDone := make(chan error, 1)
		go func() {
			_, err := mgr.GetZoom(context.Background(), cam)
			firstDone <- err
		}()

		select {
		case <-entered:
		case <-time.After(testPTZTimeout):
			t.Fatal("first GetZoom did not reach server")
		}

		ctxGet, cancelGet := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancelGet()
		if _, err := mgr.GetZoom(ctxGet, cam); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued GetZoom expected DeadlineExceeded, got %v", err)
		}

		ctxStep, cancelStep := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancelStep()
		if _, err := mgr.StepZoom(ctxStep, cam, ZoomIn); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued StepZoom expected DeadlineExceeded, got %v", err)
		}

		// Invalid direction must fail fast even while entry.lock is held!
		if _, err := mgr.StepZoom(context.Background(), cam, ZoomDirection("bogus")); !errors.Is(err, ErrInvalidZoomDirection) {
			t.Fatalf("invalid StepZoom while locked expected ErrInvalidZoomDirection, got %v", err)
		}

		close(stall)
		if err := <-firstDone; err != nil {
			t.Fatalf("first GetZoom failed after unblock: %v", err)
		}
	})
}
