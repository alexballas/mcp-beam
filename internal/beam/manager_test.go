package beam

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/castprotocol"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/soapcalls"
	"go2tv.app/go2tv/v3/utils"
	"go2tv.app/mcp-beam/internal/adapters"
	"go2tv.app/mcp-beam/internal/domain"
)

type fakeDiscovery struct {
	mu            sync.Mutex
	devices       []domain.Device
	err           error
	calls         int
	timeoutCalls  []int
	devicesByCall [][]domain.Device
	errsByCall    []error
	// refreshBeforeCall records how many ListLocalHardware calls had
	// happened at each Refresh.
	refreshBeforeCall []int
	refreshTimeouts   []int
}

func (f *fakeDiscovery) Refresh(_ context.Context, timeoutMS int) error {
	f.refreshBeforeCall = append(f.refreshBeforeCall, f.calls)
	f.refreshTimeouts = append(f.refreshTimeouts, timeoutMS)
	return nil
}

func (f *fakeDiscovery) ListLocalHardware(ctx context.Context, timeoutMS int, includeUnreachable bool) ([]domain.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.timeoutCalls = append(f.timeoutCalls, timeoutMS)
	callIdx := f.calls
	f.calls++

	if len(f.devicesByCall) > 0 || len(f.errsByCall) > 0 {
		devIdx := callIdx
		if devIdx >= len(f.devicesByCall) {
			devIdx = len(f.devicesByCall) - 1
		}
		errIdx := callIdx
		if errIdx >= len(f.errsByCall) {
			errIdx = len(f.errsByCall) - 1
		}

		if len(f.errsByCall) > 0 && f.errsByCall[errIdx] != nil {
			return nil, f.errsByCall[errIdx]
		}
		if len(f.devicesByCall) > 0 {
			return append([]domain.Device{}, f.devicesByCall[devIdx]...), nil
		}
		return []domain.Device{}, nil
	}

	if f.err != nil {
		return nil, f.err
	}
	return append([]domain.Device{}, f.devices...), nil
}

type fakeCastFactory struct {
	client  *fakeCastClient
	clients []*fakeCastClient
	err     error

	mu    sync.Mutex
	calls int
}

func (f *fakeCastFactory) NewCastClient(deviceAddr string) (adapters.CastClient, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.clients) > 0 {
		idx := f.calls - 1
		if idx >= len(f.clients) {
			idx = len(f.clients) - 1
		}
		c := f.clients[idx]
		c.deviceAddr = deviceAddr
		return c, nil
	}
	if f.client == nil {
		f.client = &fakeCastClient{}
	}
	f.client.deviceAddr = deviceAddr
	return f.client, nil
}

type fakeCastClient struct {
	deviceAddr          string
	connectErr          error
	connectErrs         []error
	connectDelay        time.Duration
	loadErr             error
	loadErrs            []error
	loadOnExistingErr   error
	loadDelay           time.Duration
	loadBlock           <-chan struct{}
	seekErr             error
	playErr             error
	pauseErr            error
	stopErr             error
	closeErr            error
	statusErr           error
	statuses            []castprotocol.CastStatus
	loadURL             string
	loadType            string
	loadTitle           string
	loadLive            bool
	loadSubtitle        string
	loadTorrentSubtitle string
	loadStartTime       int
	seekSeconds         int
	connectCalls        int
	loadCalls           int
	loadOnExistingCalls int
	playCalls           int
	pauseCalls          int
	seekCalls           int
	stopCalls           int
	closeCalls          int
	statusCalls         int

	mu sync.Mutex
}

func (f *fakeCastClient) ConnectContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.connectDelay > 0 {
		timer := time.NewTimer(f.connectDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	f.connectCalls++
	if len(f.connectErrs) > 0 {
		idx := f.connectCalls - 1
		if idx >= len(f.connectErrs) {
			idx = len(f.connectErrs) - 1
		}
		if f.connectErrs[idx] != nil {
			return f.connectErrs[idx]
		}
	}
	return f.connectErr
}

func (f *fakeCastClient) loadContext(ctx context.Context, mediaURL, contentType, title string, startTime int, duration float64, subtitleURL string, live bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.loadDelay > 0 {
		timer := time.NewTimer(f.loadDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	if f.loadBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.loadBlock:
		}
	}
	f.loadCalls++
	f.loadURL = mediaURL
	f.loadType = contentType
	f.loadTitle = title
	f.loadLive = live
	f.loadSubtitle = subtitleURL
	f.loadStartTime = startTime
	if len(f.loadErrs) > 0 {
		idx := f.loadCalls - 1
		if idx >= len(f.loadErrs) {
			idx = len(f.loadErrs) - 1
		}
		if f.loadErrs[idx] != nil {
			return f.loadErrs[idx]
		}
	}
	return f.loadErr
}

func (f *fakeCastClient) LoadOnExisting(mediaURL, contentType, title string, startTime int, duration float64, subtitleURL string, live bool) error {
	if f.loadDelay > 0 {
		time.Sleep(f.loadDelay)
	}
	if f.loadBlock != nil {
		<-f.loadBlock
	}
	f.loadOnExistingCalls++
	f.loadURL = mediaURL
	f.loadType = contentType
	f.loadTitle = title
	f.loadLive = live
	f.loadSubtitle = subtitleURL
	return f.loadOnExistingErr
}

func (f *fakeCastClient) LoadMediaContext(ctx context.Context, req castprotocol.LoadRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.loadTorrentSubtitle = req.TorrentSubtitleURL
	return f.loadContext(ctx, req.MediaURL, req.ContentType, req.Metadata.Title, req.StartTime, req.Duration, req.SubtitleURL, req.Live)
}

func (f *fakeCastClient) LoadMediaOnExisting(req castprotocol.LoadRequest) error {
	f.loadTorrentSubtitle = req.TorrentSubtitleURL
	f.loadStartTime = req.StartTime
	return f.LoadOnExisting(req.MediaURL, req.ContentType, req.Metadata.Title, req.StartTime, req.Duration, req.SubtitleURL, req.Live)
}

func (f *fakeCastClient) ForceClose() error {
	return f.Close(false)
}

func (f *fakeCastClient) Stop() error {
	f.stopCalls++
	return f.stopErr
}

func (f *fakeCastClient) Play() error {
	f.playCalls++
	return f.playErr
}

func (f *fakeCastClient) Pause() error {
	f.pauseCalls++
	return f.pauseErr
}

func (f *fakeCastClient) Seek(seconds int) error {
	f.seekCalls++
	f.seekSeconds = seconds
	return f.seekErr
}

func (f *fakeCastClient) GetStatus() (*castprotocol.CastStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusCalls++
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	if len(f.statuses) > 0 {
		idx := f.statusCalls - 1
		if idx >= len(f.statuses) {
			idx = len(f.statuses) - 1
		}
		status := f.statuses[idx]
		return &status, nil
	}
	return &castprotocol.CastStatus{PlayerState: "PLAYING", CurrentTime: float32(f.statusCalls)}, nil
}

func (f *fakeCastClient) Close(stopMedia bool) error {
	f.closeCalls++
	return f.closeErr
}

type fakeDLNAFactory struct {
	payloads []*fakeDLNAPayload
	err      error

	calls       int
	lastOptions *soapcalls.Options
}

func (f *fakeDLNAFactory) NewTVPayload(o *soapcalls.Options) (adapters.DLNAPayload, error) {
	if f.err != nil {
		return nil, f.err
	}
	if len(f.payloads) == 0 {
		return nil, fmt.Errorf("no payload configured")
	}
	idx := f.calls
	if idx >= len(f.payloads) {
		idx = len(f.payloads) - 1
	}
	p := f.payloads[idx]
	p.mediaURL = "http://" + p.listenAddr + "/media-token.mp4"
	if p.rawPayload == nil {
		p.rawPayload = &soapcalls.TVPayload{
			MediaURL:    p.mediaURL,
			CallbackURL: "http://" + p.listenAddr + "/cb-token",
		}
	} else {
		p.rawPayload.MediaURL = p.mediaURL
		p.rawPayload.CallbackURL = "http://" + p.listenAddr + "/cb-token"
	}
	f.calls++
	if o != nil {
		optCopy := *o
		f.lastOptions = &optCopy
	}
	return p, nil
}

type fakeDLNAPayload struct {
	listenAddr string
	mediaURL   string
	rawPayload *soapcalls.TVPayload

	mu sync.Mutex

	actions   []string
	actionErr map[string]error
	onAction  func(string)

	transportResponses [][]string
	transportErr       error
	positionResponse   []string
	positionErr        error
	stopPlaybackErr    error
	stopPlaybackCalls  int
	seekErr            error
	seekRelTime        string

	setContextCalls int
	ctx             context.Context

	blockPlayUntilContextDone      bool
	playDelay                      time.Duration
	blockTransportUntilContextDone bool
	failStopIfContextDone          bool
	blockStopUntilContextDone      bool

	// payloadCtxErrAtPlay records the payload context's error when a slow
	// Play1 finishes, to catch subscription renewals running on a dead context.
	payloadCtxErrAtPlay error
	playFinished        bool
	stopPlaybackCtxErr  error
}

func (f *fakeDLNAPayload) SendtoTVContext(ctx context.Context, action string) error {
	f.mu.Lock()
	f.actions = append(f.actions, action)
	if f.onAction != nil {
		f.onAction(action)
	}
	block := f.blockPlayUntilContextDone && action == "Play1"
	blockStop := f.blockStopUntilContextDone && action == "Stop"
	delay := time.Duration(0)
	if action == "Play1" {
		delay = f.playDelay
	}
	actionErr := f.actionErr
	f.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		f.mu.Lock()
		f.playFinished = true
		if f.ctx != nil {
			f.payloadCtxErrAtPlay = f.ctx.Err()
		}
		f.mu.Unlock()
	}

	if blockStop {
		<-ctx.Done()
		return fmt.Errorf("SendtoTV unsubscribe call error: %w", ctx.Err())
	}

	if block {
		if ctx == nil {
			return errors.New("missing payload context")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if f.failStopIfContextDone && action == "Stop" && ctx != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}

	if actionErr != nil {
		if err, ok := actionErr[action]; ok {
			return err
		}
	}
	return nil
}

func (f *fakeDLNAPayload) StopPlaybackContext(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopPlaybackCalls++
	f.stopPlaybackCtxErr = ctx.Err()
	if f.stopPlaybackCtxErr != nil {
		return f.stopPlaybackCtxErr
	}
	return f.stopPlaybackErr
}

func (f *fakeDLNAPayload) GetTransportInfoContext(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	block := f.blockTransportUntilContextDone
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.transportErr != nil {
		return nil, f.transportErr
	}
	if len(f.transportResponses) == 0 {
		return []string{"PLAYING", "OK", "1"}, nil
	}
	resp := f.transportResponses[0]
	if len(f.transportResponses) > 1 {
		f.transportResponses = f.transportResponses[1:]
	}
	return resp, nil
}

func (f *fakeDLNAPayload) GetPositionInfoContext(context.Context) ([]string, error) {
	if f.positionErr != nil {
		return nil, f.positionErr
	}
	if len(f.positionResponse) > 0 {
		return append([]string{}, f.positionResponse...), nil
	}
	return []string{"00:30:00", "00:00:02"}, nil
}

func (f *fakeDLNAPayload) SeekSoapCallContext(_ context.Context, reltime string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seekRelTime = reltime
	return f.seekErr
}

func (f *fakeDLNAPayload) ListenAddress() string {
	return f.listenAddr
}

func (f *fakeDLNAPayload) SetContext(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setContextCalls++
	f.ctx = ctx
}

func (f *fakeDLNAPayload) MediaURL() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mediaURL
}

func (f *fakeDLNAPayload) RawPayload() *soapcalls.TVPayload {
	if f.rawPayload == nil {
		f.rawPayload = &soapcalls.TVPayload{MediaURL: f.mediaURL, CallbackURL: "http://" + f.listenAddr + "/cb-token"}
	}
	return f.rawPayload
}

func (f *fakeDLNAPayload) actionCount(action string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, a := range f.actions {
		if a == action {
			count++
		}
	}
	return count
}

type fakeServerFactory struct {
	servers []*fakeServer
}

func (f *fakeServerFactory) New(addr string) streamServer {
	s := &fakeServer{addr: addr}
	f.servers = append(f.servers, s)
	return s
}

type fakeServer struct {
	addr              string
	addCount          int
	addPaths          []string
	lastTranscodeOpts *utils.TranscodeOptions
	lastMedia         any
	lastSubtitles     any
	startCalled       bool
	startServerCalled bool
	stopCalled        bool
	lastScreen        httphandlers.Screen
}

func (f *fakeServer) AddHandler(path string, payload *soapcalls.TVPayload, transcode *utils.TranscodeOptions, media any) {
	f.addCount++
	f.addPaths = append(f.addPaths, path)
	f.lastTranscodeOpts = transcode
	f.lastMedia = media
}

func (f *fakeServer) SetDLNATranscodeSeek(payload *soapcalls.TVPayload, seconds int, subsPath string, embedded *utils.EmbeddedSubtitle, subtitleRoute string, subtitles any) {
	payload.SetTranscodeSeek(seconds, subsPath, embedded)
	if subtitleRoute != "" {
		f.AddHandler(subtitleRoute, nil, nil, subtitles)
	}
}

func (f *fakeServer) StartServing(serverStarted chan<- error) {
	f.startCalled = true
	serverStarted <- nil
}

func (f *fakeServer) StartServer(serverStarted chan<- error, media, subtitles any, tvpayload *soapcalls.TVPayload, screen httphandlers.Screen) {
	f.startServerCalled = true
	f.lastMedia = media
	// Mirror the real server's direct-play caption preparation, so a sidecar
	// type go2tv no longer accepts fails here as it does on a real cast.
	if !tvpayload.Transcode {
		preparedURL, prepared, err := httphandlers.PrepareDLNASubtitles(tvpayload.Context(), tvpayload.SubtitlesURL, subtitles, tvpayload.FFmpegPath)
		if err != nil {
			serverStarted <- err
			return
		}
		tvpayload.SubtitlesURL, subtitles = preparedURL, prepared
	}
	f.lastSubtitles = subtitles
	f.lastScreen = screen
	serverStarted <- nil
}

func (f *fakeServer) StopServer() {
	f.stopCalled = true
}

type fakeCloser struct {
	closed bool
}

func (f *fakeCloser) Close() error {
	f.closed = true
	return nil
}

func TestBeamMediaFileAndStop(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_1",
		Name:     "Living Room",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_1",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected beam result OK=true")
	}
	if result.SessionID == "" {
		t.Fatal("expected session ID")
	}
	if !strings.HasPrefix(result.MediaURL, "http://") {
		t.Fatalf("expected local media URL, got %s", result.MediaURL)
	}
	if castClient.loadCalls != 1 {
		t.Fatalf("expected load to be called once, got %d", castClient.loadCalls)
	}
	if castClient.loadType != "video/mp4" {
		t.Fatalf("expected content type video/mp4, got %s", castClient.loadType)
	}

	stopResult, err := manager.StopBeaming(context.Background(), domain.StopRequest{SessionID: result.SessionID})
	if err != nil {
		t.Fatalf("stop beaming: %v", err)
	}
	if !stopResult.OK {
		t.Fatal("expected stop OK=true")
	}
	if castClient.stopCalls != 1 {
		t.Fatalf("expected stop to be called once, got %d", castClient.stopCalls)
	}
	if castClient.closeCalls == 0 {
		t.Fatal("expected close to be called")
	}
	if len(serverFactory.servers) == 0 || !serverFactory.servers[0].stopCalled {
		t.Fatal("expected media server to be stopped")
	}
}

func TestStopBeamingSucceedsWithChromecastCloseWarning(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	client := &fakeCastClient{closeErr: errors.New("unsubscribe failed")}
	sess := &session{
		ID:         "sess_close_warning",
		DeviceID:   "dev_close_warning",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: client,
	}
	manager.initializeSessionLifecycle(sess, "playing", "")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	result, err := manager.StopBeaming(context.Background(), domain.StopRequest{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("stop beaming: %v", err)
	}
	if !result.OK {
		t.Fatal("expected stop OK=true")
	}
	if client.stopCalls != 1 {
		t.Fatalf("expected stop to be called once, got %d", client.stopCalls)
	}
	if client.closeCalls != 1 {
		t.Fatalf("expected close to be called once, got %d", client.closeCalls)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "unsubscribe failed") {
		t.Fatalf("expected close warning, got %#v", result.Warnings)
	}

	manager.mu.Lock()
	_, found := manager.sessionsByID[sess.ID]
	manager.mu.Unlock()
	if found {
		t.Fatal("expected stopped session to be detached")
	}
}

func TestStopBeamingFallsBackWhenDLNAUnsubscribeFails(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	payload := &fakeDLNAPayload{
		listenAddr: "127.0.0.1:3514",
		actionErr: map[string]error{
			"Stop": errors.New("SendtoTV unsubscribe call error: unsubscribe failed"),
		},
	}
	sess := &session{
		ID:          "sess_dlna_unsubscribe",
		DeviceID:    "dev_dlna_unsubscribe",
		DeviceName:  "Living Room TV",
		Protocol:    "dlna",
		dlnaPayload: payload,
	}
	manager.initializeSessionLifecycle(sess, "playing", "")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	result, err := manager.StopBeaming(context.Background(), domain.StopRequest{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("stop beaming: %v", err)
	}
	if !result.OK {
		t.Fatal("expected stop OK=true")
	}
	if payload.actionCount("Stop") != 1 {
		t.Fatalf("expected SendtoTV Stop exactly once, got %d", payload.actionCount("Stop"))
	}
	if payload.stopPlaybackCalls != 1 {
		t.Fatalf("expected fallback stop once, got %d", payload.stopPlaybackCalls)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "unsubscribe failed") {
		t.Fatalf("expected unsubscribe warning, got %#v", result.Warnings)
	}
}

func TestBeamMediaChromecastStartSecondsUsesLoadStartTime(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_start_cast",
		Name:     "Living Room",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}

	start := 42
	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_start_cast",
		Transcode:    "never",
		StartSeconds: &start,
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected beam result OK=true")
	}
	if castClient.loadStartTime != 42 {
		t.Fatalf("expected Chromecast load start time 42, got %d", castClient.loadStartTime)
	}
}

func TestBeamMediaChromecastStartSecondsWithTranscodingUsesFFmpegSeek(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_start_cast_tc",
		Name:     "Living Room",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}
	manager.lookPath = func(file string) (string, error) {
		if file == "ffmpeg" {
			return "/usr/bin/ffmpeg", nil
		}
		return "", errors.New("not found")
	}

	start := 42
	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_start_cast_tc",
		Transcode:    "always",
		StartSeconds: &start,
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected beam result OK=true")
	}
	if castClient.loadStartTime != 0 {
		t.Fatalf("expected Chromecast load start time 0 for transcoded stream, got %d", castClient.loadStartTime)
	}
	if len(serverFactory.servers) != 1 {
		t.Fatalf("expected one server, got %d", len(serverFactory.servers))
	}
	if serverFactory.servers[0].lastTranscodeOpts == nil {
		t.Fatal("expected transcode options to be set")
	}
	if serverFactory.servers[0].lastTranscodeOpts.SeekSeconds != 42 {
		t.Fatalf("expected ffmpeg SeekSeconds=42, got %d", serverFactory.servers[0].lastTranscodeOpts.SeekSeconds)
	}
}

func TestBeamMediaAutoDetectSidecarSubtitlesChromecast(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "movie.mp4")
	subtitlesPath := filepath.Join(tmpDir, "movie.srt")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}
	if err := os.WriteFile(subtitlesPath, []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"), 0o600); err != nil {
		t.Fatalf("write subtitles file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_subs_cast",
		Name:     "Living Room",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_subs_cast",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected beam result OK=true")
	}
	if castClient.loadSubtitle == "" {
		t.Fatal("expected sidecar subtitle URL to be auto-detected")
	}
	if len(serverFactory.servers) != 1 {
		t.Fatalf("expected one server, got %d", len(serverFactory.servers))
	}
	if serverFactory.servers[0].addCount != 2 {
		t.Fatalf("expected media + subtitles handlers, got %d", serverFactory.servers[0].addCount)
	}
}

func TestBeamMediaAutoDetectSidecarSubtitlesDLNA(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "movie.mp4")
	subtitlesPath := filepath.Join(tmpDir, "movie.vtt")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}
	if err := os.WriteFile(subtitlesPath, []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nHello\n"), 0o600); err != nil {
		t.Fatalf("write subtitles file: %v", err)
	}

	dlnaPayload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3510"}
	dlnaFactory := &fakeDLNAFactory{payloads: []*fakeDLNAPayload{dlnaPayload}}
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_subs",
		Name:     "DLNA TV",
		Address:  "http://192.168.1.10:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, dlnaFactory)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_subs",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected beam result OK=true")
	}
	if dlnaFactory.lastOptions == nil {
		t.Fatal("expected DLNA payload options to be captured")
	}
	if len(serverFactory.servers) != 1 {
		t.Fatalf("expected one subtitle/media server, got %d", len(serverFactory.servers))
	}
	if data, ok := serverFactory.servers[0].lastSubtitles.([]byte); !ok || !strings.Contains(string(data), "00:00:00,000 --> 00:00:01,000") || !strings.Contains(string(data), "Hello") {
		t.Fatalf("expected detected WebVTT converted to SRT, got %#v", serverFactory.servers[0].lastSubtitles)
	}
}

func TestBeamMediaDLNAStartSecondsDirectSeeksAfterPlay(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "movie.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	dlnaPayload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3510"}
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_start_direct",
		Name:     "DLNA TV",
		Address:  "http://192.168.1.10:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, &fakeDLNAFactory{payloads: []*fakeDLNAPayload{dlnaPayload}})
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}

	start := 30
	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_start_direct",
		Transcode:    "never",
		StartSeconds: &start,
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected beam result OK=true")
	}
	if dlnaPayload.actionCount("Play1") != 1 {
		t.Fatalf("expected Play1 once, got %d", dlnaPayload.actionCount("Play1"))
	}
	if dlnaPayload.seekRelTime != "00:00:30" {
		t.Fatalf("expected start seek reltime 00:00:30, got %q", dlnaPayload.seekRelTime)
	}
}

func TestBeamMediaDLNAStartSecondsTranscodingSetsFFmpegSeek(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "movie.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	dlnaPayload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3510"}
	dlnaFactory := &fakeDLNAFactory{payloads: []*fakeDLNAPayload{dlnaPayload}}
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_start_tc",
		Name:     "DLNA TV",
		Address:  "http://192.168.1.10:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, dlnaFactory)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.lookPath = func(file string) (string, error) {
		if file == "ffmpeg" {
			return "/usr/bin/ffmpeg", nil
		}
		return "", errors.New("not found")
	}

	start := 75
	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_start_tc",
		Transcode:    "always",
		StartSeconds: &start,
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected beam result OK=true")
	}
	if dlnaFactory.lastOptions == nil {
		t.Fatal("expected DLNA payload options to be captured")
	}
	if dlnaFactory.lastOptions.FFmpegSeek != 75 {
		t.Fatalf("expected FFmpegSeek=75, got %d", dlnaFactory.lastOptions.FFmpegSeek)
	}
	if dlnaPayload.seekRelTime != "" {
		t.Fatalf("expected no direct seek for transcoded start, got %q", dlnaPayload.seekRelTime)
	}
}

func TestPlayPauseBeamingChromecastBySessionID(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{}
	sess := &session{
		ID:         "sess_control_cast",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "paused", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	playResult, err := manager.PlayBeaming(context.Background(), domain.PlaybackControlRequest{
		SessionID: "sess_control_cast",
	})
	if err != nil {
		t.Fatalf("play beaming: %v", err)
	}
	if !playResult.OK || playResult.State != "playing" {
		t.Fatalf("unexpected play result: %#v", playResult)
	}
	if playResult.SessionID != "sess_control_cast" || playResult.DeviceID != "dev_cast" {
		t.Fatalf("unexpected play target: %#v", playResult)
	}
	if castClient.playCalls != 1 {
		t.Fatalf("expected one play call, got %d", castClient.playCalls)
	}

	pauseResult, err := manager.PauseBeaming(context.Background(), domain.PlaybackControlRequest{
		SessionID: "sess_control_cast",
	})
	if err != nil {
		t.Fatalf("pause beaming: %v", err)
	}
	if !pauseResult.OK || pauseResult.State != "paused" {
		t.Fatalf("unexpected pause result: %#v", pauseResult)
	}
	if pauseResult.SessionID != "sess_control_cast" || pauseResult.DeviceID != "dev_cast" {
		t.Fatalf("unexpected pause target: %#v", pauseResult)
	}
	if castClient.pauseCalls != 1 {
		t.Fatalf("expected one pause call, got %d", castClient.pauseCalls)
	}
}

func TestPlayPauseBeamingDLNAByTargetDevice(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	dlnaPayload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3511"}
	sess := &session{
		ID:          "sess_control_dlna",
		DeviceID:    "dev_dlna",
		DeviceName:  "Bedroom TV",
		Protocol:    "dlna",
		dlnaPayload: dlnaPayload,
	}
	manager.initializeSessionLifecycle(sess, "playing", "00:00:10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	pauseResult, err := manager.PauseBeaming(context.Background(), domain.PlaybackControlRequest{TargetDevice: "Bedroom TV"})
	if err != nil {
		t.Fatalf("pause beaming: %v", err)
	}
	if pauseResult.State != "paused" {
		t.Fatalf("expected paused state, got %s", pauseResult.State)
	}
	if dlnaPayload.actionCount("Pause") != 1 {
		t.Fatalf("expected Pause action once, got %d", dlnaPayload.actionCount("Pause"))
	}

	playResult, err := manager.PlayBeaming(context.Background(), domain.PlaybackControlRequest{TargetDevice: "Bedroom TV"})
	if err != nil {
		t.Fatalf("play beaming: %v", err)
	}
	if playResult.State != "playing" {
		t.Fatalf("expected playing state, got %s", playResult.State)
	}
	if dlnaPayload.actionCount("Play") != 1 {
		t.Fatalf("expected Play action once, got %d", dlnaPayload.actionCount("Play"))
	}
	if dlnaPayload.actionCount("Play1") != 0 {
		t.Fatalf("expected Play1 not to be used for resume, got %d", dlnaPayload.actionCount("Play1"))
	}
}

func TestPauseBeamingRequiresTarget(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	_, err := manager.PauseBeaming(context.Background(), domain.PlaybackControlRequest{})
	if err == nil {
		t.Fatal("expected error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "INTERNAL_ERROR" {
		t.Fatalf("expected INTERNAL_ERROR, got %s", toolErr.Code)
	}
}

func TestSeekBeamingChromecastBySessionID(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{}
	sess := &session{
		ID:         "sess_seek_cast",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	seekPosition := 95
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:       "sess_seek_cast",
		PositionSeconds: &seekPosition,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if !result.OK {
		t.Fatal("expected seek OK=true")
	}
	if result.SessionID != "sess_seek_cast" {
		t.Fatalf("unexpected session id: %s", result.SessionID)
	}
	if result.DeviceID != "dev_cast" {
		t.Fatalf("unexpected device id: %s", result.DeviceID)
	}
	if castClient.seekCalls != 1 {
		t.Fatalf("expected one seek call, got %d", castClient.seekCalls)
	}
	if castClient.seekSeconds != 95 {
		t.Fatalf("expected seek position 95, got %d", castClient.seekSeconds)
	}
	if result.RequestedMode != "absolute_seconds" {
		t.Fatalf("expected absolute_seconds, got %s", result.RequestedMode)
	}
	if result.ResolvedPositionSeconds != 95 {
		t.Fatalf("expected resolved_position_seconds=95, got %d", result.ResolvedPositionSeconds)
	}
	if result.DurationSeconds != nil {
		t.Fatalf("expected no duration for absolute seek, got %v", *result.DurationSeconds)
	}
}

func TestGetBeamingStatusChromecastUsesCastStatus(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{
		statuses: []castprotocol.CastStatus{
			{
				PlayerState: "PAUSED",
				CurrentTime: 42,
				Duration:    300,
				MediaTitle:  "Remote Title",
				ContentType: "video/mp4",
			},
		},
	}
	sess := &session{
		ID:          "sess_status_cast",
		DeviceID:    "dev_cast",
		DeviceName:  "Living Room",
		Protocol:    "chromecast",
		MediaURL:    "http://127.0.0.1:3500/media.mp4",
		Title:       "Session Title",
		ContentType: "application/octet-stream",
		castClient:  castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	result, err := manager.GetBeamingStatus(context.Background(), domain.StatusRequest{
		SessionID: "sess_status_cast",
	})
	if err != nil {
		t.Fatalf("get beaming status: %v", err)
	}
	if !result.OK {
		t.Fatal("expected status OK=true")
	}
	if result.State != "paused" {
		t.Fatalf("expected paused state, got %s", result.State)
	}
	if result.PositionSeconds == nil || *result.PositionSeconds != 42 {
		t.Fatalf("expected position 42, got %#v", result.PositionSeconds)
	}
	if result.DurationSeconds == nil || *result.DurationSeconds != 300 {
		t.Fatalf("expected duration 300, got %#v", result.DurationSeconds)
	}
	if result.Title != "Remote Title" {
		t.Fatalf("expected remote title, got %q", result.Title)
	}
	if result.ContentType != "video/mp4" {
		t.Fatalf("expected video/mp4 content type, got %q", result.ContentType)
	}
	if castClient.statusCalls != 1 {
		t.Fatalf("expected one status call, got %d", castClient.statusCalls)
	}
}

func TestGetBeamingStatusDLNAUsesTransportAndPositionInfo(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	dlnaPayload := &fakeDLNAPayload{
		listenAddr:         "127.0.0.1:3511",
		transportResponses: [][]string{{"PLAYING", "OK", "1"}},
		positionResponse:   []string{"00:10:00", "00:01:05"},
	}
	sess := &session{
		ID:          "sess_status_dlna",
		DeviceID:    "dev_dlna",
		DeviceName:  "Bedroom TV",
		Protocol:    "dlna",
		MediaURL:    "http://127.0.0.1:3511/media.mp4",
		Title:       "Local Movie",
		ContentType: "video/mp4",
		dlnaPayload: dlnaPayload,
	}
	manager.initializeSessionLifecycle(sess, "buffering", "")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	result, err := manager.GetBeamingStatus(context.Background(), domain.StatusRequest{
		TargetDevice: "Bedroom TV",
	})
	if err != nil {
		t.Fatalf("get beaming status: %v", err)
	}
	if !result.OK {
		t.Fatal("expected status OK=true")
	}
	if result.State != "playing" {
		t.Fatalf("expected playing state, got %s", result.State)
	}
	if result.PositionSeconds == nil || *result.PositionSeconds != 65 {
		t.Fatalf("expected position 65, got %#v", result.PositionSeconds)
	}
	if result.DurationSeconds == nil || *result.DurationSeconds != 600 {
		t.Fatalf("expected duration 600, got %#v", result.DurationSeconds)
	}
	if result.Title != "Local Movie" {
		t.Fatalf("expected session title, got %q", result.Title)
	}
	if result.ContentType != "video/mp4" {
		t.Fatalf("expected session content type, got %q", result.ContentType)
	}
}

func TestSeekBeamingChromecastTranscodedBySessionID(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())
	subtitlesPath := filepath.Join(t.TempDir(), "subs.srt")
	if err := os.WriteFile(subtitlesPath, []byte("1\n00:01:40,000 --> 00:01:42,000\nHello\n"), 0o600); err != nil {
		t.Fatalf("write subtitles: %v", err)
	}

	castClient := &fakeCastClient{}
	server := &fakeServer{addr: "127.0.0.1:3551"}
	sess := &session{
		ID:            "sess_seek_cast_tc",
		DeviceID:      "dev_cast",
		DeviceName:    "Living Room",
		Protocol:      "chromecast",
		Transcoding:   true,
		MediaURL:      "http://127.0.0.1:3551/media-old.mp4",
		mediaDuration: 200,
		castClient:    castClient,
		httpServer:    server,
		castSeekPlan: &chromecastTranscodeSeek{
			sourcePath: "/tmp/video.mp4",
			ffmpegPath: "/usr/bin/ffmpeg",
			subsPath:   subtitlesPath,
			route:      "/media-new.mp4",
		},
	}
	manager.initializeSessionLifecycle(sess, "playing", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	seekPosition := 95
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:       "sess_seek_cast_tc",
		PositionSeconds: &seekPosition,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if !result.OK {
		t.Fatal("expected seek OK=true")
	}
	if castClient.seekCalls != 0 {
		t.Fatalf("expected native Seek to be skipped for transcoded session, got %d calls", castClient.seekCalls)
	}
	if castClient.loadOnExistingCalls != 1 {
		t.Fatalf("expected one LoadOnExisting call, got %d", castClient.loadOnExistingCalls)
	}
	if castClient.loadURL != "http://127.0.0.1:3551/media-new.mp4" {
		t.Fatalf("unexpected load URL: %s", castClient.loadURL)
	}
	if server.addCount != 1 {
		t.Fatalf("expected one handler update, got %d", server.addCount)
	}
	if len(server.addPaths) == 0 || server.addPaths[0] != "/media-new.mp4" {
		t.Fatalf("unexpected handler paths: %v", server.addPaths)
	}
	if server.lastTranscodeOpts == nil {
		t.Fatal("expected transcode options for handler update")
	}
	if server.lastTranscodeOpts.SeekSeconds != 95 {
		t.Fatalf("expected SeekSeconds=95, got %d", server.lastTranscodeOpts.SeekSeconds)
	}
	if mediaPath, ok := server.lastMedia.(string); !ok || mediaPath != "/tmp/video.mp4" {
		t.Fatalf("unexpected handler media value: %#v", server.lastMedia)
	}
}

func TestSeekBeamingDLNAByTargetDevice(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	dlnaPayload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3511"}
	sess := &session{
		ID:          "sess_seek_dlna",
		DeviceID:    "dev_dlna",
		DeviceName:  "Bedroom TV",
		Protocol:    "dlna",
		dlnaPayload: dlnaPayload,
	}
	manager.initializeSessionLifecycle(sess, "playing", "00:00:10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	seekPosition := 90
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		TargetDevice:    "Bedroom TV",
		PositionSeconds: &seekPosition,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if !result.OK {
		t.Fatal("expected seek OK=true")
	}
	if dlnaPayload.seekRelTime != "00:01:30" {
		t.Fatalf("expected DLNA reltime 00:01:30, got %s", dlnaPayload.seekRelTime)
	}
	if result.RequestedMode != "absolute_seconds" {
		t.Fatalf("expected absolute_seconds, got %s", result.RequestedMode)
	}
}

func TestSeekBeamingDLNATranscodedByTargetDevice(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	dlnaPayload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3511"}
	dlnaPayload.rawPayload = &soapcalls.TVPayload{FFmpegSeek: 0}
	sess := &session{
		ID:          "sess_seek_dlna_tc",
		DeviceID:    "dev_dlna",
		DeviceName:  "Bedroom TV",
		Protocol:    "dlna",
		Transcoding: true,
		dlnaPayload: dlnaPayload,
	}
	manager.initializeSessionLifecycle(sess, "playing", "00:00:10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	seekPosition := 90
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		TargetDevice:    "Bedroom TV",
		PositionSeconds: &seekPosition,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if !result.OK {
		t.Fatal("expected seek OK=true")
	}
	if dlnaPayload.actionCount("Play1") != 1 {
		t.Fatalf("expected Play1 action once, got %d", dlnaPayload.actionCount("Play1"))
	}
	if dlnaPayload.RawPayload().FFmpegSeek != 90 {
		t.Fatalf("expected FFmpegSeek=90, got %d", dlnaPayload.RawPayload().FFmpegSeek)
	}
	if dlnaPayload.seekRelTime != "" {
		t.Fatalf("transcoded restart must not seek the renderer a second time, got %s", dlnaPayload.seekRelTime)
	}
}

func TestSeekBeamingRequiresTarget(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	seekPosition := 30
	_, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		PositionSeconds: &seekPosition,
	})
	if err == nil {
		t.Fatal("expected error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "INTERNAL_ERROR" {
		t.Fatalf("expected INTERNAL_ERROR, got %s", toolErr.Code)
	}
}

func TestSeekBeamingChromecastByPercent(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{
		statuses: []castprotocol.CastStatus{
			{PlayerState: "PLAYING", CurrentTime: 10, Duration: 200},
		},
	}
	sess := &session{
		ID:         "sess_seek_pct",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	percent := 50.0
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:       "sess_seek_pct",
		PositionPercent: &percent,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if castClient.seekSeconds != 100 {
		t.Fatalf("expected seek position 100, got %d", castClient.seekSeconds)
	}
	if result.RequestedMode != "percent" {
		t.Fatalf("expected requested_mode percent, got %s", result.RequestedMode)
	}
	if result.ResolvedPositionSeconds != 100 {
		t.Fatalf("expected resolved_position_seconds 100, got %d", result.ResolvedPositionSeconds)
	}
	if result.DurationSeconds == nil || *result.DurationSeconds != 200 {
		t.Fatalf("expected duration_seconds 200, got %#v", result.DurationSeconds)
	}
}

func TestSeekBeamingDLNAFromEnd(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	dlnaPayload := &fakeDLNAPayload{
		listenAddr:         "127.0.0.1:3511",
		positionResponse:   []string{"00:03:00", "00:00:10"},
		transportResponses: [][]string{{"PLAYING", "OK", "1"}},
	}
	sess := &session{
		ID:          "sess_seek_end",
		DeviceID:    "dev_dlna",
		DeviceName:  "Bedroom TV",
		Protocol:    "dlna",
		dlnaPayload: dlnaPayload,
	}
	manager.initializeSessionLifecycle(sess, "playing", "00:00:10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	fromEnd := 10
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		TargetDevice:   "Bedroom TV",
		FromEndSeconds: &fromEnd,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if dlnaPayload.seekRelTime != "00:02:50" {
		t.Fatalf("expected DLNA reltime 00:02:50, got %s", dlnaPayload.seekRelTime)
	}
	if result.RequestedMode != "from_end_seconds" {
		t.Fatalf("expected requested_mode from_end_seconds, got %s", result.RequestedMode)
	}
	if result.ResolvedPositionSeconds != 170 {
		t.Fatalf("expected resolved_position_seconds 170, got %d", result.ResolvedPositionSeconds)
	}
	if result.DurationSeconds == nil || *result.DurationSeconds != 180 {
		t.Fatalf("expected duration_seconds 180, got %#v", result.DurationSeconds)
	}
}

func TestSeekBeamingChromecastDeltaBySessionID(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{
		statuses: []castprotocol.CastStatus{
			{PlayerState: "PLAYING", CurrentTime: 120, Duration: 300},
		},
	}
	sess := &session{
		ID:         "sess_seek_delta",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "120")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	delta := -15
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:    "sess_seek_delta",
		DeltaSeconds: &delta,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if castClient.seekSeconds != 105 {
		t.Fatalf("expected seek position 105, got %d", castClient.seekSeconds)
	}
	if result.RequestedMode != "delta_seconds" {
		t.Fatalf("expected requested_mode delta_seconds, got %s", result.RequestedMode)
	}
	if result.ResolvedPositionSeconds != 105 {
		t.Fatalf("expected resolved_position_seconds 105, got %d", result.ResolvedPositionSeconds)
	}
	if result.DurationSeconds == nil || *result.DurationSeconds != 300 {
		t.Fatalf("expected duration_seconds 300, got %#v", result.DurationSeconds)
	}
}

func TestSeekBeamingDeltaClampsBounds(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{
		statuses: []castprotocol.CastStatus{
			{PlayerState: "PLAYING", CurrentTime: 5, Duration: 100},
			{PlayerState: "PLAYING", CurrentTime: 95, Duration: 100},
		},
	}
	sess := &session{
		ID:         "sess_seek_delta_bounds",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "5")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	rewind := -20
	resultLow, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:    "sess_seek_delta_bounds",
		DeltaSeconds: &rewind,
	})
	if err != nil {
		t.Fatalf("seek beaming low clamp: %v", err)
	}
	if resultLow.ResolvedPositionSeconds != 0 {
		t.Fatalf("expected resolved low clamp to 0, got %d", resultLow.ResolvedPositionSeconds)
	}

	skip := 20
	resultHigh, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:    "sess_seek_delta_bounds",
		DeltaSeconds: &skip,
	})
	if err != nil {
		t.Fatalf("seek beaming high clamp: %v", err)
	}
	if resultHigh.ResolvedPositionSeconds != 100 {
		t.Fatalf("expected resolved high clamp to 100, got %d", resultHigh.ResolvedPositionSeconds)
	}
}

func TestSeekBeamingRelativeFailsWhenDurationUnknown(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{
		statuses: []castprotocol.CastStatus{
			{PlayerState: "PLAYING", CurrentTime: 10, Duration: 0},
		},
	}
	sess := &session{
		ID:         "sess_seek_unknown",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	percent := 50.0
	_, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:       "sess_seek_unknown",
		PositionPercent: &percent,
	})
	if err == nil {
		t.Fatal("expected error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "SEEK_DURATION_UNKNOWN" {
		t.Fatalf("expected SEEK_DURATION_UNKNOWN, got %s", toolErr.Code)
	}
}

func TestSeekBeamingRequiresExactlyOneMode(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{}
	sess := &session{
		ID:         "sess_seek_mode",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	_, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID: "sess_seek_mode",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if toolErr, ok := err.(*domain.ToolError); !ok || toolErr.Code != "SEEK_MODE_INVALID" {
		t.Fatalf("expected SEEK_MODE_INVALID, got %#v", err)
	}

	seekPos := 10
	percent := 50.0
	_, err = manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:       "sess_seek_mode",
		PositionSeconds: &seekPos,
		PositionPercent: &percent,
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if toolErr, ok := err.(*domain.ToolError); !ok || toolErr.Code != "SEEK_MODE_INVALID" {
		t.Fatalf("expected SEEK_MODE_INVALID, got %#v", err)
	}
}

func TestSeekBeamingRelativeEdgeBounds(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{
		statuses: []castprotocol.CastStatus{
			{PlayerState: "PLAYING", CurrentTime: 0, Duration: 200},
			{PlayerState: "PLAYING", CurrentTime: 0, Duration: 200},
			{PlayerState: "PLAYING", CurrentTime: 0, Duration: 200},
		},
	}
	sess := &session{
		ID:         "sess_seek_bounds",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "0")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	zero := 0.0
	resultZero, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:       "sess_seek_bounds",
		PositionPercent: &zero,
	})
	if err != nil {
		t.Fatalf("seek 0%%: %v", err)
	}
	if resultZero.ResolvedPositionSeconds != 0 {
		t.Fatalf("expected 0%% to resolve to 0, got %d", resultZero.ResolvedPositionSeconds)
	}

	hundred := 100.0
	resultHundred, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:       "sess_seek_bounds",
		PositionPercent: &hundred,
	})
	if err != nil {
		t.Fatalf("seek 100%%: %v", err)
	}
	if resultHundred.ResolvedPositionSeconds != 200 {
		t.Fatalf("expected 100%% to resolve to 200, got %d", resultHundred.ResolvedPositionSeconds)
	}

	fromEnd := 999
	resultFromEnd, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:      "sess_seek_bounds",
		FromEndSeconds: &fromEnd,
	})
	if err != nil {
		t.Fatalf("seek from end: %v", err)
	}
	if resultFromEnd.ResolvedPositionSeconds != 0 {
		t.Fatalf("expected from-end larger than duration to resolve to 0, got %d", resultFromEnd.ResolvedPositionSeconds)
	}
}

func TestBeamMediaHLSURLDirectCast(t *testing.T) {
	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_1",
		Name:     "Living Room",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       "https://example.com/live/stream.m3u8",
		TargetDevice: "Living Room",
		Transcode:    "auto",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if result.MediaURL != "https://example.com/live/stream.m3u8" {
		t.Fatalf("expected direct HLS URL, got %s", result.MediaURL)
	}
	if !castClient.loadLive {
		t.Fatal("expected HLS load to be marked as live")
	}
	if len(serverFactory.servers) != 0 {
		t.Fatal("expected no local server for direct HLS URL")
	}
}

func TestBeamMediaResolveDeviceFallsBackToLongerDiscoveryTimeout(t *testing.T) {
	discovery := &fakeDiscovery{
		devicesByCall: [][]domain.Device{
			{},
			{
				{
					ID:       "dev_1",
					Name:     "Living Room TV (Chromecast)",
					Address:  "http://127.0.0.1:8009",
					Protocol: "chromecast",
				},
			},
		},
	}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       "https://example.com/live/stream.m3u8",
		TargetDevice: "dev_1",
		Transcode:    "auto",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}

	if len(discovery.timeoutCalls) < 2 {
		t.Fatalf("expected at least 2 discovery calls, got %d", len(discovery.timeoutCalls))
	}
	if discovery.timeoutCalls[0] != defaultDiscoveryTimeoutMS {
		t.Fatalf("expected first timeout %d, got %d", defaultDiscoveryTimeoutMS, discovery.timeoutCalls[0])
	}
	if discovery.timeoutCalls[1] != fallbackDiscoveryTimeoutMS {
		t.Fatalf("expected second timeout %d, got %d", fallbackDiscoveryTimeoutMS, discovery.timeoutCalls[1])
	}
	// The retry must follow a refresh, or it re-reads the same cached list.
	if len(discovery.refreshBeforeCall) != 1 || discovery.refreshBeforeCall[0] != 1 {
		t.Fatalf("expected one refresh between the first and second lookups, got %v", discovery.refreshBeforeCall)
	}
	if discovery.refreshTimeouts[0] != fallbackDiscoveryTimeoutMS {
		t.Fatalf("expected refresh bounded by %d, got %d", fallbackDiscoveryTimeoutMS, discovery.refreshTimeouts[0])
	}
}

func TestBeamMediaResolveDeviceSkipsRefreshOnFirstMatch(t *testing.T) {
	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_1",
		Name:     "Living Room TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	manager := NewManager(discovery, &fakeCastFactory{client: &fakeCastClient{}}, nil)
	defer manager.Close(context.Background())

	if _, err := manager.resolveDevice(context.Background(), "Living Room TV"); err != nil {
		t.Fatalf("resolve device: %v", err)
	}
	if len(discovery.refreshBeforeCall) != 0 {
		t.Fatalf("expected no refresh when the cached list matches, got %d", len(discovery.refreshBeforeCall))
	}
}

func TestBeamMediaResolveDeviceMatchesChromecastSuffixedName(t *testing.T) {
	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_1",
		Name:     "Living Room TV (Chromecast)",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       "https://example.com/live/stream.m3u8",
		TargetDevice: "Living Room TV",
		Transcode:    "auto",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if castClient.loadCalls != 1 {
		t.Fatalf("expected load to be called once, got %d", castClient.loadCalls)
	}
}

func TestBeamMediaChromecastURLDirectMP4UsesOriginalURL(t *testing.T) {
	const sourceURL = "https://example.com/video.mp4"
	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_url_direct",
		Name:     "Direct URL TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	probe := &fakeCloser{}
	manager.prepareURLMedia = func(ctx context.Context, sourceURL string) (any, string, error) {
		return probe, "video/mp4", nil
	}

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       sourceURL,
		TargetDevice: "dev_url_direct",
		Transcode:    "auto",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if result.MediaURL != sourceURL {
		t.Fatalf("expected original source URL, got %s", result.MediaURL)
	}
	if castClient.loadURL != sourceURL {
		t.Fatalf("expected Chromecast load URL %s, got %s", sourceURL, castClient.loadURL)
	}
	if castClient.loadType != "video/mp4" {
		t.Fatalf("expected video/mp4 load type, got %s", castClient.loadType)
	}
	if !castClient.loadLive {
		t.Fatal("expected direct URL load to be marked live")
	}
	if !probe.closed {
		t.Fatal("expected URL probe stream to be closed")
	}
	if len(serverFactory.servers) != 0 {
		t.Fatalf("expected no local media server for direct URL playback, got %d", len(serverFactory.servers))
	}
	if len(result.Warnings) == 0 || !strings.Contains(result.Warnings[0], "direct URL stream") {
		t.Fatalf("expected direct URL warning, got %#v", result.Warnings)
	}
}

func TestBeamMediaChromecastURLDirectMP4HostsOnlySubtitles(t *testing.T) {
	tmpDir := t.TempDir()
	subtitlesPath := filepath.Join(tmpDir, "subs.vtt")
	if err := os.WriteFile(subtitlesPath, []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\ncaption\n"), 0o600); err != nil {
		t.Fatalf("write subtitles: %v", err)
	}

	const sourceURL = "https://example.com/video.mp4"
	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_url_subtitles",
		Name:     "Direct URL Subtitles TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3573", nil
	}
	probe := &fakeCloser{}
	manager.prepareURLMedia = func(ctx context.Context, sourceURL string) (any, string, error) {
		return probe, "video/mp4", nil
	}

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:        sourceURL,
		TargetDevice:  "dev_url_subtitles",
		Transcode:     "never",
		SubtitlesPath: subtitlesPath,
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if result.MediaURL != sourceURL {
		t.Fatalf("expected original source URL, got %s", result.MediaURL)
	}
	if castClient.loadURL != sourceURL {
		t.Fatalf("expected Chromecast load URL %s, got %s", sourceURL, castClient.loadURL)
	}
	if castClient.loadSubtitle == "" || !strings.HasPrefix(castClient.loadSubtitle, "http://127.0.0.1:3573/subs-") {
		t.Fatalf("expected hosted subtitle URL, got %s", castClient.loadSubtitle)
	}
	if !probe.closed {
		t.Fatal("expected URL probe stream to be closed")
	}
	if len(serverFactory.servers) != 1 {
		t.Fatalf("expected one subtitle server, got %d", len(serverFactory.servers))
	}
	if !serverFactory.servers[0].startCalled {
		t.Fatal("expected subtitle server to start")
	}
	if serverFactory.servers[0].addCount != 1 {
		t.Fatalf("expected only subtitles handler, got %d handlers", serverFactory.servers[0].addCount)
	}
	if data, ok := serverFactory.servers[0].lastMedia.([]byte); !ok || !strings.HasPrefix(string(data), "WEBVTT") || !strings.Contains(string(data), "caption") {
		t.Fatalf("expected prepared WebVTT subtitle bytes, got %#v", serverFactory.servers[0].lastMedia)
	}
}

func TestBeamMediaTranscodeAlwaysNeedsFFmpeg(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_1",
		Name:     "Living Room",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.lookPath = func(file string) (string, error) {
		return "", errors.New("missing")
	}
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3500", nil
	}

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_1",
		Transcode:    "always",
	})
	if err == nil {
		t.Fatal("expected error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "FFMPEG_NOT_FOUND" {
		t.Fatalf("expected FFMPEG_NOT_FOUND, got %s", toolErr.Code)
	}
	if len(toolErr.SuggestedFixes) < 3 {
		t.Fatalf("expected OS install guidance, got %v", toolErr.SuggestedFixes)
	}
	if !containsWarning(toolErr.SuggestedFixes, "Linux:") || !containsWarning(toolErr.SuggestedFixes, "macOS:") || !containsWarning(toolErr.SuggestedFixes, "Windows:") {
		t.Fatalf("expected Linux/macOS/Windows install guidance, got %v", toolErr.SuggestedFixes)
	}
}

func TestBeamMediaRetriesTransientChromecastConnect(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_retry_connect",
		Name:     "Retry TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{
		connectErrs: []error{
			errors.New("i/o timeout"),
			nil,
		},
	}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3560", nil
	}
	manager.retryBaseBackoff = time.Millisecond
	manager.retryMaxBackoff = 2 * time.Millisecond

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_retry_connect",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if castClient.connectCalls != 2 {
		t.Fatalf("expected two connect attempts, got %d", castClient.connectCalls)
	}
}

func TestBeamMediaRetryExhaustionReturnsDeterministicError(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_retry_fail",
		Name:     "Retry Fail TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{
		connectErrs: []error{
			errors.New("connection reset by peer"),
			errors.New("connection reset by peer"),
			errors.New("connection reset by peer"),
		},
	}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3561", nil
	}
	manager.retryBaseBackoff = time.Millisecond
	manager.retryMaxBackoff = 2 * time.Millisecond
	manager.retryAttempts = 3

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_retry_fail",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected retry exhaustion error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "DEVICE_UNREACHABLE" {
		t.Fatalf("expected DEVICE_UNREACHABLE, got %s", toolErr.Code)
	}
	if castClient.connectCalls != 3 {
		t.Fatalf("expected three connect attempts, got %d", castClient.connectCalls)
	}
}

func TestBeamMediaChromecastOperationTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_timeout_cast",
		Name:     "Timeout TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{connectDelay: 300 * time.Millisecond}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3562", nil
	}
	manager.retryAttempts = 1
	manager.beamOperationTimeout = 40 * time.Millisecond

	started := time.Now()
	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_timeout_cast",
		Transcode:    "never",
	})
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("expected timeout to fail fast, elapsed=%s", elapsed)
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "DEVICE_UNREACHABLE" {
		t.Fatalf("expected DEVICE_UNREACHABLE, got %s", toolErr.Code)
	}
	if !strings.Contains(strings.ToLower(toolErr.Message), "context deadline exceeded") {
		t.Fatalf("expected context deadline message, got %q", toolErr.Message)
	}
}

func TestBeamMediaChromecastLoadDeadlineGraceAllowsLateSuccess(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_load_grace",
		Name:     "Grace TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{loadDelay: 120 * time.Millisecond}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3564", nil
	}
	manager.retryAttempts = 1
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.chromecastLoadDeadlineGrace = 300 * time.Millisecond

	started := time.Now()
	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_load_grace",
		Transcode:    "never",
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected OK result")
	}
	if elapsed < 100*time.Millisecond {
		t.Fatalf("expected to wait for delayed load completion, elapsed=%s", elapsed)
	}
	if elapsed > 650*time.Millisecond {
		t.Fatalf("expected load completion within grace window, elapsed=%s", elapsed)
	}
}

func TestBeamMediaChromecastLoadDeadlineGraceStillTimesOut(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_load_timeout",
		Name:     "Timeout Load TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	castClient := &fakeCastClient{loadDelay: 400 * time.Millisecond}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3565", nil
	}
	manager.retryAttempts = 1
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.chromecastLoadDeadlineGrace = 90 * time.Millisecond

	started := time.Now()
	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_load_timeout",
		Transcode:    "never",
	})
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("expected timeout after grace window, elapsed=%s", elapsed)
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "PROTOCOL_ERROR" {
		t.Fatalf("expected PROTOCOL_ERROR, got %s", toolErr.Code)
	}
	if !strings.Contains(strings.ToLower(toolErr.Message), "context deadline exceeded") {
		t.Fatalf("expected context deadline message, got %q", toolErr.Message)
	}
}

func TestBeamMediaChromecastUnblocksOnPlayingFeedback(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_playing_ack",
		Name:     "Playing Ack TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	releaseLoad := make(chan struct{})
	castClient := &fakeCastClient{
		loadBlock: releaseLoad,
		statuses: []castprotocol.CastStatus{
			{PlayerState: "BUFFERING"},
			{PlayerState: "PLAYING"},
			{PlayerState: "PLAYING"},
		},
	}
	manager := NewManager(discovery, &fakeCastFactory{client: castClient}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3566", nil
	}
	manager.retryAttempts = 1
	manager.beamOperationTimeout = 2 * time.Second
	manager.chromecastLoadDeadlineGrace = 0
	manager.chromecastStatusPollEvery = 25 * time.Millisecond

	started := time.Now()
	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_playing_ack",
		Transcode:    "never",
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected OK result")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected beam_media to return quickly after playing feedback, elapsed=%s", elapsed)
	}

	// Release the blocked fake Load() call so the goroutine can exit in the test process.
	close(releaseLoad)
}

func TestBeamMediaDLNAOperationTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	payload := &fakeDLNAPayload{
		listenAddr:                "127.0.0.1:3563",
		blockPlayUntilContextDone: true,
		transportResponses:        [][]string{{"STOPPED", "OK", "1"}},
	}
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_timeout",
		Name:     "Timeout DLNA",
		Address:  "http://192.168.1.13:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, &fakeDLNAFactory{payloads: []*fakeDLNAPayload{payload}})
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.dlnaPlayStartTimeout = 40 * time.Millisecond

	started := time.Now()
	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_timeout",
		Transcode:    "never",
	})
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("expected timeout to fail fast, elapsed=%s", elapsed)
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "PROTOCOL_ERROR" {
		t.Fatalf("expected PROTOCOL_ERROR, got %s", toolErr.Code)
	}
	if !strings.Contains(strings.ToLower(toolErr.Message), "context deadline exceeded") {
		t.Fatalf("expected context deadline message, got %q", toolErr.Message)
	}
	if payload.actionCount("Stop") != 1 {
		t.Fatalf("expected renderer Stop after Play1 ran out of time, got %d", payload.actionCount("Stop"))
	}
}

func newDLNAPlayTestManager(t *testing.T, payload *fakeDLNAPayload, deviceID string) (*Manager, string) {
	t.Helper()
	mediaPath := filepath.Join(t.TempDir(), "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       deviceID,
		Name:     "Slow TV",
		Address:  "http://192.168.1.14:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, &fakeDLNAFactory{payloads: []*fakeDLNAPayload{payload}})
	t.Cleanup(func() { manager.Close(context.Background()) })
	manager.serverFactory = &fakeServerFactory{}
	return manager, mediaPath
}

func TestBeamMediaDLNAPlayOutlivesOperationTimeout(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3564", playDelay: 150 * time.Millisecond}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_slow_play")
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.dlnaPlayStartTimeout = 2 * time.Second

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_slow_play",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("expected slow Play reply to succeed within its own budget: %v", err)
	}
	if !result.OK {
		t.Fatal("expected OK result")
	}
}

func TestBeamMediaDLNAPlayHonorsCallerCancellation(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3565", blockPlayUntilContextDone: true}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_cancel_play")
	manager.dlnaPlayStartTimeout = 10 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancel)
	started := time.Now()
	_, err := manager.BeamMedia(ctx, domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_cancel_play",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("expected caller cancellation to abort Play, elapsed=%s", elapsed)
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected context canceled, got %v", err)
	}
}

func TestBeamMediaDLNASlowPlayThenStartSeek(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3580", playDelay: 150 * time.Millisecond}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_slow_seek")
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.dlnaPlayStartTimeout = 2 * time.Second
	start := 30

	if _, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_slow_seek",
		Transcode:    "never",
		StartSeconds: &start,
	}); err != nil {
		t.Fatalf("expected start seek after a slow Play to get its own budget: %v", err)
	}
	payload.mu.Lock()
	defer payload.mu.Unlock()
	if payload.seekRelTime != "00:00:30" {
		t.Fatalf("expected start seek to 00:00:30, got %q", payload.seekRelTime)
	}
}

func TestBeamMediaDLNAPlayHonorsLateCallerCancellation(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3581", blockPlayUntilContextDone: true}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_late_cancel")
	// Cancel well after the preparation deadline has passed.
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.dlnaPlayStartTimeout = 10 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	started := time.Now()
	_, err := manager.BeamMedia(ctx, domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_late_cancel",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("expected late cancellation to abort Play, elapsed=%s", elapsed)
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected context canceled, got %v", err)
	}
}

func TestBeamMediaDLNAPlayHonorsCallerDeadline(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3582", blockPlayUntilContextDone: true}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_caller_deadline")
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.dlnaPlayStartTimeout = 10 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := manager.BeamMedia(ctx, domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_caller_deadline",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected caller deadline error")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("expected caller deadline to bound Play, elapsed=%s", elapsed)
	}
}

func TestBeamMediaDLNAPlayFailureStopsRenderer(t *testing.T) {
	payload := &fakeDLNAPayload{
		listenAddr: "127.0.0.1:3583",
		actionErr:  map[string]error{"Play1": errors.New("SendtoTV Play/Stop/Pause action error: rejected")},
	}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_play_fail")

	if _, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_play_fail",
		Transcode:    "never",
	}); err == nil {
		t.Fatal("expected Play1 failure")
	}
	if payload.actionCount("Stop") != 1 {
		t.Fatalf("expected renderer Stop after failed Play1, got %d", payload.actionCount("Stop"))
	}
}

func TestBeamMediaDLNAProtocolInfoFailureSkipsRendererStop(t *testing.T) {
	payload := &fakeDLNAPayload{
		listenAddr: "127.0.0.1:3584",
		actionErr:  map[string]error{"Play1": errors.New("SendtoTV getProtocolInfo call error: bad response")},
	}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_protocol_fail")

	if _, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_protocol_fail",
		Transcode:    "never",
	}); err == nil {
		t.Fatal("expected Play1 failure")
	}
	if payload.actionCount("Stop") != 0 {
		t.Fatalf("expected no renderer Stop when Play1 failed before changing renderer state, got %d", payload.actionCount("Stop"))
	}
}

func TestBeamMediaDLNAPlayReplyTimeoutIsNotRetried(t *testing.T) {
	payload := &fakeDLNAPayload{
		listenAddr: "127.0.0.1:3585",
		actionErr:  map[string]error{"Play1": errors.New("SendtoTV Play/Stop/Pause action error: Post: i/o timeout")},
	}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_play_reply_timeout")

	if _, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_play_reply_timeout",
		Transcode:    "never",
	}); err == nil {
		t.Fatal("expected Play1 failure")
	}
	if got := payload.actionCount("Play1"); got != 1 {
		t.Fatalf("expected a timed-out Play1 not to be retried, got %d attempts", got)
	}
}

func TestBeamMediaDLNAPlayRetriesRefusedConnection(t *testing.T) {
	payload := &fakeDLNAPayload{
		listenAddr: "127.0.0.1:3586",
		actionErr:  map[string]error{"Play1": errors.New("SendtoTV subscribe call error: connection refused")},
	}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_play_refused")
	manager.retryBaseBackoff = time.Millisecond
	manager.retryMaxBackoff = time.Millisecond

	if _, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_play_refused",
		Transcode:    "never",
	}); err == nil {
		t.Fatal("expected Play1 failure")
	}
	if got := payload.actionCount("Play1"); got != manager.retryAttempts {
		t.Fatalf("expected refused Play1 to be retried %d times, got %d", manager.retryAttempts, got)
	}
}

func TestBeamMediaDLNAPlayBudgetExpiredButRendererStarted(t *testing.T) {
	payload := &fakeDLNAPayload{
		listenAddr:                "127.0.0.1:3587",
		blockPlayUntilContextDone: true,
		transportResponses:        [][]string{{"TRANSITIONING", "OK", "1"}},
	}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_play_started_late")
	manager.dlnaPlayStartTimeout = 40 * time.Millisecond

	if _, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_play_started_late",
		Transcode:    "never",
	}); err != nil {
		t.Fatalf("expected a renderer that started after the Play budget to count as started: %v", err)
	}
	if payload.actionCount("Stop") != 0 {
		t.Fatalf("expected no Stop for a renderer that started, got %d", payload.actionCount("Stop"))
	}
}

func TestBeamMediaDLNAPayloadContextOutlivesStartupDuringSlowPlay(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3588", playDelay: 150 * time.Millisecond}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_payload_ctx")
	manager.beamOperationTimeout = 40 * time.Millisecond
	manager.dlnaPlayStartTimeout = 2 * time.Second

	if _, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_payload_ctx",
		Transcode:    "never",
	}); err != nil {
		t.Fatalf("beam media: %v", err)
	}
	payload.mu.Lock()
	defer payload.mu.Unlock()
	if !payload.playFinished {
		t.Fatal("expected slow Play1 to finish")
	}
	if payload.payloadCtxErrAtPlay != nil {
		t.Fatalf("expected payload context to stay live through a slow Play, got %v", payload.payloadCtxErrAtPlay)
	}
}

func TestStopDLNAPayloadFallbackGetsFreshBudget(t *testing.T) {
	previous := dlnaStopTimeout
	dlnaStopTimeout = 40 * time.Millisecond
	t.Cleanup(func() { dlnaStopTimeout = previous })
	payload := &fakeDLNAPayload{blockStopUntilContextDone: true}

	warning, err := stopDLNAPayload(payload)
	if err != nil {
		t.Fatalf("expected fallback Stop to succeed after unsubscribe used its budget: %v", err)
	}
	if !strings.Contains(warning, "unsubscribe") {
		t.Fatalf("expected unsubscribe cleanup warning, got %q", warning)
	}
	payload.mu.Lock()
	defer payload.mu.Unlock()
	if payload.stopPlaybackCalls != 1 {
		t.Fatalf("expected one fallback Stop, got %d", payload.stopPlaybackCalls)
	}
	if payload.stopPlaybackCtxErr != nil {
		t.Fatalf("expected fallback Stop to run on a live context, got %v", payload.stopPlaybackCtxErr)
	}
}

func TestBeamMediaDLNAStartSeekFailureStopsRenderer(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3566", seekErr: errors.New("seek rejected")}
	manager, mediaPath := newDLNAPlayTestManager(t, payload, "dlna_seek_fail")
	start := 30

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_seek_fail",
		Transcode:    "never",
		StartSeconds: &start,
	})
	if err == nil {
		t.Fatal("expected start seek failure")
	}
	if payload.actionCount("Stop") != 1 {
		t.Fatalf("expected renderer Stop after failed start seek, got %d", payload.actionCount("Stop"))
	}
}

func TestPollDLNAStateAbortsWhenMonitorCanceled(t *testing.T) {
	payload := &fakeDLNAPayload{blockTransportUntilContextDone: true}
	sess := &session{Protocol: "dlna", dlnaPayload: payload}
	manager := &Manager{now: time.Now}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		manager.pollDLNAState(ctx, sess)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected monitor cancellation to abort an in-flight poll")
	}
	if sess.lastDLNAState != "" {
		t.Fatalf("expected no state recorded from an aborted poll, got %q", sess.lastDLNAState)
	}
}

func TestBeamMediaDLNARebindsPayloadContextForSessionLifecycle(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3571"}
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_ctx",
		Name:     "Context TV",
		Address:  "http://192.168.1.15:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, &fakeDLNAFactory{payloads: []*fakeDLNAPayload{payload}})
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.beamOperationTimeout = 40 * time.Millisecond

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_ctx",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected OK result")
	}

	time.Sleep(80 * time.Millisecond)

	payload.mu.Lock()
	defer payload.mu.Unlock()
	if payload.setContextCalls < 1 {
		t.Fatal("expected payload context to be bound for the session lifecycle")
	}
	if payload.ctx == nil {
		t.Fatal("expected payload context to be set")
	}
	if payload.ctx.Err() != nil {
		t.Fatalf("expected long-lived payload context, got err=%v", payload.ctx.Err())
	}
}

func TestBeamMediaRejectsLoopbackURLByDefault(t *testing.T) {
	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_loopback",
		Name:     "Loopback TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	manager := NewManager(discovery, &fakeCastFactory{client: &fakeCastClient{}}, nil)
	defer manager.Close(context.Background())

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       "http://127.0.0.1/video.mp4",
		TargetDevice: "dev_loopback",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected loopback URL policy error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "UNSUPPORTED_URL_PATTERN" {
		t.Fatalf("expected UNSUPPORTED_URL_PATTERN, got %s", toolErr.Code)
	}
	if len(toolErr.Limitations) == 0 || toolErr.Limitations[0].Code != "URL_LOOPBACK_BLOCKED" {
		t.Fatalf("expected loopback limitation details, got %+v", toolErr.Limitations)
	}
}

func TestBeamMediaChromecastURLTranscodeValidatesSubtitlesPath(t *testing.T) {
	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_url_subs_policy",
		Name:     "URL Subs TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	manager := NewManager(discovery, &fakeCastFactory{client: &fakeCastClient{}}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3572", nil
	}
	manager.lookPath = func(file string) (string, error) {
		if file == "ffmpeg" {
			return "/usr/bin/ffmpeg", nil
		}
		return "", errors.New("not found")
	}
	prepareCalled := false
	manager.prepareURLMedia = func(ctx context.Context, sourceURL string) (any, string, error) {
		prepareCalled = true
		return io.NopCloser(strings.NewReader("video-bytes")), "video/mp4", nil
	}

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:        "https://example.com/video.mp4",
		TargetDevice:  "dev_url_subs_policy",
		Transcode:     "always",
		SubtitlesPath: "relative-subtitles.srt",
	})
	if err == nil {
		t.Fatal("expected subtitles_path validation error")
	}
	if prepareCalled {
		t.Fatal("expected subtitles_path validation before URL media preparation")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "FILE_NOT_READABLE" {
		t.Fatalf("expected FILE_NOT_READABLE, got %s", toolErr.Code)
	}
}

func TestBeamMediaStrictPathPolicyBlocked(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_path_policy",
		Name:     "Policy TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	manager := NewManager(discovery, &fakeCastFactory{client: &fakeCastClient{}}, nil)
	defer manager.Close(context.Background())
	manager.strictPathPolicy = true
	manager.allowedPathPrefixes = []string{filepath.Join(tmpDir, "allowed")}

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_path_policy",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected strict path policy error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "FILE_NOT_READABLE" {
		t.Fatalf("expected FILE_NOT_READABLE, got %s", toolErr.Code)
	}
	if len(toolErr.Limitations) == 0 || toolErr.Limitations[0].Code != "PATH_POLICY_BLOCKED" {
		t.Fatalf("expected path policy limitation details, got %+v", toolErr.Limitations)
	}
}

func TestBeamMediaBindPolicyRejectsWildcard(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_bind_policy",
		Name:     "Bind Policy TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	manager := NewManager(discovery, &fakeCastFactory{client: &fakeCastClient{}}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "0.0.0.0:3570", nil
	}

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_bind_policy",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected bind policy error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "PROTOCOL_ERROR" {
		t.Fatalf("expected PROTOCOL_ERROR, got %s", toolErr.Code)
	}
	if len(toolErr.Limitations) == 0 || toolErr.Limitations[0].Code != "BIND_WILDCARD_BLOCKED" {
		t.Fatalf("expected bind limitation details, got %+v", toolErr.Limitations)
	}
}

func TestBeamMediaUnsupportedProtocolHasActionableLimitation(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "sample.mp4")
	if err := os.WriteFile(mediaPath, []byte("not-real-media"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_unsupported_protocol",
		Name:     "Unknown Protocol TV",
		Address:  "http://127.0.0.1:8009",
		Protocol: "miracast",
	}}}
	manager := NewManager(discovery, &fakeCastFactory{client: &fakeCastClient{}}, nil)
	defer manager.Close(context.Background())

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dev_unsupported_protocol",
		Transcode:    "never",
	})
	if err == nil {
		t.Fatal("expected unsupported protocol error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "UNSUPPORTED_SOURCE_FOR_PROTOCOL" {
		t.Fatalf("expected UNSUPPORTED_SOURCE_FOR_PROTOCOL, got %s", toolErr.Code)
	}
	if len(toolErr.Limitations) == 0 || toolErr.Limitations[0].Code != "PROTOCOL_UNSUPPORTED" {
		t.Fatalf("expected protocol limitation details, got %+v", toolErr.Limitations)
	}
}

func TestBeamMediaDLNAFileAndStopWithHybridMonitor(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPath := filepath.Join(tmpDir, "movie.mp4")
	if err := os.WriteFile(mediaPath, []byte("sample"), 0o600); err != nil {
		t.Fatalf("write media file: %v", err)
	}

	dlnaPayload := &fakeDLNAPayload{
		listenAddr:         "127.0.0.1:3510",
		transportResponses: [][]string{{"PLAYING", "OK", "1"}},
		positionResponse:   []string{"00:10:00", "00:00:03"},
	}
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_1",
		Name:     "Living Room TV",
		Address:  "http://192.168.1.10:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, &fakeDLNAFactory{payloads: []*fakeDLNAPayload{dlnaPayload}})
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	manager.dlnaPollEvery = 15 * time.Millisecond

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPath,
		TargetDevice: "dlna_1",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected OK result")
	}
	if result.SessionID == "" {
		t.Fatal("expected session ID")
	}
	if dlnaPayload.actionCount("Play1") != 1 {
		t.Fatalf("expected Play1 exactly once, got %d", dlnaPayload.actionCount("Play1"))
	}
	if len(serverFactory.servers) != 1 || !serverFactory.servers[0].startServerCalled {
		t.Fatal("expected DLNA StartServer to be used")
	}

	sess := waitForSession(t, manager, result.SessionID)
	if serverFactory.servers[0].lastScreen == nil {
		t.Fatal("expected callback screen to be wired")
	}
	serverFactory.servers[0].lastScreen.EmitMsg("Stopped")

	waitForCondition(t, 300*time.Millisecond, func() bool {
		sess.stateMu.Lock()
		defer sess.stateMu.Unlock()
		return sess.callbackSeen && sess.pollingSeen && sess.lastDLNAState != ""
	})

	stopResult, err := manager.StopBeaming(context.Background(), domain.StopRequest{SessionID: result.SessionID})
	if err != nil {
		t.Fatalf("stop beaming: %v", err)
	}
	if !stopResult.OK {
		t.Fatal("expected stop OK=true")
	}
	if dlnaPayload.actionCount("Stop") != 1 {
		t.Fatalf("expected Stop exactly once, got %d", dlnaPayload.actionCount("Stop"))
	}
	if !serverFactory.servers[0].stopCalled {
		t.Fatal("expected DLNA server stop")
	}
}

func TestShutdownSessionStopsDLNABeforeCancelingMonitorContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	payload := &fakeDLNAPayload{
		listenAddr:            "127.0.0.1:3512",
		failStopIfContextDone: true,
	}
	payload.SetContext(ctx)

	sess := &session{
		ID:            "sess_dlna_stop_order",
		DeviceID:      "dlna_stop_order",
		DeviceName:    "Living Room TV",
		Protocol:      "dlna",
		dlnaPayload:   payload,
		monitorCancel: cancel,
	}

	if err := shutdownSession(sess); err != nil {
		t.Fatalf("shutdown session: %v", err)
	}
	if payload.actionCount("Stop") != 1 {
		t.Fatalf("expected Stop exactly once, got %d", payload.actionCount("Stop"))
	}

	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected monitor context to be canceled after Stop")
	}
}

func TestBeamMediaDLNAURLUsesLocalProxy(t *testing.T) {
	payload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3520"}
	factory := &fakeDLNAFactory{payloads: []*fakeDLNAPayload{payload}}

	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_1",
		Name:     "Bedroom TV",
		Address:  "http://192.168.1.11:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, factory)
	defer manager.Close(context.Background())
	serverFactory := &fakeServerFactory{}
	manager.serverFactory = serverFactory
	preparedStream := io.NopCloser(strings.NewReader("video-bytes"))
	manager.prepareURLMedia = func(ctx context.Context, sourceURL string) (any, string, error) {
		return preparedStream, "video/mp4", nil
	}

	result, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       "https://example.com/video.mp4",
		TargetDevice: "dlna_1",
		Transcode:    "auto",
	})
	if err != nil {
		t.Fatalf("beam media: %v", err)
	}
	if !result.OK {
		t.Fatal("expected OK result")
	}
	if factory.calls != 1 {
		t.Fatalf("expected one proxied payload attempt, got %d", factory.calls)
	}
	if payload.actionCount("Play1") != 1 {
		t.Fatalf("expected proxied Play1 once, got %d", payload.actionCount("Play1"))
	}
	if len(serverFactory.servers) != 1 || !serverFactory.servers[0].startServerCalled {
		t.Fatal("expected DLNA local proxy server to start")
	}
	if _, ok := serverFactory.servers[0].lastMedia.(http.Handler); !ok {
		t.Fatalf("expected reusable URL proxy handler, got %T", serverFactory.servers[0].lastMedia)
	}
	if result.MediaURL != "http://127.0.0.1:3520/media-token.mp4" {
		t.Fatalf("expected local proxy media URL, got %s", result.MediaURL)
	}
	if containsWarning(result.Warnings, "falling back") {
		t.Fatalf("expected no direct fallback warning, got %v", result.Warnings)
	}
}

func TestBeamMediaDLNARejectsHLSURL(t *testing.T) {
	manager := NewManager(&fakeDiscovery{devices: []domain.Device{{
		ID:       "dlna_1",
		Name:     "Bedroom TV",
		Address:  "http://192.168.1.11:1400/device.xml",
		Protocol: "dlna",
	}}}, nil, &fakeDLNAFactory{payloads: []*fakeDLNAPayload{{listenAddr: "127.0.0.1:3530"}}})
	defer manager.Close(context.Background())

	_, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       "https://example.com/live/stream.m3u8",
		TargetDevice: "dlna_1",
		Transcode:    "auto",
	})
	if err == nil {
		t.Fatal("expected error")
	}

	toolErr, ok := err.(*domain.ToolError)
	if !ok {
		t.Fatalf("expected ToolError, got %T", err)
	}
	if toolErr.Code != "UNSUPPORTED_SOURCE_FOR_PROTOCOL" {
		t.Fatalf("expected UNSUPPORTED_SOURCE_FOR_PROTOCOL, got %s", toolErr.Code)
	}
	if len(toolErr.Limitations) == 0 {
		t.Fatal("expected limitations details")
	}
	if len(toolErr.SuggestedFixes) == 0 {
		t.Fatal("expected suggested fixes")
	}
}

func TestBeamMediaReplacesActiveSessionPerDevice(t *testing.T) {
	tmpDir := t.TempDir()
	mediaPathOne := filepath.Join(tmpDir, "one.mp4")
	mediaPathTwo := filepath.Join(tmpDir, "two.mp4")
	if err := os.WriteFile(mediaPathOne, []byte("one"), 0o600); err != nil {
		t.Fatalf("write media one: %v", err)
	}
	if err := os.WriteFile(mediaPathTwo, []byte("two"), 0o600); err != nil {
		t.Fatalf("write media two: %v", err)
	}

	discovery := &fakeDiscovery{devices: []domain.Device{{
		ID:       "dev_1",
		Name:     "Living Room",
		Address:  "http://127.0.0.1:8009",
		Protocol: "chromecast",
	}}}
	clientOne := &fakeCastClient{}
	clientTwo := &fakeCastClient{}
	manager := NewManager(discovery, &fakeCastFactory{clients: []*fakeCastClient{clientOne, clientTwo}}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.listenAddressForDevice = func(deviceAddress string) (string, error) {
		return "127.0.0.1:3550", nil
	}

	first, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPathOne,
		TargetDevice: "dev_1",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("first beam media: %v", err)
	}
	second, err := manager.BeamMedia(context.Background(), domain.BeamRequest{
		Source:       mediaPathTwo,
		TargetDevice: "dev_1",
		Transcode:    "never",
	})
	if err != nil {
		t.Fatalf("second beam media: %v", err)
	}
	if first.SessionID == second.SessionID {
		t.Fatal("expected second beam to allocate a new session ID")
	}

	// Stop ends the receiver app, which plays the new media by now.
	if clientOne.stopCalls != 0 {
		t.Fatalf("replaced Chromecast client sent %d stops", clientOne.stopCalls)
	}
	if clientOne.closeCalls == 0 {
		t.Fatal("expected first client to be closed")
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()
	if len(manager.sessionsByID) != 1 {
		t.Fatalf("expected exactly one active session, got %d", len(manager.sessionsByID))
	}
	if manager.sessionByDeviceID["dev_1"] != second.SessionID {
		t.Fatalf("expected active session to be %s, got %s", second.SessionID, manager.sessionByDeviceID["dev_1"])
	}
	if _, ok := manager.sessionsByID[first.SessionID]; ok {
		t.Fatal("expected first session to be removed")
	}
}

// A Stop addresses the whole renderer: sent after the new Play, it would end
// the new playback.
func TestBeamMediaDLNAReplacementKeepsPlaying(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, []byte("media"), 0o600); err != nil {
		t.Fatalf("write media: %v", err)
	}
	req := domain.BeamRequest{Source: media, TargetDevice: "dev_1", Transcode: "never"}
	beam := func(ctx context.Context, m *Manager) error {
		_, err := m.BeamMedia(ctx, req)
		return err
	}
	tt := []struct {
		name     string
		oldPlay  time.Duration // how long the renderer takes to answer
		oldStop  time.Duration
		start    func(ctx context.Context, m *Manager) error
		waitFor  string // the old action during which the new cast is requested
		cancel   bool   // the old request is cancelled first
		wantCall []string
	}{
		{name: "after the old cast started", start: beam, wantCall: []string{"old Play1", "old Stop", "new Play1"}},
		{name: "while the old cast starts", start: beam, oldPlay: 50 * time.Millisecond, waitFor: "Play1", wantCall: []string{"old Play1", "old Stop", "new Play1"}},
		{name: "right after cancelling the old one", start: beam, oldPlay: time.Minute, oldStop: 30 * time.Millisecond, waitFor: "Play1", cancel: true, wantCall: []string{"old Play1", "old Stop", "new Play1"}},
		{name: "while the old cast stops", oldStop: 50 * time.Millisecond, waitFor: "Stop", wantCall: []string{"old Play1", "old Stop", "new Play1"},
			start: func(ctx context.Context, m *Manager) error {
				if err := beam(ctx, m); err != nil {
					return err
				}
				_, err := m.StopBeaming(ctx, domain.StopRequest{TargetDevice: "dev_1"})
				return err
			}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			reached := make(chan struct{})
			var once sync.Once
			record := func(name string) func(string) {
				return func(action string) {
					if name == "old" && action == tc.waitFor {
						once.Do(func() { close(reached) })
					}
					if name == "old" && action == "Stop" {
						// The renderer acts on a Stop late.
						time.Sleep(tc.oldStop)
					}
					mu.Lock()
					defer mu.Unlock()
					calls = append(calls, name+" "+action)
				}
			}
			manager := NewManager(
				&fakeDiscovery{devices: []domain.Device{{ID: "dev_1", Name: "TV", Address: "http://127.0.0.1:1400/device.xml", Protocol: "dlna"}}},
				nil,
				&fakeDLNAFactory{payloads: []*fakeDLNAPayload{
					{listenAddr: "127.0.0.1:3510", onAction: record("old"), playDelay: tc.oldPlay},
					{listenAddr: "127.0.0.1:3511", onAction: record("new")},
				}},
			)
			manager.serverFactory = &fakeServerFactory{}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			old := make(chan error, 1)
			go func() { old <- tc.start(ctx, manager) }()
			if tc.waitFor == "" {
				if err := <-old; err != nil {
					t.Fatalf("old cast: %v", err)
				}
			} else {
				<-reached
			}
			if tc.cancel {
				cancel()
			}
			if err := beam(context.Background(), manager); err != nil {
				t.Fatalf("new cast: %v", err)
			}
			if tc.waitFor != "" {
				<-old
			}
			mu.Lock()
			got := slices.Clone(calls)
			mu.Unlock()
			if !slices.Equal(got, tc.wantCall) {
				t.Fatalf("calls = %q, want %q", got, tc.wantCall)
			}
			_ = manager.Close(context.Background())
		})
	}
}

type serverFactoryFunc func(addr string) streamServer

func (f serverFactoryFunc) New(addr string) streamServer { return f(addr) }

func TestBeamMediaDLNACancelledReplacementKeepsOldCast(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, []byte("media"), 0o600); err != nil {
		t.Fatalf("write media: %v", err)
	}
	oldPayload, newPayload := &fakeDLNAPayload{listenAddr: "127.0.0.1:3510"}, &fakeDLNAPayload{listenAddr: "127.0.0.1:3511"}
	manager := NewManager(
		&fakeDiscovery{devices: []domain.Device{{ID: "dev_1", Name: "TV", Address: "http://127.0.0.1:1400/device.xml", Protocol: "dlna"}}},
		nil, &fakeDLNAFactory{payloads: []*fakeDLNAPayload{oldPayload, newPayload}})
	defer manager.Close(context.Background())
	servers := &fakeServerFactory{}
	manager.serverFactory = servers
	req := domain.BeamRequest{Source: media, TargetDevice: "dev_1", Transcode: "never"}
	if _, err := manager.BeamMedia(context.Background(), req); err != nil {
		t.Fatalf("first beam: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancelled once everything is ready, before the renderer hears of it.
	manager.serverFactory = serverFactoryFunc(func(addr string) streamServer {
		cancel()
		return servers.New(addr)
	})
	if _, err := manager.BeamMedia(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled beam: %v", err)
	}
	oldPayload.mu.Lock()
	defer oldPayload.mu.Unlock()
	newPayload.mu.Lock()
	defer newPayload.mu.Unlock()
	if slices.Contains(oldPayload.actions, "Stop") || len(newPayload.actions) != 0 {
		t.Fatalf("old cast got %q, renderer got %q for the cancelled one", oldPayload.actions, newPayload.actions)
	}
}

func TestCleanupSweepLeavesBusyDeviceAlone(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())
	manager.maxSessionAge = time.Nanosecond
	client := &fakeCastClient{statuses: []castprotocol.CastStatus{{PlayerState: "PLAYING"}}}
	sess := &session{ID: "sess_1", DeviceID: "dev_1", Protocol: "chromecast", castClient: client}
	manager.initializeSessionLifecycle(sess, "playing", "")
	manager.storeSession(sess)

	// A new cast is starting on the device: a Stop now would end it.
	unlock, err := manager.lockDevice(context.Background(), "dev_1")
	if err != nil {
		t.Fatalf("lockDevice: %v", err)
	}
	manager.cleanupSweep()
	if client.stopCalls != 0 {
		t.Fatal("sweep stopped a device that is starting playback")
	}
	unlock()
	manager.cleanupSweep()
	if client.stopCalls != 1 {
		t.Fatalf("expired session stopped %d times after the device was free", client.stopCalls)
	}
}

// While new media loads, the receiver still reports the old one playing.
func TestBeamMediaChromecastReplacementIgnoresOldMediaStatus(t *testing.T) {
	media := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(media, []byte("media"), 0o600); err != nil {
		t.Fatalf("write media: %v", err)
	}
	oldMedia := castprotocol.CastStatus{PlayerState: "PLAYING", MediaSessionID: 7}
	manager := NewManager(
		&fakeDiscovery{devices: []domain.Device{{ID: "dev_1", Name: "TV", Address: "http://127.0.0.1:8009", Protocol: "chromecast"}}},
		&fakeCastFactory{clients: []*fakeCastClient{
			{statuses: []castprotocol.CastStatus{oldMedia}},
			{statuses: []castprotocol.CastStatus{oldMedia}, loadDelay: 100 * time.Millisecond, loadErr: errors.New("load refused")},
		}}, nil)
	defer manager.Close(context.Background())
	manager.serverFactory = &fakeServerFactory{}
	manager.chromecastStatusPollEvery = 5 * time.Millisecond
	manager.listenAddressForDevice = func(string) (string, error) { return "127.0.0.1:3550", nil }
	req := domain.BeamRequest{Source: media, TargetDevice: "dev_1", Transcode: "never"}
	first, err := manager.BeamMedia(context.Background(), req)
	if err != nil {
		t.Fatalf("first beam: %v", err)
	}
	if _, err := manager.BeamMedia(context.Background(), req); err == nil {
		t.Fatal("refused load reported as playing")
	}
	// The refused media never replaced the old one.
	if _, err := manager.GetBeamingStatus(context.Background(), domain.StatusRequest{SessionID: first.SessionID}); err != nil {
		t.Fatalf("old session lost: %v", err)
	}
}

func TestCleanupSweepIdleSession(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())
	manager.idleCleanupAfter = 40 * time.Millisecond
	manager.pausedCleanupAfter = time.Hour
	manager.maxSessionAge = time.Hour

	client := &fakeCastClient{statuses: []castprotocol.CastStatus{{PlayerState: "IDLE"}}}
	server := &fakeServer{}
	sess := &session{
		ID:         "sess_idle",
		DeviceID:   "dev_idle",
		DeviceName: "Idle TV",
		Protocol:   "chromecast",
		castClient: client,
		httpServer: server,
	}
	manager.initializeSessionLifecycle(sess, "idle", "")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	waitForCondition(t, 400*time.Millisecond, func() bool {
		manager.cleanupSweep()
		manager.mu.Lock()
		defer manager.mu.Unlock()
		_, ok := manager.sessionsByID[sess.ID]
		return !ok
	})

	if client.stopCalls != 1 {
		t.Fatalf("expected idle session stop once, got %d", client.stopCalls)
	}
	if !server.stopCalled {
		t.Fatal("expected idle session server stop")
	}
}

func TestCleanupSweepPausedSession(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())
	manager.idleCleanupAfter = time.Hour
	manager.pausedCleanupAfter = 40 * time.Millisecond
	manager.maxSessionAge = time.Hour

	client := &fakeCastClient{statuses: []castprotocol.CastStatus{{PlayerState: "PAUSED"}}}
	sess := &session{
		ID:         "sess_paused",
		DeviceID:   "dev_paused",
		DeviceName: "Paused TV",
		Protocol:   "chromecast",
		castClient: client,
		httpServer: &fakeServer{},
	}
	manager.initializeSessionLifecycle(sess, "paused", "")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	waitForCondition(t, 400*time.Millisecond, func() bool {
		manager.cleanupSweep()
		manager.mu.Lock()
		defer manager.mu.Unlock()
		_, ok := manager.sessionsByID[sess.ID]
		return !ok
	})

	if client.stopCalls != 1 {
		t.Fatalf("expected paused session stop once, got %d", client.stopCalls)
	}
}

func TestCleanupSweepMaxSessionAge(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())
	manager.idleCleanupAfter = time.Hour
	manager.pausedCleanupAfter = time.Hour
	manager.maxSessionAge = 20 * time.Millisecond

	client := &fakeCastClient{statuses: []castprotocol.CastStatus{{PlayerState: "BUFFERING"}}}
	sess := &session{
		ID:         "sess_old",
		DeviceID:   "dev_old",
		DeviceName: "Old TV",
		Protocol:   "chromecast",
		castClient: client,
		httpServer: &fakeServer{},
	}
	manager.initializeSessionLifecycle(sess, "buffering", "")
	sess.stateMu.Lock()
	sess.createdAt = time.Now().Add(-50 * time.Millisecond)
	sess.stateMu.Unlock()
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	manager.cleanupSweep()

	manager.mu.Lock()
	_, ok := manager.sessionsByID[sess.ID]
	manager.mu.Unlock()
	if ok {
		t.Fatal("expected max-age session to be cleaned up")
	}
	if client.stopCalls != 1 {
		t.Fatalf("expected max-age session stop once, got %d", client.stopCalls)
	}
}

func TestCleanupSweepKeepsPlayingSessionWithProgress(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())
	manager.idleCleanupAfter = 40 * time.Millisecond
	manager.pausedCleanupAfter = time.Hour
	manager.maxSessionAge = time.Hour

	statuses := make([]castprotocol.CastStatus, 0, 64)
	for i := 0; i < 64; i++ {
		statuses = append(statuses, castprotocol.CastStatus{PlayerState: "PLAYING", CurrentTime: float32(i)})
	}
	client := &fakeCastClient{statuses: statuses}
	sess := &session{
		ID:         "sess_playing",
		DeviceID:   "dev_playing",
		DeviceName: "Movie TV",
		Protocol:   "chromecast",
		castClient: client,
		httpServer: &fakeServer{},
	}
	manager.initializeSessionLifecycle(sess, "playing", "0")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	deadline := time.Now().Add(180 * time.Millisecond)
	for time.Now().Before(deadline) {
		manager.cleanupSweep()
		manager.mu.Lock()
		_, ok := manager.sessionsByID[sess.ID]
		manager.mu.Unlock()
		if !ok {
			t.Fatal("expected playing session with progress to stay active")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPlayBeamingRefreshesProgressTimeForCleanup(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())
	manager.idleCleanupAfter = time.Minute
	manager.pausedCleanupAfter = time.Hour
	manager.maxSessionAge = time.Hour

	base := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	now := base
	manager.now = func() time.Time {
		return now
	}

	client := &fakeCastClient{}
	sess := &session{
		ID:         "sess_resume_cleanup",
		DeviceID:   "dev_resume_cleanup",
		DeviceName: "Resume TV",
		Protocol:   "chromecast",
		castClient: client,
		httpServer: &fakeServer{},
	}
	manager.initializeSessionLifecycle(sess, "paused", "10")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	now = base.Add(30 * time.Minute)
	if _, err := manager.PlayBeaming(context.Background(), domain.PlaybackControlRequest{SessionID: sess.ID}); err != nil {
		t.Fatalf("play beaming: %v", err)
	}

	sess.stateMu.Lock()
	lastProgressAt := sess.lastProgressAt
	lastPosition := sess.lastPosition
	sess.stateMu.Unlock()
	if !lastProgressAt.Equal(now) {
		t.Fatalf("expected last progress time to refresh to %s, got %s", now, lastProgressAt)
	}
	if lastPosition != "10" {
		t.Fatalf("expected last position to remain unchanged, got %q", lastPosition)
	}
	if manager.shouldCleanupSession(sess, now) {
		t.Fatal("expected resumed session not to be immediately idle-cleaned")
	}
}

func TestManagerCloseTeardownStopsSessions(t *testing.T) {
	manager := NewManager(nil, nil, nil)

	client := &fakeCastClient{}
	server := &fakeServer{}
	closer := &fakeCloser{}
	sess := &session{
		ID:           "sess_close",
		DeviceID:     "dev_close",
		DeviceName:   "Close TV",
		Protocol:     "chromecast",
		castClient:   client,
		httpServer:   server,
		sourceCloser: closer,
	}
	manager.initializeSessionLifecycle(sess, "playing", "5")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	if err := manager.Close(context.Background()); err != nil {
		t.Fatalf("close manager: %v", err)
	}

	if client.stopCalls != 1 {
		t.Fatalf("expected close to stop playback once, got %d", client.stopCalls)
	}
	if client.closeCalls == 0 {
		t.Fatal("expected close to close cast client")
	}
	if !server.stopCalled {
		t.Fatal("expected close to stop server")
	}
	if !closer.closed {
		t.Fatal("expected close to close source stream")
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()
	if len(manager.sessionsByID) != 0 {
		t.Fatalf("expected no sessions after close, got %d", len(manager.sessionsByID))
	}
}

func waitForSession(t *testing.T, manager *Manager, sessionID string) *session {
	t.Helper()
	var out *session
	waitForCondition(t, 300*time.Millisecond, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		out = manager.sessionsByID[sessionID]
		return out != nil
	})
	return out
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func containsWarning(warnings []string, needle string) bool {
	for _, w := range warnings {
		if strings.Contains(strings.ToLower(w), strings.ToLower(needle)) {
			return true
		}
	}
	return false
}

var (
	_ adapters.CastClient  = (*fakeCastClient)(nil)
	_ adapters.CastFactory = (*fakeCastFactory)(nil)
	_ adapters.DLNAFactory = (*fakeDLNAFactory)(nil)
	_ adapters.DLNAPayload = (*fakeDLNAPayload)(nil)
)

// A device reporting a duration too large to convert yields a negative ceiling.
// The clamp order must still leave a position the device can accept: on a
// 32-bit build the threshold is only about 68 years of seconds, which a
// renderer reporting microseconds would cross on an ordinary film.
func TestSeekBeamingDeltaSurvivesUnconvertibleDuration(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	castClient := &fakeCastClient{
		statuses: []castprotocol.CastStatus{
			{PlayerState: "PLAYING", CurrentTime: 5, Duration: 1e19},
		},
	}
	sess := &session{
		ID:         "sess_seek_bad_duration",
		DeviceID:   "dev_cast",
		DeviceName: "Living Room",
		Protocol:   "chromecast",
		castClient: castClient,
	}
	manager.initializeSessionLifecycle(sess, "playing", "5")
	if _, stored := manager.storeSession(sess); !stored {
		t.Fatal("expected session to be stored")
	}

	skip := 20
	result, err := manager.SeekBeaming(context.Background(), domain.SeekRequest{
		SessionID:    "sess_seek_bad_duration",
		DeltaSeconds: &skip,
	})
	if err != nil {
		t.Fatalf("seek beaming: %v", err)
	}
	if result.ResolvedPositionSeconds < 0 {
		t.Fatalf("must never resolve to a negative position, got %d", result.ResolvedPositionSeconds)
	}
}

func TestPrepareDLNALocalSubtitlesTranscodedSeekKeepsLiteralText(t *testing.T) {
	tmpDir := t.TempDir()
	subtitlePath := filepath.Join(tmpDir, "movie.srt")
	srt := "1\n00:00:40,000 --> 00:00:45,000\nTom & Jerry, a < b --> c\n"
	if err := os.WriteFile(subtitlePath, []byte(srt), 0o600); err != nil {
		t.Fatalf("write subtitles: %v", err)
	}
	manager := NewManager(nil, nil, nil)
	defer manager.Close(context.Background())

	selected, err := manager.prepareDLNALocalSubtitles(context.Background(), "", subtitlePath, "", true, "receiver", nil, 30)
	if err != nil {
		t.Fatalf("prepare subtitles: %v", err)
	}
	got := string(selected.sidecar)
	if !strings.Contains(got, "Tom & Jerry, a < b --> c") || strings.Contains(got, "&amp;") || strings.Contains(got, "&lt;") || strings.Contains(got, "&gt;") {
		t.Fatalf("expected literal cue text in SRT, got %q", got)
	}
	if !strings.Contains(got, "00:00:10,000 --> 00:00:15,000") {
		t.Fatalf("expected cue shifted by the seek offset, got %q", got)
	}
}
