package beam

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/go2tv/v3/airplaymedia"
	"go2tv.app/go2tv/v3/castsubtitles"
	"go2tv.app/go2tv/v3/httphandlers"
	"go2tv.app/go2tv/v3/utils"
	"go2tv.app/mcp-beam/internal/adapters"
	"go2tv.app/mcp-beam/internal/domain"
)

const (
	protocolAirPlay = "airplay"

	// defaultAirPlayPrepareTimeout bounds probing and producing the media:
	// speaker audio and still images are generated as whole files first.
	defaultAirPlayPrepareTimeout = 90 * time.Second
	// defaultAirPlayStartTimeout covers macOS's accept prompt and the
	// receiver's start wait, which airplaycast extends to
	// airplaycast.TranscodeStartTimeout for transcoded items.
	defaultAirPlayStartTimeout = 100 * time.Second
	// airplayStatusTimeout bounds a status read. airplaycast answers with
	// the last known status after a shorter wait of its own.
	airplayStatusTimeout = 5 * time.Second
)

// Option configures a Manager.
type Option func(*Manager)

// WithAirPlay enables AirPlay targets.
func WithAirPlay(a adapters.AirPlay) Option {
	return func(m *Manager) { m.airplay = a }
}

// airplayPlayback is the media queued on an AirPlay session. Seeks beyond
// what an HLS job produced restart it, replacing prepared.
type airplayPlayback struct {
	server         *httphandlers.HTTPserver
	base           string
	allowTranscode bool

	mu       sync.Mutex
	req      airplaymedia.Request
	prepared *airplaymedia.Prepared
}

func (p *airplayPlayback) current() (*airplaymedia.Prepared, airplaymedia.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.prepared, p.req
}

// replace installs a restarted item and returns the one it replaced.
func (p *airplayPlayback) replace(prepared *airplaymedia.Prepared, req airplaymedia.Request) *airplaymedia.Prepared {
	p.mu.Lock()
	defer p.mu.Unlock()
	old := p.prepared
	p.prepared, p.req = prepared, req
	return old
}

// cleanup stops the media producer and unmounts its routes.
func (p *airplayPlayback) cleanup() {
	if p == nil {
		return
	}
	p.mu.Lock()
	prepared := p.prepared
	p.prepared = nil
	p.mu.Unlock()
	if prepared != nil {
		prepared.Cleanup()
	}
}

// beamAirPlay casts to an AirPlay receiver. On failure BeamMedia closes the
// torrent; everything else is released here.
func (m *Manager) beamAirPlay(ctx context.Context, req domain.BeamRequest, device *domain.Device, mode string, torrent *torrentPlayback) (*domain.BeamResult, error) {
	if m.airplay == nil {
		return nil, toolError("INTERNAL_ERROR", "AirPlay adapter is not configured")
	}
	speaker := device.IsAudioOnly
	mediaReq, warnings, err := m.airplayRequest(ctx, req, mode, speaker, torrent)
	if err != nil {
		return nil, err
	}
	listenAddr, server, err := m.newAirPlayServer(device.Address)
	if err != nil {
		return nil, err
	}
	pb := &airplayPlayback{server: server, base: "http://" + listenAddr, allowTranscode: mode != transcodeNever}
	client, accepted, err := m.connectAirPlay(ctx, device, speaker, mediaReq.FFmpegPath)
	if err != nil {
		server.StopServer()
		return nil, err
	}
	if accepted.Load() {
		warnings = append(warnings, "the receiver asked to accept this AirPlay request")
	}

	startCtx, cancelStart := m.airplayStartContext(ctx)
	defer cancelStart()
	prepared, mediaReq, mediaURL, startWarnings, err := m.startAirPlayItem(startCtx, client, pb, mediaReq, device)
	if err != nil {
		_ = client.Close()
		server.StopServer()
		return nil, err
	}
	pb.prepared, pb.req = prepared, mediaReq
	warnings = append(warnings, startWarnings...)

	sess := &session{
		ID:            newSessionID(),
		DeviceID:      device.ID,
		DeviceName:    device.Name,
		MediaURL:      mediaURL,
		Title:         mediaTitleFor(req.Source),
		ContentType:   prepared.MediaType,
		Transcoding:   prepared.Transcoded(),
		Warnings:      warnings,
		Protocol:      protocolAirPlay,
		mediaDuration: prepared.Duration,
		airplayClient: client,
		airplay:       pb,
		httpServer:    server,
	}
	if torrent != nil {
		sess.Title = mediaTitleFor(torrent.file.Name)
		sess.sourceCloser, sess.torrent = torrent, torrent
	}
	if err := ctx.Err(); err != nil {
		_ = shutdownSession(sess)
		return nil, err
	}
	m.initializeSessionLifecycle(sess, "playing", strconv.Itoa(int(math.Round(prepared.Start.Seconds()+prepared.Offset))))
	replaced, stored := m.storeSession(sess)
	if !stored {
		_ = shutdownSession(sess)
		return nil, toolError("INTERNAL_ERROR", "beam manager is shutting down")
	}
	_ = shutdownSession(replaced)

	return &domain.BeamResult{
		OK:          true,
		SessionID:   sess.ID,
		DeviceID:    sess.DeviceID,
		MediaURL:    sess.MediaURL,
		Transcoding: sess.Transcoding,
		Warnings:    append([]string{}, sess.Warnings...),
		Torrent:     torrent.status(),
	}, nil
}

// airplayRequest validates req and builds the airplaymedia request.
func (m *Manager) airplayRequest(ctx context.Context, req domain.BeamRequest, mode string, speaker bool, torrent *torrentPlayback) (airplaymedia.Request, []string, error) {
	warnings := []string{}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		return airplaymedia.Request{}, nil, toolError("UNSUPPORTED_MEDIA", "source is empty")
	}
	out := airplaymedia.Request{
		EmbeddedSubtitle: -1,
		SubtitleSize:     utils.SubtitleSizeMedium,
		SeekSeconds:      startSeconds(req.StartSeconds),
		Speaker:          speaker,
	}
	if ffmpegPath, err := m.lookPath("ffmpeg"); err == nil {
		out.FFmpegPath = ffmpegPath
	}

	isURL := false
	switch {
	case torrent != nil:
		out.Media = torrent.path
		out.MediaType = torrent.source.MIME()
	default:
		if parsed, err := url.Parse(source); err == nil && parsed.Scheme != "" {
			isURL = true
		}
		if isURL {
			if _, err := m.validateSourceURLPolicy(source); err != nil {
				return airplaymedia.Request{}, nil, err
			}
			out.Media, out.External = source, true
			if !utils.IsHLSStream(source, "") {
				mediaType, err := m.probeURLMediaType(ctx, source)
				if err != nil {
					return airplaymedia.Request{}, nil, err
				}
				out.MediaType = mediaType
			}
		} else {
			path, err := m.validateLocalFilePath(source, "source")
			if err != nil {
				return airplaymedia.Request{}, nil, err
			}
			out.Media = path
		}
	}

	subtitleMode := normalizedPlaybackSubtitleMode(req.SubtitleMode)
	switch {
	case speaker:
		if mode == transcodeAlways {
			warnings = append(warnings, "transcode=always ignored: AirPlay speakers decode audio with ffmpeg")
		}
		if subtitleMode == "burn" || strings.TrimSpace(req.SubtitlesPath) != "" || req.EmbeddedSubtitleTrack != nil {
			warnings = append(warnings, "subtitles ignored: AirPlay speakers play audio only")
		}
		return out, warnings, nil
	case mode == transcodeAlways:
		out.ForceTranscode = true
	}
	if subtitleMode == "off" {
		return out, warnings, nil
	}

	var err error
	switch {
	case torrent == nil && !isURL && req.EmbeddedSubtitleTrack == nil:
		// Local files pick up a sidecar .srt/.vtt/.ass when none is given.
		out.SubtitlePath, err = m.resolveSubtitlePathForFile(out.Media, req.SubtitlesPath)
	default:
		out.SubtitlePath, err = m.validateLocalFilePath(req.SubtitlesPath, "subtitles_path")
	}
	if err != nil {
		return airplaymedia.Request{}, nil, err
	}
	if out.SubtitlePath == "" && req.EmbeddedSubtitleTrack != nil {
		if isURL || torrent != nil {
			return airplaymedia.Request{}, nil, toolError("UNSUPPORTED_MEDIA", "embedded subtitles require a local media file")
		}
		out.EmbeddedSubtitle = *req.EmbeddedSubtitleTrack
	}
	if subtitleMode == "burn" {
		out.BurnSubtitles = true
		if torrent != nil && out.SubtitlePath == "" {
			out.TorrentSource = castsubtitles.TorrentSource(torrent.path, true)
		}
	}
	return out, warnings, nil
}

// probeURLMediaType reads the Content-Type of a remote URL, which decides
// whether the receiver gets it directly.
func (m *Manager) probeURLMediaType(ctx context.Context, sourceURL string) (string, error) {
	probeCtx, cancel := m.operationContext(ctx)
	defer cancel()
	mediaType, closer, err := m.prepareRetainedURLMedia(probeCtx, sourceURL)
	if closer != nil {
		_ = closer.Close()
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to stream source URL: %v", err))
	}
	if mediaType == "/" || mediaType == "application/octet-stream" {
		mediaType = ""
	}
	return mediaType, nil
}

// newAirPlayServer starts the media server the receiver fetches from.
func (m *Manager) newAirPlayServer(deviceAddress string) (string, *httphandlers.HTTPserver, error) {
	if m.listenAddressForDevice == nil {
		return "", nil, toolError("INTERNAL_ERROR", "listen address resolver is not configured")
	}
	listenAddr, err := m.listenAddressForDevice(deviceAddress)
	if err != nil {
		return "", nil, toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to select media listen address: %v", err))
	}
	if err := m.validateBindAddress(listenAddr); err != nil {
		return "", nil, err
	}
	server := httphandlers.NewServer(listenAddr)
	if err := startStreamServer(server); err != nil {
		return "", nil, toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to start media server: %v", err))
	}
	return listenAddr, server, nil
}

// connectAirPlay opens an authenticated session. accepted reports that the
// receiver held the connection behind an accept prompt.
func (m *Manager) connectAirPlay(ctx context.Context, device *domain.Device, speaker bool, ffmpegPath string) (adapters.AirPlayClient, *atomic.Bool, error) {
	accepted := &atomic.Bool{}
	cfg := airplaycast.Config{
		Addr:           device.Address,
		Name:           device.Name,
		Store:          m.airplay.Store(),
		AudioOnly:      speaker,
		FFmpegPath:     ffmpegPath,
		OnAcceptPrompt: func() { accepted.Store(true) },
	}
	info, known := m.airplay.Receiver(device.Address)
	if known {
		cfg.PairingID, cfg.Mode = info.PairingID, info.PairingMode()
		cfg.DeviceID, cfg.Model, cfg.Features = info.DeviceID, info.Model, info.Features
	}
	client := m.airplay.NewClient(cfg)
	connectCtx, cancel := m.airplayStartContext(ctx)
	defer cancel()
	if err := client.Connect(connectCtx); err != nil {
		_ = client.Close()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, airplayConnectError(err, device, cfg.Mode)
	}
	return client, accepted, nil
}

func (m *Manager) airplayStartContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if m.airplayStartTimeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, m.airplayStartTimeout)
}

// startAirPlayItem prepares, serves and queues req. Media the receiver
// refuses is retried once (Prepared.Retry): HDR tone-mapped to SDR, else
// transcoded, unless transcoding is disabled.
func (m *Manager) startAirPlayItem(ctx context.Context, client adapters.AirPlayClient, pb *airplayPlayback, req airplaymedia.Request, device *domain.Device) (*airplaymedia.Prepared, airplaymedia.Request, string, []string, error) {
	var warnings []string
	prepared, err := m.prepareAirPlay(ctx, pb, req)
	if err != nil {
		return nil, req, "", nil, err
	}
	// Like Chromecast, only transcoding is worth a warning; the reason for
	// direct play ("Compatible: playing directly") is not.
	if prepared.Transcoded() && prepared.Reason != "" {
		warnings = append(warnings, prepared.Reason)
	}
	mediaURL, err := loadAirPlay(ctx, client, pb, prepared)
	if retry, ok := prepared.Retry(req); ok && pb.allowTranscode && errors.Is(err, airplay.ErrCouldNotPlay) && ctx.Err() == nil {
		prepared.Cleanup()
		if retry.ForceSDR {
			warnings = append(warnings, "the receiver did not start HDR output; retried tone-mapped to SDR")
		} else {
			warnings = append(warnings, "the receiver could not play the media directly; retried transcoded")
		}
		req = retry
		if prepared, err = m.prepareAirPlay(ctx, pb, req); err != nil {
			return nil, req, "", nil, err
		}
		mediaURL, err = loadAirPlay(ctx, client, pb, prepared)
	}
	if err != nil {
		prepared.Cleanup()
		if ctx.Err() != nil && !errors.Is(err, airplay.ErrCouldNotPlay) {
			return nil, req, "", nil, toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to start AirPlay playback: %v", ctx.Err()))
		}
		return nil, req, "", nil, airplayLoadError(err, device)
	}
	return prepared, req, mediaURL, warnings, nil
}

func (m *Manager) prepareAirPlay(ctx context.Context, pb *airplayPlayback, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
	timeout := m.airplayPrepareTimeout
	if timeout <= 0 {
		timeout = defaultAirPlayPrepareTimeout
	}
	prepareCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	prepared, err := m.airplay.Prepare(prepareCtx, req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, airplayPrepareError(err)
	}
	if !pb.allowTranscode && prepared.Transcoded() {
		prepared.Cleanup()
		return nil, toolError("TRANSCODE_REQUIRED", "the AirPlay receiver cannot play this media without transcoding, but transcode is set to never")
	}
	return prepared, nil
}

func loadAirPlay(ctx context.Context, client adapters.AirPlayClient, pb *airplayPlayback, prepared *airplaymedia.Prepared) (string, error) {
	mediaURL, err := prepared.Register(pb.server, pb.base)
	if err != nil {
		return "", err
	}
	return mediaURL, client.Load(ctx, prepared.LoadRequest(mediaURL))
}

// airplayTimeline is the receiver status on the source timeline. ended
// reports a session the receiver closed: playback is over.
type airplayTimeline struct {
	state       string
	position    float64
	duration    float64
	seekableEnd float64
	live        bool
	failed      bool
	ended       bool
}

func (m *Manager) readAirPlayTimeline(ctx context.Context, sess *session) (airplayTimeline, error) {
	if sess.airplayClient == nil || sess.airplay == nil {
		return airplayTimeline{}, toolError("INTERNAL_ERROR", "AirPlay session is not configured")
	}
	prepared, _ := sess.airplay.current()
	statusCtx, cancel := context.WithTimeout(ctx, airplayStatusTimeout)
	defer cancel()
	st, err := sess.airplayClient.GetStatus(statusCtx)
	if err != nil {
		if !sess.airplayClient.IsConnected() {
			// The receiver closed the session: the queue ran out or it
			// was taken over by another sender.
			return airplayTimeline{state: "stopped", ended: true, duration: sess.mediaDuration}, nil
		}
		return airplayTimeline{}, toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to query AirPlay playback status: %v", err))
	}
	out := airplayTimeline{
		state:  normalizeCastState(st.PlayerState),
		live:   st.Live,
		failed: st.PlayerState == airplaycast.StateIdle && st.IdleReason == airplaycast.IdleError,
	}
	offset := 0.0
	if prepared != nil {
		offset = prepared.Offset
		out.live = out.live || prepared.Live
		out.duration = prepared.Duration
	}
	out.position = offset + st.Current
	if out.duration <= 0 && st.Duration > 0 {
		out.duration = offset + st.Duration
	}
	if out.live {
		out.duration = 0
	}
	out.seekableEnd = st.SeekableEnd
	return out, nil
}

func (m *Manager) applyAirPlayStatus(ctx context.Context, sess *session, result *domain.StatusResult) error {
	tl, err := m.readAirPlayTimeline(ctx, sess)
	if err != nil {
		return err
	}
	result.State = tl.state
	if tl.failed {
		result.Warnings = append(result.Warnings, "the AirPlay receiver stopped playback with an error")
	}
	result.PositionSeconds = nil
	if !tl.ended {
		result.PositionSeconds = float64Ptr(tl.position)
	}
	result.DurationSeconds = nil
	if tl.duration > 0 {
		result.DurationSeconds = float64Ptr(tl.duration)
	}
	position := ""
	if !tl.ended {
		position = strconv.Itoa(int(math.Round(tl.position)))
	}
	sess.stateMu.Lock()
	sess.recordObservationLocked(tl.state, position, m.now())
	sess.stateMu.Unlock()
	return nil
}

func (m *Manager) playAirPlay(ctx context.Context, sess *session, pause bool) error {
	if sess.airplayClient == nil {
		return toolError("INTERNAL_ERROR", "AirPlay session is not configured")
	}
	ctx, cancel := m.operationContext(ctx)
	defer cancel()
	if pause {
		if err := sess.airplayClient.Pause(ctx); err != nil {
			return toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to pause AirPlay playback: %v", err))
		}
		return nil
	}
	if err := sess.airplayClient.Play(ctx); err != nil {
		return toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to resume AirPlay playback: %v", err))
	}
	return nil
}

// seekAirPlay moves playback to source second target. It seeks natively
// inside the receiver's seekable range and restarts a remux/transcode
// beyond it (an HLS job only holds what it produced so far).
func (m *Manager) seekAirPlay(ctx context.Context, sess *session, target int) error {
	if sess.airplayClient == nil || sess.airplay == nil {
		return toolError("INTERNAL_ERROR", "AirPlay session is not configured")
	}
	sess.playbackMu.Lock()
	defer sess.playbackMu.Unlock()
	ctx, cancelSeek := context.WithCancel(ctx)
	sess.seekCancelMu.Lock()
	if sess.seekClosing {
		sess.seekCancelMu.Unlock()
		cancelSeek()
		return toolError("PROTOCOL_ERROR", "session is closing")
	}
	sess.seekCancel = cancelSeek
	sess.seekCancelMu.Unlock()
	defer func() {
		sess.seekCancelMu.Lock()
		sess.seekCancel = nil
		sess.seekCancelMu.Unlock()
		cancelSeek()
	}()
	if sess.closed {
		return toolError("PROTOCOL_ERROR", "session is closed")
	}

	tl, err := m.readAirPlayTimeline(ctx, sess)
	if err != nil {
		return err
	}
	if tl.live {
		return airplaySeekUnsupportedError("live streams cannot be seeked")
	}
	if tl.ended {
		return toolError("PROTOCOL_ERROR", "the AirPlay session has ended; start a new beam")
	}
	prepared, req := sess.airplay.current()
	if prepared == nil {
		return toolError("INTERNAL_ERROR", "AirPlay session has no media")
	}
	rel := int(math.Round(float64(target) - prepared.Offset))
	restartable := prepared.Form == airplaymedia.FormHLS && !prepared.Live
	if restartable && (rel < 0 || float64(rel) > tl.seekableEnd) {
		return m.restartAirPlay(ctx, sess, req, target)
	}
	if !prepared.Seekable && prepared.Form != airplaymedia.FormHLS {
		return airplaySeekUnsupportedError("the receiver cannot seek this media")
	}
	rel = max(rel, 0)
	if tl.seekableEnd > 0 && float64(rel) > tl.seekableEnd {
		rel = int(tl.seekableEnd)
	}
	seekCtx, cancel := m.operationContext(ctx)
	defer cancel()
	if err := sess.airplayClient.Seek(seekCtx, rel); err != nil {
		if errors.Is(err, airplaycast.ErrNotSeekable) {
			return airplaySeekUnsupportedError(err.Error())
		}
		return toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to seek AirPlay playback: %v", err))
	}
	return nil
}

// restartAirPlay queues the media again from source second target.
func (m *Manager) restartAirPlay(ctx context.Context, sess *session, req airplaymedia.Request, target int) error {
	req.SeekSeconds = target
	startCtx, cancel := m.airplayStartContext(ctx)
	defer cancel()
	device := &domain.Device{ID: sess.DeviceID, Name: sess.DeviceName}
	prepared, req, mediaURL, _, err := m.startAirPlayItem(startCtx, sess.airplayClient, sess.airplay, req, device)
	if err != nil {
		return err
	}
	if old := sess.airplay.replace(prepared, req); old != nil {
		old.Cleanup()
	}
	sess.setTimeline(mediaURL, 0)
	return nil
}

// observeAirPlay feeds the idle cleanup from the receiver status.
func (m *Manager) observeAirPlay(sess *session, observedAt time.Time) {
	if sess.airplayClient == nil {
		return
	}
	tl, err := m.readAirPlayTimeline(context.Background(), sess)
	if err != nil {
		return
	}
	position := ""
	if tl.state == "playing" && !tl.ended {
		position = strconv.Itoa(int(math.Round(tl.position)))
	}
	sess.stateMu.Lock()
	sess.recordObservationLocked(tl.state, position, observedAt)
	sess.stateMu.Unlock()
}

// shutdownAirPlay stops the receiver, then the media producer. The caller
// stops the HTTP server afterwards.
func shutdownAirPlay(sess *session, report *sessionShutdownReport) {
	if sess.airplayClient != nil {
		if err := sess.airplayClient.Stop(); err != nil {
			report.stopErrors = append(report.stopErrors, fmt.Sprintf("stop: %v", err))
		}
		if err := sess.airplayClient.Close(); err != nil {
			report.cleanupWarnings = append(report.cleanupWarnings, fmt.Sprintf("close: %v", err))
		}
	}
	sess.airplay.cleanup()
}

func airplaySeekUnsupportedError(message string) *domain.ToolError {
	return &domain.ToolError{
		Code:    "SEEK_UNSUPPORTED",
		Message: message,
		Details: map[string]any{"protocol": protocolAirPlay},
	}
}

func airplayPairingRequiredError(device *domain.Device, password bool) *domain.ToolError {
	what := "a one-time PIN pairing"
	fix := "Call pair_airplay with this target_device; the receiver shows a 4-digit PIN. Then call pair_airplay again with that pin, and retry beam_media."
	if password {
		what = "its AirPlay password"
		fix = "Call pair_airplay with this target_device, then call it again with the receiver's AirPlay password as pin, and retry beam_media."
	}
	return &domain.ToolError{
		Code:    "AIRPLAY_PAIRING_REQUIRED",
		Message: fmt.Sprintf("AirPlay receiver %q requires %s: call pair_airplay first", device.Name, what),
		SuggestedFixes: []string{
			fix,
			"Pairings are shared with go2tv: pairing the receiver in go2tv works too.",
		},
		Details: map[string]any{"device_id": device.ID, "password": password},
	}
}

func airplayConnectError(err error, device *domain.Device, mode airplay.PairingMode) error {
	switch {
	case errors.Is(err, airplaycast.ErrPairingRequired):
		password := mode == airplay.PairingPassword || errors.Is(err, airplay.ErrPasswordRequired)
		return airplayPairingRequiredError(device, password)
	case errors.Is(err, airplaycast.ErrUnsupportedReceiver):
		return &domain.ToolError{
			Code:    "AIRPLAY_ACCESS_UNSUPPORTED",
			Message: fmt.Sprintf("AirPlay receiver %q only allows the current user or home members: %v", device.Name, err),
			SuggestedFixes: []string{
				"On the receiver, set AirPlay access to 'Everyone' or 'Anyone on the same network'.",
			},
		}
	case airplaycast.NotAccepted(err):
		return &domain.ToolError{
			Code:    "AIRPLAY_NOT_ACCEPTED",
			Message: fmt.Sprintf("the AirPlay request was not accepted on %q: %v", device.Name, err),
			SuggestedFixes: []string{
				"Accept the AirPlay request on the receiver's screen, then retry.",
			},
		}
	case errors.Is(err, airplay.ErrSetupRefused):
		return toolError("PROTOCOL_ERROR", fmt.Sprintf("%v (the receiver may not support this kind of stream, such as video on a speaker)", err))
	}
	return toolError("DEVICE_UNREACHABLE", fmt.Sprintf("failed to connect to AirPlay receiver: %v", err))
}

func airplayPrepareError(err error) error {
	var toolErr *domain.ToolError
	switch {
	case errors.As(err, &toolErr):
		return err
	case errors.Is(err, airplaymedia.ErrSpeakerAudioOnly):
		return toolError("UNSUPPORTED_MEDIA", "AirPlay speakers play audio only; choose a video receiver for video or images")
	case errors.Is(err, airplaymedia.ErrSpeakerNeedsFFmpeg),
		errors.Is(err, airplaymedia.ErrImageNeedsFFmpeg),
		errors.Is(err, airplaymedia.ErrFFmpegRequired):
		tErr := ffmpegNotFoundError()
		tErr.Message = err.Error()
		return tErr
	case errors.Is(err, airplaymedia.ErrDolbyVisionFFmpeg):
		return toolError("UNSUPPORTED_MEDIA", err.Error())
	case errors.Is(err, airplaymedia.ErrNotMedia):
		return toolError("UNSUPPORTED_MEDIA", "not a playable media file")
	}
	return toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to prepare media for AirPlay: %v", err))
}

func airplayLoadError(err error, device *domain.Device) error {
	switch {
	case errors.Is(err, airplaycast.ErrPairingRequired), airplaycast.NotAccepted(err),
		errors.Is(err, airplaycast.ErrUnsupportedReceiver), errors.Is(err, airplay.ErrSetupRefused):
		return airplayConnectError(err, device, airplay.PairingUnknown)
	case errors.Is(err, airplay.ErrCannotFetch):
		return toolError("PROTOCOL_ERROR", fmt.Sprintf("%v (check that the receiver can reach this computer)", err))
	case errors.Is(err, airplay.ErrAudioSource):
		return toolError("UNSUPPORTED_MEDIA", fmt.Sprintf("%v (ffmpeg could not decode the audio)", err))
	case errors.Is(err, airplay.ErrCouldNotPlay):
		return toolError("UNSUPPORTED_MEDIA", fmt.Sprintf("%v (format not supported by the receiver; try transcode=always)", err))
	case errors.Is(err, airplay.ErrRefused):
		return toolError("PROTOCOL_ERROR", fmt.Sprintf("the AirPlay receiver refused the media: %v", err))
	}
	return toolError("PROTOCOL_ERROR", fmt.Sprintf("failed to start AirPlay playback: %v", err))
}
