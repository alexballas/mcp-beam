package discovery

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/mcp-beam/internal/adapters"
	"go2tv.app/mcp-beam/internal/domain"
)

const (
	defaultTimeoutMS      = 2500
	reachabilityWait      = 400 * time.Millisecond
	discoveryPollInterval = 100 * time.Millisecond
)

var isReachableAddress = defaultReachableAddress

type Service struct {
	adapter adapters.Discovery
	loopCtx context.Context
	once    sync.Once
	// warmed closes once the first DLNA and Chromecast scans have both
	// finished. Before then a non-empty cache can still be partial: mDNS
	// answers within a few hundred ms, but SSDP replies take about a second.
	warmed chan struct{}
}

func NewService(adapter adapters.Discovery, loopCtx context.Context) *Service {
	if loopCtx == nil {
		loopCtx = context.Background()
	}

	return &Service{
		adapter: adapter,
		loopCtx: loopCtx,
		warmed:  make(chan struct{}),
	}
}

// Start begins background discovery once per process and returns at once.
// Calling it at server startup lets the first scans finish before the first
// request arrives.
func (s *Service) Start() {
	if s.adapter == nil {
		return
	}
	s.once.Do(func() {
		s.adapter.StartDiscovery(s.loopCtx)
		go func() {
			defer close(s.warmed)
			_ = s.adapter.RefreshDiscovery(s.loopCtx)
		}()
	})
}

// Refresh waits, up to timeoutMS, for the discovery loops to finish fresh
// DLNA and Chromecast scans. Use it before retrying a device lookup that
// missed, so a device that answered slowly gets a chance to appear.
func (s *Service) Refresh(ctx context.Context, timeoutMS int) error {
	if s.adapter == nil {
		return errors.New("discovery adapter is not configured")
	}
	if timeoutMS <= 0 {
		timeoutMS = defaultTimeoutMS
	}
	s.Start()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	return s.adapter.RefreshDiscovery(ctx)
}

func (s *Service) ListLocalHardware(ctx context.Context, timeoutMS int, includeUnreachable bool) ([]domain.Device, error) {
	if s.adapter == nil {
		return nil, errors.New("discovery adapter is not configured")
	}
	if timeoutMS <= 0 {
		timeoutMS = defaultTimeoutMS
	}

	s.Start()

	resultCh := make(chan struct {
		devices []devices.Device
		err     error
	}, 1)

	go func() {
		loaded, err := s.loadAllDevicesUntilTimeout(ctx, timeoutMS)
		resultCh <- struct {
			devices []devices.Device
			err     error
		}{devices: loaded, err: err}
	}()

	timeout := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
	defer timeout.Stop()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timeout.C:
		return []domain.Device{}, nil
	case result := <-resultCh:
		if result.err != nil {
			if errors.Is(result.err, devices.ErrNoDeviceAvailable) {
				return []domain.Device{}, nil
			}
			return nil, result.err
		}

		normalized := normalizeDevices(result.devices)
		if !includeUnreachable {
			normalized = filterReachable(normalized)
		}
		sortDevices(normalized)
		return normalized, nil
	}
}

func (s *Service) loadAllDevicesUntilTimeout(ctx context.Context, timeoutMS int) ([]devices.Device, error) {
	timeout := time.Duration(timeoutMS) * time.Millisecond
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	// Wait for the first full scan, or return a partial cache: the first
	// non-empty result would otherwise be the Chromecasts alone. Stop
	// waiting a little before the deadline so the caller's own timeout does
	// not discard the snapshot.
	warmWait := time.NewTimer(timeout - timeout/10)
	defer warmWait.Stop()
	select {
	case <-s.warmed:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-warmWait.C:
		loaded, err := s.adapter.LoadAllDevices()
		if errors.Is(err, devices.ErrNoDeviceAvailable) {
			return []devices.Device{}, nil
		}
		return loaded, err
	}

	poll := time.NewTicker(discoveryPollInterval)
	defer poll.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		loaded, err := s.adapter.LoadAllDevices()
		if err == nil {
			if len(loaded) > 0 {
				return loaded, nil
			}
		} else if !errors.Is(err, devices.ErrNoDeviceAvailable) {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return []devices.Device{}, nil
		case <-poll.C:
		}
	}
}

func normalizeDevices(discovered []devices.Device) []domain.Device {
	result := make([]domain.Device, 0, len(discovered))
	for _, raw := range discovered {
		protocol := normalizeProtocol(raw.Type)
		address := strings.TrimSpace(raw.Addr)

		result = append(result, domain.Device{
			ID:           stableID(protocol, address),
			Name:         strings.TrimSpace(raw.Name),
			Type:         strings.TrimSpace(raw.Type),
			Address:      address,
			IsAudioOnly:  raw.IsAudioOnly,
			Protocol:     protocol,
			Capabilities: capabilitiesFor(protocol, raw.IsAudioOnly),
		})
	}

	return result
}

func filterReachable(all []domain.Device) []domain.Device {
	filtered := make([]domain.Device, 0, len(all))
	for _, dev := range all {
		if isReachableAddress(dev.Address, reachabilityWait) {
			filtered = append(filtered, dev)
		}
	}
	return filtered
}

func sortDevices(all []domain.Device) {
	sort.Slice(all, func(i, j int) bool {
		if protocolRank(all[i].Protocol) != protocolRank(all[j].Protocol) {
			return protocolRank(all[i].Protocol) < protocolRank(all[j].Protocol)
		}
		nameI, nameJ := strings.ToLower(all[i].Name), strings.ToLower(all[j].Name)
		if nameI != nameJ {
			return nameI < nameJ
		}
		addressI, addressJ := strings.ToLower(all[i].Address), strings.ToLower(all[j].Address)
		if addressI != addressJ {
			return addressI < addressJ
		}
		return all[i].ID < all[j].ID
	})
}

func protocolRank(protocol string) int {
	switch protocol {
	case "dlna":
		return 0
	case "chromecast":
		return 1
	case "airplay":
		return 2
	default:
		return 3
	}
}

func stableID(protocol, address string) string {
	canonical := fmt.Sprintf("%s|%s", protocol, canonicalAddress(address))
	sum := sha1.Sum([]byte(canonical))
	return "dev_" + hex.EncodeToString(sum[:8])
}

func canonicalAddress(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(address))
	}

	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if port == "" {
		if strings.EqualFold(parsed.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}

	path := strings.TrimSpace(strings.ToLower(parsed.EscapedPath()))
	if path == "" {
		path = "/"
	}

	return fmt.Sprintf("%s://%s:%s%s", strings.ToLower(parsed.Scheme), host, port, path)
}

func normalizeProtocol(kind string) string {
	lower := strings.ToLower(strings.TrimSpace(kind))
	if strings.Contains(lower, "chrome") {
		return "chromecast"
	}
	if strings.Contains(lower, "dlna") {
		return "dlna"
	}
	if strings.Contains(lower, "airplay") {
		return "airplay"
	}
	return lower
}

func capabilitiesFor(protocol string, audioOnly bool) domain.Capabilities {
	caps := capabilitiesForProtocol(protocol)
	if protocol == "airplay" && audioOnly {
		caps.SupportsHLSM3U8URL = false
		caps.Limitations = append(caps.Limitations, domain.Limitation{
			Code:    "AIRPLAY_SPEAKER_AUDIO_ONLY",
			Message: "AirPlay speaker: plays audio only; mcp-beam decodes it with ffmpeg. Video files, images and HLS URLs are rejected.",
		})
	}
	return caps
}

func capabilitiesForProtocol(protocol string) domain.Capabilities {
	caps := domain.Capabilities{
		SupportsFileSource: true,
		SupportsURLSource:  true,
		Limitations:        []domain.Limitation{},
	}

	switch protocol {
	case "chromecast":
		caps.SupportsHLSM3U8URL = true
	case "dlna":
		caps.SupportsHLSM3U8URL = false
		caps.Limitations = append(caps.Limitations, domain.Limitation{
			Code:    "HLS_M3U8_URL_UNSUPPORTED",
			Message: "HLS .m3u8 URLs are supported on Chromecast and AirPlay video receivers only.",
		})
	case "airplay":
		caps.SupportsHLSM3U8URL = true
		caps.Limitations = append(caps.Limitations, domain.Limitation{
			Code:    "AIRPLAY_PAIRING_MAY_BE_REQUIRED",
			Message: "Some AirPlay receivers (such as Apple TV) need a one-time PIN pairing: if beam_media returns AIRPLAY_PAIRING_REQUIRED, run pair_airplay. Pairings are shared with go2tv.",
		})
	default:
		caps.SupportsHLSM3U8URL = false
	}

	return caps
}

func defaultReachableAddress(address string, timeout time.Duration) bool {
	parsed, err := url.Parse(address)
	if err != nil {
		return false
	}

	hostPort := parsed.Host
	if hostPort == "" {
		return false
	}
	if parsed.Port() == "" {
		if strings.EqualFold(parsed.Scheme, "https") {
			hostPort = net.JoinHostPort(parsed.Hostname(), "443")
		} else {
			hostPort = net.JoinHostPort(parsed.Hostname(), "80")
		}
	}

	conn, err := net.DialTimeout("tcp", hostPort, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
