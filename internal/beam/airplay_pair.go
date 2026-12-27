package beam

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go2tv.app/go2tv/v3/airplay"
	"go2tv.app/go2tv/v3/airplaycast"
	"go2tv.app/mcp-beam/internal/domain"
)

const (
	// airplayPairLifetime bounds a pairing from its start to the last PIN.
	airplayPairLifetime = 5 * time.Minute
	// airplayPairWait bounds how long one pair_airplay call waits for the
	// receiver: for its PIN, an accept prompt or the PIN's verdict.
	airplayPairWait = 45 * time.Second
)

// airplayPairing is a pair-setup running in the background between the
// pair_airplay call that starts it and the one that brings the PIN.
// airplaycast.Pair asks for the PIN through a callback, which waits on pin.
type airplayPairing struct {
	device   domain.Device
	password bool
	started  time.Time
	cancel   context.CancelFunc
	pin      chan string

	mu     sync.Mutex
	stages []airplaycast.PairStage
	// prompted: the caller was told to bring a PIN.
	prompted bool
	done     bool
	err      error
	changed  chan struct{}
}

func newAirPlayPairing(device domain.Device, password bool, cancel context.CancelFunc) *airplayPairing {
	return &airplayPairing{
		device: device, password: password, started: time.Now(), cancel: cancel,
		pin:     make(chan string, 1),
		changed: make(chan struct{}),
	}
}

func (p *airplayPairing) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *airplayPairing) addStage(stage airplaycast.PairStage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stages = append(p.stages, stage)
	p.notifyLocked()
}

func (p *airplayPairing) finish(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done, p.err = true, err
	p.notifyLocked()
}

// resumable reports a pairing the next call without a PIN continues instead
// of restarting: the caller has not seen its result or PIN prompt yet, such
// as an accept prompt answered between two calls, or a parallel call made it
// since this one began.
func (p *airplayPairing) resumable(callBegan time.Time) bool {
	if p == nil || time.Since(p.started) >= airplayPairLifetime {
		return false
	}
	if p.started.After(callBegan) {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done || !p.prompted {
		return true
	}
	return p.stages[len(p.stages)-1] != airplaycast.EnterPIN
}

type pairSnapshot struct {
	stages  []airplaycast.PairStage
	done    bool
	err     error
	changed <-chan struct{}
}

func (p *airplayPairing) snapshot() pairSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return pairSnapshot{stages: append([]airplaycast.PairStage(nil), p.stages...), done: p.done, err: p.err, changed: p.changed}
}

func (s pairSnapshot) last() (airplaycast.PairStage, bool) {
	if len(s.stages) == 0 {
		return 0, false
	}
	return s.stages[len(s.stages)-1], true
}

// wait returns the first snapshot cond accepts, or the latest one when ctx
// ends or the wait times out.
func (p *airplayPairing) wait(ctx context.Context, cond func(pairSnapshot) bool) pairSnapshot {
	timer := time.NewTimer(airplayPairWait)
	defer timer.Stop()
	for {
		snap := p.snapshot()
		if snap.done || cond(snap) {
			return snap
		}
		select {
		case <-snap.changed:
		case <-ctx.Done():
			return p.snapshot()
		case <-timer.C:
			return p.snapshot()
		}
	}
}

// PairAirPlay pairs an AirPlay receiver that needs it in two calls: without a PIN it
// starts a pair-setup and returns once the receiver shows its PIN; with
// the PIN (or the receiver's AirPlay password) it completes it and saves
// the credentials to go2tv's shared pairing store.
func (m *Manager) PairAirPlay(ctx context.Context, req domain.PairAirPlayRequest) (*domain.PairAirPlayResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if m.isClosed() {
		return nil, toolError("INTERNAL_ERROR", "beam manager is shutting down")
	}
	if m.airplay == nil {
		return nil, toolError("INTERNAL_ERROR", "AirPlay adapter is not configured")
	}
	if m.discovery == nil {
		return nil, toolError("INTERNAL_ERROR", "beam manager is not configured")
	}
	deviceCtx, cancel := m.operationContext(ctx)
	device, err := m.resolveDevice(deviceCtx, req.TargetDevice)
	cancel()
	if err != nil {
		return nil, err
	}
	if device.Protocol != protocolAirPlay {
		return nil, toolError("INVALID_ARGUMENT", fmt.Sprintf("%q is a %s device; pair_airplay only pairs AirPlay receivers", device.Name, device.Protocol))
	}
	if req.PIN == "" {
		return m.startAirPlayPairing(ctx, device)
	}
	return m.finishAirPlayPairing(ctx, device, req.PIN)
}

func (m *Manager) startAirPlayPairing(ctx context.Context, device *domain.Device) (*domain.PairAirPlayResult, error) {
	p, result, err := m.beginAirPlayPairing(ctx, device)
	if p == nil {
		return result, err
	}
	snap := p.wait(ctx, func(s pairSnapshot) bool {
		stage, ok := s.last()
		return ok && stage == airplaycast.EnterPIN
	})
	return m.pairingResult(p, snap)
}

// beginAirPlayPairing starts a pairing or continues the one under way. Without
// a pairing it returns the call's answer.
func (m *Manager) beginAirPlayPairing(ctx context.Context, device *domain.Device) (*airplayPairing, *domain.PairAirPlayResult, error) {
	began := time.Now()
	store := m.airplay.Store()
	if store == nil {
		return nil, nil, toolError("INTERNAL_ERROR", "cannot save AirPlay pairings: the user config directory is unavailable")
	}
	info, known := m.airplay.Receiver(device.Address)
	if known && info.PairingMode() == airplay.PairingUnsupported {
		return nil, nil, airplayConnectError(airplaycast.ErrUnsupportedReceiver, device, airplay.PairingUnsupported)
	}
	password := known && info.PairingMode() == airplay.PairingPassword
	if known && info.PairingMode() == airplay.PairingTransient {
		// Held until the pairing is registered, so a parallel call joins it.
		unlock, err := m.lockDevice(ctx, device.ID)
		if err != nil {
			return nil, nil, err
		}
		defer unlock()
		if !m.pairingStarted(device.ID) {
			result, err := m.airplayPINLess(ctx, device, info)
			if result != nil || err != nil {
				return nil, result, err
			}
		}
	}

	pairCtx, cancel := context.WithTimeout(context.Background(), airplayPairLifetime)
	p := newAirPlayPairing(*device, password, cancel)
	m.pairMu.Lock()
	if m.pairClose {
		m.pairMu.Unlock()
		cancel()
		return nil, nil, toolError("INTERNAL_ERROR", "beam manager is shutting down")
	}
	old := m.pairings[device.ID]
	if old.resumable(began) {
		m.pairMu.Unlock()
		cancel()
		return old, nil, nil
	}
	if old != nil {
		old.cancel()
	}
	m.pairings[device.ID] = p
	m.pairMu.Unlock()

	cfg := airplaycast.PairConfig{
		Addr:     device.Address,
		Name:     device.Name,
		Store:    store,
		Password: password,
		Stage:    p.addStage,
		PIN: func(ctx context.Context) (string, error) {
			select {
			case pin := <-p.pin:
				return pin, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	}
	if known {
		cfg.PairingID, cfg.DeviceID = info.PairingID, info.DeviceID
	}
	go func() {
		defer cancel()
		_, err := m.airplay.Pair(pairCtx, cfg)
		p.finish(err)
	}()
	return p, nil, nil
}

func (m *Manager) pairingStarted(deviceID string) bool {
	m.pairMu.Lock()
	defer m.pairMu.Unlock()
	return m.pairings[deviceID] != nil
}

// airplayPINLess answers for a receiver that announces PIN-less sessions and
// takes one; nil means it refused and needs a PIN. The caller holds the device
// lock. Pairing one that takes it
// is harmful: shairport-sync drops every session that uses the saved pairing.
func (m *Manager) airplayPINLess(ctx context.Context, device *domain.Device, info airplay.ReceiverInfo) (*domain.PairAirPlayResult, error) {
	result := &domain.PairAirPlayResult{
		OK: true, DeviceID: device.ID, DeviceName: device.Name, Status: domain.PairStatusNotRequired,
		Message: fmt.Sprintf("%s needs no pairing: use beam_media directly.", device.Name),
	}
	if sess := m.activeSession(device.ID); sess != nil && sess.airplayClient != nil && sess.airplayClient.IsConnected() {
		// Another session would take the receiver over and end this cast.
		return result, nil
	}
	var prompted atomic.Bool
	client := m.airplay.NewClient(airplaycast.Config{
		Addr: device.Address, Name: device.Name, PairingID: info.PairingID, DeviceID: info.DeviceID,
		Model: info.Model, Features: info.Features, Mode: airplay.PairingTransient, AudioOnly: device.IsAudioOnly,
		OnAcceptPrompt: func() { prompted.Store(true) },
	})
	defer client.Close()
	startCtx, cancelStart := m.airplayStartContext(ctx)
	defer cancelStart()
	connectCtx, cancel := context.WithTimeout(startCtx, airplayPairWait)
	defer cancel()
	err := client.Connect(connectCtx)
	switch {
	case err == nil, errors.Is(err, airplay.ErrNeedsPTP):
		// ErrNeedsPTP: the session was accepted, only its timing failed.
		if m.airplayPairingSaved(device, info) {
			result.Message += " A pairing is saved for it: if casting fails, remove that pairing in go2tv's AirPlay Pairings settings."
		}
		return result, nil
	case errors.Is(err, airplaycast.ErrPairingRequired):
		return nil, nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case prompted.Load() && connectCtx.Err() != nil:
		result.Status = domain.PairStatusWaitingAccept
		result.Message = fmt.Sprintf("Waiting for %s: accept the AirPlay request on the receiver, then call pair_airplay again without pin.", device.Name)
		return result, nil
	case errors.Is(err, airplay.ErrPairingBackoff), errors.Is(err, airplay.ErrMaxPeers), errors.Is(err, airplay.ErrPairingBusy):
		return nil, airplayPairError(err, device)
	}
	return nil, airplayConnectError(err, device, airplay.PairingTransient)
}

func (m *Manager) airplayPairingSaved(device *domain.Device, info airplay.ReceiverInfo) bool {
	store := m.airplay.Store()
	if store == nil {
		return false
	}
	addr := strings.TrimPrefix(device.Address, "http://")
	for _, key := range airplaycast.StoreKeys(info.PairingID, info.DeviceID, addr) {
		if _, ok, err := store.Lookup(key); err == nil && ok {
			return true
		}
	}
	return false
}

func (m *Manager) finishAirPlayPairing(ctx context.Context, device *domain.Device, pin string) (*domain.PairAirPlayResult, error) {
	m.pairMu.Lock()
	p := m.pairings[device.ID]
	m.pairMu.Unlock()
	if p == nil {
		return nil, &domain.ToolError{
			Code:           "AIRPLAY_PAIRING_NOT_STARTED",
			Message:        fmt.Sprintf("no AirPlay pairing is waiting for a PIN on %q", device.Name),
			SuggestedFixes: []string{"Call pair_airplay without pin to start pairing, then call it again with the PIN the receiver shows."},
		}
	}
	before := p.snapshot()
	if before.done {
		// It ended between the calls: report how.
		return m.pairingResult(p, before)
	}
	if !p.password {
		pin = strings.TrimSpace(pin)
		if !airplaycast.ValidPIN(pin) {
			return nil, toolError("INVALID_ARGUMENT", fmt.Sprintf("pin must be the %d-digit PIN the receiver shows", airplaycast.PINLength))
		}
	}
	if stage, ok := before.last(); !ok || stage != airplaycast.EnterPIN {
		return m.pairingResult(p, before)
	}
	select {
	case p.pin <- pin:
	default:
		return nil, toolError("INVALID_ARGUMENT", "a PIN for this pairing is already being checked")
	}

	// Done, or a wrong PIN that asked for the next one.
	from := len(before.stages)
	snap := p.wait(ctx, func(s pairSnapshot) bool {
		wrong := false
		for _, stage := range s.stages[from:] {
			if stage == airplaycast.WrongPIN {
				wrong = true
			}
			if wrong && stage == airplaycast.EnterPIN {
				return true
			}
		}
		return false
	})
	if !snap.done {
		for _, stage := range snap.stages[from:] {
			if stage != airplaycast.WrongPIN {
				continue
			}
			what := "PIN was wrong; the receiver now shows a new PIN"
			if p.password {
				what = "AirPlay password was wrong"
			}
			return nil, &domain.ToolError{
				Code:           "AIRPLAY_WRONG_PIN",
				Message:        fmt.Sprintf("the %s: call pair_airplay again with it", what),
				SuggestedFixes: []string{"Call pair_airplay with the same target_device and the new pin."},
			}
		}
	}
	return m.pairingResult(p, snap)
}

// pairingResult reports a pairing snapshot and forgets finished pairings.
func (m *Manager) pairingResult(p *airplayPairing, snap pairSnapshot) (*domain.PairAirPlayResult, error) {
	result := &domain.PairAirPlayResult{OK: true, DeviceID: p.device.ID, DeviceName: p.device.Name}
	if snap.done {
		m.forgetPairing(p)
		if snap.err != nil {
			return nil, airplayPairError(snap.err, &p.device)
		}
		result.Status = domain.PairStatusPaired
		result.Message = fmt.Sprintf("Paired with %s. beam_media can now use it; go2tv shares this pairing.", p.device.Name)
		return result, nil
	}
	stage, _ := snap.last()
	if stage == airplaycast.EnterPIN {
		p.mu.Lock()
		p.prompted = true
		p.mu.Unlock()
	}
	switch {
	case stage == airplaycast.EnterPIN && p.password:
		result.Status = domain.PairStatusPasswordRequired
		result.Message = fmt.Sprintf("%s requires its AirPlay password: call pair_airplay again with the password as pin.", p.device.Name)
	case stage == airplaycast.EnterPIN:
		result.Status = domain.PairStatusPINRequired
		result.Message = fmt.Sprintf("%s now shows a %d-digit PIN: call pair_airplay again with it as pin.", p.device.Name, airplaycast.PINLength)
	default:
		result.Status = domain.PairStatusWaitingAccept
		result.Message = fmt.Sprintf("Waiting for %s: accept the AirPlay request on the receiver if it asks, then call pair_airplay again without pin.", p.device.Name)
	}
	return result, nil
}

func (m *Manager) forgetPairing(p *airplayPairing) {
	m.pairMu.Lock()
	defer m.pairMu.Unlock()
	if m.pairings[p.device.ID] == p {
		delete(m.pairings, p.device.ID)
	}
}

func (m *Manager) cancelPairings() {
	m.pairMu.Lock()
	defer m.pairMu.Unlock()
	m.pairClose = true
	for id, p := range m.pairings {
		p.cancel()
		delete(m.pairings, id)
	}
}

func airplayPairError(err error, device *domain.Device) error {
	restart := "Call pair_airplay without pin to start again."
	pairErr := func(code, message string) *domain.ToolError {
		return &domain.ToolError{Code: code, Message: message, SuggestedFixes: []string{restart}}
	}
	switch {
	case errors.Is(err, airplay.ErrWrongPIN):
		return pairErr("AIRPLAY_WRONG_PIN", "pairing failed: wrong PIN or password too many times")
	case airplaycast.NotAccepted(err):
		return pairErr("AIRPLAY_NOT_ACCEPTED", fmt.Sprintf("the pairing request was declined or not accepted on %q", device.Name))
	case errors.Is(err, airplay.ErrPairingBackoff):
		return pairErr("AIRPLAY_PAIRING_BACKOFF", "the receiver refuses pairing after too many attempts; wait a few minutes")
	case errors.Is(err, airplay.ErrMaxPeers):
		return pairErr("AIRPLAY_PAIRING_REJECTED", "the receiver has too many paired senders; remove one in its settings")
	case errors.Is(err, airplay.ErrPairingBusy):
		return pairErr("AIRPLAY_PAIRING_BUSY", "the receiver is busy pairing with another sender")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return pairErr("AIRPLAY_PAIRING_TIMEOUT", "the pairing expired before it was completed")
	}
	return pairErr("PROTOCOL_ERROR", fmt.Sprintf("AirPlay pairing failed: %v", err))
}
