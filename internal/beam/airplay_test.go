package beam

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaycreds"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/utils"
	"go2tv.app/mcp-beam/internal/adapters"
	"go2tv.app/mcp-beam/internal/domain"
)

type fakeAirPlayClient struct {
	mu         sync.Mutex
	cfg        airplaycast.Config
	connectErr error
	connects   int
	// holdForAccept: the receiver's user never answers its accept prompt.
	holdForAccept bool
	loadErrs      []error
	loads         []airplaycast.LoadRequest
	seeks         []int
	plays         int
	pauses        int
	stops         int
	closes        int
	status        airplaycast.Status
	statusErr     error
	disconnects   bool
}

func (c *fakeAirPlayClient) Connect(ctx context.Context) error {
	c.mu.Lock()
	c.connects++
	c.mu.Unlock()
	if c.holdForAccept {
		c.cfg.OnAcceptPrompt()
		<-ctx.Done()
		return ctx.Err()
	}
	return c.connectErr
}

func (c *fakeAirPlayClient) Load(_ context.Context, req airplaycast.LoadRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loads = append(c.loads, req)
	if len(c.loadErrs) > 0 {
		err := c.loadErrs[0]
		c.loadErrs = c.loadErrs[1:]
		return err
	}
	return nil
}

func (c *fakeAirPlayClient) Play(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plays++
	return nil
}

func (c *fakeAirPlayClient) Pause(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pauses++
	return nil
}

func (c *fakeAirPlayClient) Seek(_ context.Context, sec int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seeks = append(c.seeks, sec)
	return nil
}

func (c *fakeAirPlayClient) Stop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stops++
	return nil
}

func (c *fakeAirPlayClient) GetStatus(context.Context) (airplaycast.Status, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status, c.statusErr
}

func (c *fakeAirPlayClient) ItemID() uint64 { return uint64(len(c.loads)) }

func (c *fakeAirPlayClient) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.disconnects
}

func (c *fakeAirPlayClient) ForceClose() error { return nil }

func (c *fakeAirPlayClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closes++
	return nil
}

type fakeAirPlay struct {
	mu       sync.Mutex
	client   *fakeAirPlayClient
	info     airplay.ReceiverInfo
	known    bool
	prepare  func(req airplaymedia.Request) (*airplaymedia.Prepared, error)
	requests []airplaymedia.Request
	pair     func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error)
	store    airplaycreds.Store
}

func (f *fakeAirPlay) Receiver(string) (airplay.ReceiverInfo, bool) { return f.info, f.known }

func (f *fakeAirPlay) NewClient(cfg airplaycast.Config) adapters.AirPlayClient {
	f.client.cfg = cfg
	return f.client
}

func (f *fakeAirPlay) Pair(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
	return f.pair(ctx, cfg)
}

func (f *fakeAirPlay) Prepare(_ context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	return f.prepare(req)
}

func (f *fakeAirPlay) Store() airplaycreds.Store { return f.store }

func (f *fakeAirPlay) lastRequest() airplaymedia.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

type fakeHLSJob struct{ dir string }

func (j fakeHLSJob) Dir() string               { return j.dir }
func (fakeHLSJob) Playlist() string            { return "index.m3u8" }
func (fakeHLSJob) HDR() bool                   { return false }
func (fakeHLSJob) Ready(context.Context) error { return nil }
func (fakeHLSJob) Done() <-chan struct{}       { return make(chan struct{}) }
func (fakeHLSJob) Err() error                  { return nil }
func (fakeHLSJob) Complete() bool              { return false }
func (fakeHLSJob) Subtitles() bool             { return false }
func (fakeHLSJob) Origin() float64             { return 0 }
func (fakeHLSJob) Close() error                { return nil }

var airplayTestDevice = domain.Device{
	ID:       "dev_airplay",
	Name:     "Living Room Apple TV",
	Address:  "http://127.0.0.1:7000",
	Protocol: protocolAirPlay,
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func newAirPlayTestManager(t *testing.T, ap *fakeAirPlay, devices ...domain.Device) *Manager {
	t.Helper()
	if len(devices) == 0 {
		devices = []domain.Device{airplayTestDevice}
	}
	m := NewManager(&fakeDiscovery{devices: devices}, nil, nil, WithAirPlay(ap))
	m.listenAddressForDevice = func(string) (string, error) { return freeLoopbackAddr(t), nil }
	m.lookPath = func(string) (string, error) { return "", errors.New("no ffmpeg in tests") }
	t.Cleanup(func() { _ = m.Close(context.Background()) })
	return m
}

func writeTestMedia(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBeamMediaAirPlayDirectFileLifecycle(t *testing.T) {
	media := writeTestMedia(t, "movie.mp4")
	client := &fakeAirPlayClient{status: airplaycast.Status{PlayerState: airplaycast.StatePlaying, Current: 42, Duration: 600, SeekableEnd: 600}}
	ap := &fakeAirPlay{
		client: client,
		known:  true,
		info:   airplay.ReceiverInfo{PairingID: "psi-1", DeviceID: "AA:BB", Model: "AppleTV14,1"},
		prepare: func(req airplaymedia.Request) (*airplaymedia.Prepared, error) {
			return &airplaymedia.Prepared{
				Form: airplaymedia.FormDirectFile, Path: req.Media, MediaType: "video/mp4",
				PlayType: airplay.MediaTypeFile, Duration: 600, Seekable: true, SubtitleTrack: -1,
				Start: time.Duration(req.SeekSeconds) * time.Second, Reason: "Compatible: playing directly",
			}, nil
		},
	}
	m := newAirPlayTestManager(t, ap)
	start := 30
	result, err := m.BeamMedia(context.Background(), domain.BeamRequest{Source: media, TargetDevice: airplayTestDevice.Name, StartSeconds: &start})
	if err != nil {
		t.Fatalf("BeamMedia: %v", err)
	}
	if result.Transcoding || result.DeviceID != airplayTestDevice.ID {
		t.Fatalf("unexpected result %+v", result)
	}

	req := ap.lastRequest()
	if req.Media != media || req.Speaker || req.EmbeddedSubtitle != -1 || req.SeekSeconds != 30 || req.ForceTranscode {
		t.Fatalf("unexpected prepare request %+v", req)
	}
	if client.cfg.PairingID != "psi-1" || client.cfg.DeviceID != "AA:BB" || client.cfg.Addr != airplayTestDevice.Address {
		t.Fatalf("client config missed receiver info: %+v", client.cfg)
	}
	if len(client.loads) != 1 || client.loads[0].URL != result.MediaURL || client.loads[0].Start != 30*time.Second {
		t.Fatalf("unexpected loads %+v (media url %s)", client.loads, result.MediaURL)
	}

	status, err := m.GetBeamingStatus(context.Background(), domain.StatusRequest{SessionID: result.SessionID})
	if err != nil {
		t.Fatalf("GetBeamingStatus: %v", err)
	}
	if status.Protocol != "airplay" || status.State != "playing" || *status.PositionSeconds != 42 || *status.DurationSeconds != 600 {
		t.Fatalf("unexpected status %+v", status)
	}

	if _, err := m.PauseBeaming(context.Background(), domain.PlaybackControlRequest{SessionID: result.SessionID}); err != nil {
		t.Fatalf("PauseBeaming: %v", err)
	}
	if _, err := m.PlayBeaming(context.Background(), domain.PlaybackControlRequest{SessionID: result.SessionID}); err != nil {
		t.Fatalf("PlayBeaming: %v", err)
	}
	if client.pauses != 1 || client.plays != 1 {
		t.Fatalf("pauses=%d plays=%d", client.pauses, client.plays)
	}

	delta := 60
	seek, err := m.SeekBeaming(context.Background(), domain.SeekRequest{SessionID: result.SessionID, DeltaSeconds: &delta})
	if err != nil {
		t.Fatalf("SeekBeaming: %v", err)
	}
	if seek.ResolvedPositionSeconds != 102 || len(client.seeks) != 1 || client.seeks[0] != 102 {
		t.Fatalf("seek resolved=%d client seeks=%v", seek.ResolvedPositionSeconds, client.seeks)
	}

	if _, err := m.StopBeaming(context.Background(), domain.StopRequest{SessionID: result.SessionID}); err != nil {
		t.Fatalf("StopBeaming: %v", err)
	}
	if client.stops != 1 || client.closes != 1 {
		t.Fatalf("stops=%d closes=%d", client.stops, client.closes)
	}
}

func TestBeamMediaAirPlayPairingRequired(t *testing.T) {
	media := writeTestMedia(t, "movie.mp4")
	client := &fakeAirPlayClient{connectErr: airplaycast.ErrPairingRequired}
	ap := &fakeAirPlay{client: client, prepare: func(airplaymedia.Request) (*airplaymedia.Prepared, error) {
		t.Fatal("Prepare must not run before the receiver accepts the session")
		return nil, nil
	}}
	m := newAirPlayTestManager(t, ap)
	_, err := m.BeamMedia(context.Background(), domain.BeamRequest{Source: media, TargetDevice: airplayTestDevice.ID})
	var toolErr *domain.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "AIRPLAY_PAIRING_REQUIRED" {
		t.Fatalf("expected AIRPLAY_PAIRING_REQUIRED, got %v", err)
	}
	if client.closes != 1 {
		t.Fatalf("client not closed after failed connect")
	}
}

func TestBeamMediaAirPlayTranscodeNeverRejectsTranscode(t *testing.T) {
	media := writeTestMedia(t, "movie.mkv")
	client := &fakeAirPlayClient{}
	ap := &fakeAirPlay{client: client, prepare: func(airplaymedia.Request) (*airplaymedia.Prepared, error) {
		return &airplaymedia.Prepared{
			Form: airplaymedia.FormHLS, Decision: utils.AirPlayDecision{Mode: utils.AirPlayTranscode},
			Job: fakeHLSJob{dir: t.TempDir()}, SubtitleTrack: -1,
		}, nil
	}}
	m := newAirPlayTestManager(t, ap)
	_, err := m.BeamMedia(context.Background(), domain.BeamRequest{Source: media, TargetDevice: airplayTestDevice.ID, Transcode: "never"})
	var toolErr *domain.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "TRANSCODE_REQUIRED" {
		t.Fatalf("expected TRANSCODE_REQUIRED, got %v", err)
	}
	if len(client.loads) != 0 {
		t.Fatalf("nothing should be loaded, got %+v", client.loads)
	}
}

func TestBeamMediaAirPlayRetriesTranscodedWhenReceiverCannotPlay(t *testing.T) {
	media := writeTestMedia(t, "movie.mkv")
	client := &fakeAirPlayClient{loadErrs: []error{airplay.ErrCouldNotPlay}}
	ap := &fakeAirPlay{client: client}
	ap.prepare = func(req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		if req.ForceTranscode {
			return &airplaymedia.Prepared{
				Form: airplaymedia.FormHLS, Decision: utils.AirPlayDecision{Mode: utils.AirPlayTranscode},
				Job: fakeHLSJob{dir: t.TempDir()}, PlayType: airplay.MediaTypeStreaming, MediaType: "application/vnd.apple.mpegurl",
				Duration: 900, SubtitleTrack: -1,
			}, nil
		}
		return &airplaymedia.Prepared{
			Form: airplaymedia.FormDirectFile, Path: req.Media, MediaType: "video/x-matroska",
			Seekable: true, SubtitleTrack: -1, TranscodeFallback: true,
		}, nil
	}
	m := newAirPlayTestManager(t, ap)
	result, err := m.BeamMedia(context.Background(), domain.BeamRequest{Source: media, TargetDevice: airplayTestDevice.ID})
	if err != nil {
		t.Fatalf("BeamMedia: %v", err)
	}
	if !result.Transcoding || len(client.loads) != 2 || !client.loads[1].Transcoded {
		t.Fatalf("expected transcoded retry: result=%+v loads=%+v", result, client.loads)
	}
	if !ap.lastRequest().ForceTranscode {
		t.Fatalf("retry did not force a transcode")
	}
}

func TestSeekAirPlayRestartsHLSBeyondProducedRange(t *testing.T) {
	media := writeTestMedia(t, "movie.mkv")
	client := &fakeAirPlayClient{status: airplaycast.Status{PlayerState: airplaycast.StatePlaying, Current: 10, SeekableEnd: 60}}
	ap := &fakeAirPlay{client: client}
	ap.prepare = func(req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		return &airplaymedia.Prepared{
			Form: airplaymedia.FormHLS, Decision: utils.AirPlayDecision{Mode: utils.AirPlayRemux},
			Job: fakeHLSJob{dir: t.TempDir()}, PlayType: airplay.MediaTypeStreaming,
			Offset: float64(req.SeekSeconds), Duration: 3600, Seekable: true, SubtitleTrack: -1,
		}, nil
	}
	m := newAirPlayTestManager(t, ap)
	result, err := m.BeamMedia(context.Background(), domain.BeamRequest{Source: media, TargetDevice: airplayTestDevice.ID})
	if err != nil {
		t.Fatalf("BeamMedia: %v", err)
	}

	// Inside what the job produced: a native seek.
	target := 50
	if _, err := m.SeekBeaming(context.Background(), domain.SeekRequest{SessionID: result.SessionID, PositionSeconds: &target}); err != nil {
		t.Fatalf("SeekBeaming: %v", err)
	}
	if len(client.seeks) != 1 || client.seeks[0] != 50 || len(client.loads) != 1 {
		t.Fatalf("expected native seek: seeks=%v loads=%d", client.seeks, len(client.loads))
	}

	// Beyond it: the job restarts at the target.
	target = 1800
	if _, err := m.SeekBeaming(context.Background(), domain.SeekRequest{SessionID: result.SessionID, PositionSeconds: &target}); err != nil {
		t.Fatalf("SeekBeaming: %v", err)
	}
	if len(client.loads) != 2 || ap.lastRequest().SeekSeconds != 1800 {
		t.Fatalf("expected restart at 1800: loads=%d last=%+v", len(client.loads), ap.lastRequest())
	}
	status, err := m.GetBeamingStatus(context.Background(), domain.StatusRequest{SessionID: result.SessionID})
	if err != nil {
		t.Fatalf("GetBeamingStatus: %v", err)
	}
	if *status.PositionSeconds != 1810 || *status.DurationSeconds != 3600 {
		t.Fatalf("position not on source timeline: %+v", status)
	}
}

func TestGetBeamingStatusAirPlayEndedSessionReportsStopped(t *testing.T) {
	media := writeTestMedia(t, "song.mp3")
	client := &fakeAirPlayClient{status: airplaycast.Status{PlayerState: airplaycast.StatePlaying}}
	ap := &fakeAirPlay{client: client, prepare: func(req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		if !req.Speaker {
			t.Errorf("speaker request expected")
		}
		return &airplaymedia.Prepared{Form: airplaymedia.FormDirectFile, Path: req.Media, MediaType: "audio/mpeg", Speaker: true, SubtitleTrack: -1}, nil
	}}
	speaker := airplayTestDevice
	speaker.IsAudioOnly = true
	m := newAirPlayTestManager(t, ap, speaker)
	result, err := m.BeamMedia(context.Background(), domain.BeamRequest{Source: media, TargetDevice: speaker.ID, Transcode: "always"})
	if err != nil {
		t.Fatalf("BeamMedia: %v", err)
	}
	if !client.cfg.AudioOnly || ap.lastRequest().ForceTranscode {
		t.Fatalf("speaker must stream audio without forced transcode: cfg=%+v req=%+v", client.cfg, ap.lastRequest())
	}
	client.mu.Lock()
	client.statusErr, client.disconnects = errors.New("session ended"), true
	client.mu.Unlock()
	status, err := m.GetBeamingStatus(context.Background(), domain.StatusRequest{SessionID: result.SessionID})
	if err != nil {
		t.Fatalf("GetBeamingStatus: %v", err)
	}
	if status.State != "stopped" || status.PositionSeconds != nil {
		t.Fatalf("expected stopped without position, got %+v", status)
	}
}

func TestPairAirPlayTwoStepWithWrongPIN(t *testing.T) {
	var saved []string
	ap := &fakeAirPlay{
		client: &fakeAirPlayClient{},
		store:  &memoryStore{},
		pair: func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
			for {
				cfg.Stage(airplaycast.WaitingAccept)
				cfg.Stage(airplaycast.EnterPIN)
				pin, err := cfg.PIN(ctx)
				if err != nil {
					return airplaycreds.Record{}, err
				}
				cfg.Stage(airplaycast.Verifying)
				if pin == "1234" {
					saved = append(saved, cfg.Addr)
					return airplaycreds.Record{ReceiverID: "psi-1"}, nil
				}
				cfg.Stage(airplaycast.WrongPIN)
			}
		},
	}
	m := newAirPlayTestManager(t, ap)
	ctx := context.Background()

	started, err := m.PairAirPlay(ctx, domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
	if err != nil || started.Status != domain.PairStatusPINRequired {
		t.Fatalf("start: %+v, %v", started, err)
	}
	_, err = m.PairAirPlay(ctx, domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID, PIN: "9999"})
	var toolErr *domain.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "AIRPLAY_WRONG_PIN" {
		t.Fatalf("expected AIRPLAY_WRONG_PIN, got %v", err)
	}
	done, err := m.PairAirPlay(ctx, domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID, PIN: "1234"})
	if err != nil || done.Status != domain.PairStatusPaired {
		t.Fatalf("finish: %+v, %v", done, err)
	}
	if len(saved) != 1 || saved[0] != airplayTestDevice.Address {
		t.Fatalf("pairing not completed against the receiver: %v", saved)
	}
	_, err = m.PairAirPlay(ctx, domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID, PIN: "1234"})
	if !errors.As(err, &toolErr) || toolErr.Code != "AIRPLAY_PAIRING_NOT_STARTED" {
		t.Fatalf("expected AIRPLAY_PAIRING_NOT_STARTED after completion, got %v", err)
	}
}

func TestPairAirPlayContinuesPairingAcceptedBetweenCalls(t *testing.T) {
	accepted := make(chan struct{})
	starts := 0
	ap := &fakeAirPlay{
		client: &fakeAirPlayClient{},
		store:  &memoryStore{},
		pair: func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
			starts++
			cfg.Stage(airplaycast.WaitingAccept)
			select {
			case <-accepted:
			case <-ctx.Done():
				return airplaycreds.Record{}, ctx.Err()
			}
			cfg.Stage(airplaycast.EnterPIN)
			_, err := cfg.PIN(ctx)
			return airplaycreds.Record{}, err
		},
	}
	m := newAirPlayTestManager(t, ap)
	// The caller's request ends before the receiver's user accepts.
	callCtx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	waiting, err := m.PairAirPlay(callCtx, domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
	if err != nil || waiting.Status != domain.PairStatusWaitingAccept {
		t.Fatalf("start: %+v, %v", waiting, err)
	}
	close(accepted)
	prompt, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
	if err != nil || prompt.Status != domain.PairStatusPINRequired {
		t.Fatalf("continue: %+v, %v", prompt, err)
	}
	done, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID, PIN: "1234"})
	if err != nil || done.Status != domain.PairStatusPaired {
		t.Fatalf("finish: %+v, %v", done, err)
	}
	if starts != 1 {
		t.Fatalf("pairing started %d times, the accepted one was dropped", starts)
	}
}

func TestPairAirPlayReportsPairingEndedBetweenCalls(t *testing.T) {
	ended := make(chan struct{})
	ap := &fakeAirPlay{
		client: &fakeAirPlayClient{},
		store:  &memoryStore{},
		pair: func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
			cfg.Stage(airplaycast.EnterPIN)
			<-ended
			return airplaycreds.Record{}, context.DeadlineExceeded
		},
	}
	m := newAirPlayTestManager(t, ap)
	if _, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID}); err != nil {
		t.Fatalf("start: %v", err)
	}
	close(ended)
	_, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID, PIN: "1234"})
	var toolErr *domain.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "AIRPLAY_PAIRING_TIMEOUT" {
		t.Fatalf("expected AIRPLAY_PAIRING_TIMEOUT, got %v", err)
	}
}

func TestPairAirPlayReceiverAnnouncingPINLessSessions(t *testing.T) {
	tt := []struct {
		name       string
		connectErr error
		saved      bool
		want       string
		pairs      int
	}{
		// A new pairing would break casting to it, in go2tv too.
		{name: "accepts them", want: domain.PairStatusNotRequired},
		{name: "accepts them but needs PTP timing", connectErr: airplay.ErrNeedsPTP, want: domain.PairStatusNotRequired},
		{name: "accepts them despite a saved pairing", saved: true, want: domain.PairStatusNotRequired},
		{name: "refuses them", connectErr: airplaycast.ErrPairingRequired, want: domain.PairStatusPINRequired, pairs: 1},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			pairs := make(chan struct{}, 2)
			ap := pinLessAirPlay(&fakeAirPlayClient{connectErr: tc.connectErr})
			ap.store = &memoryStore{saved: tc.saved}
			ap.pair = func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
				pairs <- struct{}{}
				cfg.Stage(airplaycast.EnterPIN)
				_, err := cfg.PIN(ctx)
				return airplaycreds.Record{}, err
			}
			m := newAirPlayTestManager(t, ap)
			got, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
			if err != nil || got.Status != tc.want {
				t.Fatalf("PairAirPlay: %+v, %v, want status %s", got, err, tc.want)
			}
			if ap.client.closes != 1 {
				t.Fatalf("trial session closed %d times", ap.client.closes)
			}
			if len(pairs) != tc.pairs {
				t.Fatalf("pairings started = %d, want %d", len(pairs), tc.pairs)
			}
			// beam_media prefers a saved pairing, which may be the broken kind.
			if strings.Contains(got.Message, "pairing is saved") != tc.saved {
				t.Fatalf("message %q, saved pairing %v", got.Message, tc.saved)
			}
		})
	}
}

func TestPairAirPlayPINLessTrialKeepsPairingErrors(t *testing.T) {
	tt := []struct {
		err  error
		want string
	}{
		{airplay.ErrPairingBusy, "AIRPLAY_PAIRING_BUSY"},
		{airplay.ErrPairingBackoff, "AIRPLAY_PAIRING_BACKOFF"},
		{airplay.ErrMaxPeers, "AIRPLAY_PAIRING_REJECTED"},
	}
	for _, tc := range tt {
		t.Run(tc.want, func(t *testing.T) {
			m := newAirPlayTestManager(t, pinLessAirPlay(&fakeAirPlayClient{connectErr: tc.err}))
			_, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
			var toolErr *domain.ToolError
			if !errors.As(err, &toolErr) || toolErr.Code != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

// Each new pairing replaces the PIN the receiver shows.
func TestPairAirPlayParallelCallsShareOnePairing(t *testing.T) {
	pairs := make(chan struct{}, 4)
	ap := pinLessAirPlay(&fakeAirPlayClient{connectErr: airplaycast.ErrPairingRequired})
	ap.pair = func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
		pairs <- struct{}{}
		cfg.Stage(airplaycast.EnterPIN)
		_, err := cfg.PIN(ctx)
		return airplaycreds.Record{}, err
	}
	m := newAirPlayTestManager(t, ap)
	unlock, err := m.lockDevice(context.Background(), airplayTestDevice.ID)
	if err != nil {
		t.Fatalf("lockDevice: %v", err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			got, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
			if err != nil || got.Status != domain.PairStatusPINRequired {
				t.Errorf("PairAirPlay: %+v, %v", got, err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond) // all four wait for the device
	unlock()
	wg.Wait()
	if len(pairs) != 1 {
		t.Fatalf("pairings started = %d, want 1", len(pairs))
	}
}

// Another session would take the receiver over and end the cast.
func TestPairAirPlayLeavesRunningCastAlone(t *testing.T) {
	client := &fakeAirPlayClient{status: airplaycast.Status{PlayerState: airplaycast.StatePlaying}}
	ap := pinLessAirPlay(client)
	ap.prepare = func(req airplaymedia.Request) (*airplaymedia.Prepared, error) {
		return &airplaymedia.Prepared{Form: airplaymedia.FormDirectFile, Path: req.Media, MediaType: "audio/mpeg", SubtitleTrack: -1}, nil
	}
	m := newAirPlayTestManager(t, ap)
	if _, err := m.BeamMedia(context.Background(), domain.BeamRequest{Source: writeTestMedia(t, "song.mp3"), TargetDevice: airplayTestDevice.ID}); err != nil {
		t.Fatalf("BeamMedia: %v", err)
	}
	got, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
	if err != nil || got.Status != domain.PairStatusNotRequired {
		t.Fatalf("PairAirPlay: %+v, %v", got, err)
	}
	if client.connects != 1 {
		t.Fatalf("receiver connections = %d, want the cast's only", client.connects)
	}
}

func TestPairAirPlayPINLessWaitsForAccept(t *testing.T) {
	m := newAirPlayTestManager(t, pinLessAirPlay(&fakeAirPlayClient{holdForAccept: true}))
	m.airplayStartTimeout = 20 * time.Millisecond
	got, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
	if err != nil || got.Status != domain.PairStatusWaitingAccept {
		t.Fatalf("PairAirPlay: %+v, %v", got, err)
	}
}

func pinLessAirPlay(client *fakeAirPlayClient) *fakeAirPlay {
	return &fakeAirPlay{
		client: client,
		store:  &memoryStore{},
		known:  true,
		info:   airplay.ReceiverInfo{PairingID: "psi-1", Features: airplay.Features{1 << airplay.FeatureSystemPairing}},
	}
}

func TestPairAirPlayRejectsNonAirPlayDevice(t *testing.T) {
	dlna := domain.Device{ID: "dev_dlna", Name: "TV", Address: "http://127.0.0.1:1400/desc.xml", Protocol: "dlna"}
	m := newAirPlayTestManager(t, &fakeAirPlay{client: &fakeAirPlayClient{}, store: &memoryStore{}}, dlna)
	_, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: dlna.ID})
	var toolErr *domain.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "INVALID_ARGUMENT" {
		t.Fatalf("expected INVALID_ARGUMENT, got %v", err)
	}
}

func TestPairAirPlayPasswordReceiver(t *testing.T) {
	ap := &fakeAirPlay{
		client: &fakeAirPlayClient{},
		store:  &memoryStore{},
		known:  true,
		info:   airplay.ReceiverInfo{PasswordRequired: true},
		pair: func(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
			if !cfg.Password {
				return airplaycreds.Record{}, errors.New("password mode expected")
			}
			cfg.Stage(airplaycast.EnterPIN)
			pw, err := cfg.PIN(ctx)
			if err != nil || pw != "open sesame" {
				return airplaycreds.Record{}, airplay.ErrWrongPIN
			}
			return airplaycreds.Record{Password: pw}, nil
		},
	}
	m := newAirPlayTestManager(t, ap)
	started, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID})
	if err != nil || started.Status != domain.PairStatusPasswordRequired {
		t.Fatalf("start: %+v, %v", started, err)
	}
	done, err := m.PairAirPlay(context.Background(), domain.PairAirPlayRequest{TargetDevice: airplayTestDevice.ID, PIN: "open sesame"})
	if err != nil || done.Status != domain.PairStatusPaired {
		t.Fatalf("finish: %+v, %v", done, err)
	}
}

type memoryStore struct{ saved bool }

func (s *memoryStore) Lookup(airplaycreds.Key) (airplaycreds.Record, bool, error) {
	return airplaycreds.Record{}, s.saved, nil
}
func (*memoryStore) List() ([]airplaycreds.Record, error) { return nil, nil }
func (*memoryStore) Save(airplaycreds.Record) error       { return nil }
func (*memoryStore) Forget(string) error                  { return nil }
