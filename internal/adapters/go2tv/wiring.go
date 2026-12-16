package go2tv

import (
	"context"
	"sync"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/airplaycast"
	"go2tv.app/go2tv/v2/airplaycreds"
	"go2tv.app/go2tv/v2/airplaymedia"
	"go2tv.app/go2tv/v2/castprotocol"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/soapcalls"
	"go2tv.app/mcp-beam/internal/adapters"
)

// Bundle wires all external go2tv-backed adapters in one place.
type Bundle struct {
	Discovery   adapters.Discovery
	CastFactory adapters.CastFactory
	DLNAFactory adapters.DLNAFactory
	AirPlay     adapters.AirPlay
}

func NewBundle() Bundle {
	return Bundle{
		Discovery:   DiscoveryAdapter{},
		CastFactory: CastFactory{},
		DLNAFactory: DLNAFactory{},
		AirPlay:     &AirPlayAdapter{},
	}
}

// ConfigureDiscovery sets go2tv's process-wide SSDP policy; call it before
// discovery starts. By default go2tv only fetches DLNA descriptions from
// private addresses that match the reply's UDP source. relaxed also lists
// devices behind SSDP relays, with several addresses or on public-IP
// networks, at the cost of letting any LAN host make discovery contact other
// addresses. onHidden, when non-nil, receives how many description URLs a
// strict scan hid; go2tv rate-limits it.
func ConfigureDiscovery(relaxed bool, onHidden func(n int)) {
	devices.SetRelaxedDiscovery(relaxed)
	devices.SetHiddenNoticeFunc(onHidden)
}

type DiscoveryAdapter struct{}

func (DiscoveryAdapter) StartDiscovery(ctx context.Context) {
	devices.StartDiscovery(ctx)
}

func (DiscoveryAdapter) LoadAllDevices() ([]devices.Device, error) {
	return devices.LoadAllDevices()
}

func (DiscoveryAdapter) RefreshDiscovery(ctx context.Context) error {
	return devices.RefreshDiscovery(ctx)
}

type CastFactory struct{}

func (CastFactory) NewCastClient(deviceAddr string) (adapters.CastClient, error) {
	client, err := castprotocol.NewCastClient(deviceAddr)
	if err != nil {
		return nil, err
	}

	return &CastClientAdapter{client: client}, nil
}

type CastClientAdapter struct {
	client *castprotocol.CastClient
}

func (c *CastClientAdapter) ConnectContext(ctx context.Context) error {
	return c.client.ConnectContext(ctx)
}

func (c *CastClientAdapter) LoadMediaContext(ctx context.Context, req castprotocol.LoadRequest) error {
	return c.client.LoadMediaContext(ctx, req)
}

func (c *CastClientAdapter) LoadMediaOnExisting(req castprotocol.LoadRequest) error {
	return c.client.LoadMediaOnExisting(req)
}

func (c *CastClientAdapter) ForceClose() error {
	return c.client.ForceClose()
}

func (c *CastClientAdapter) Play() error {
	return c.client.Play()
}

func (c *CastClientAdapter) Pause() error {
	return c.client.Pause()
}

func (c *CastClientAdapter) Seek(seconds int) error {
	return c.client.Seek(seconds)
}

func (c *CastClientAdapter) Stop() error {
	return c.client.Stop()
}

func (c *CastClientAdapter) GetStatus() (*castprotocol.CastStatus, error) {
	return c.client.GetStatus()
}

func (c *CastClientAdapter) Close(stopMedia bool) error {
	return c.client.Close(stopMedia)
}

type DLNAFactory struct{}

func (DLNAFactory) NewTVPayload(o *soapcalls.Options) (adapters.DLNAPayload, error) {
	payload, err := soapcalls.NewTVPayload(o)
	if err != nil {
		return nil, err
	}

	return &DLNAPayloadAdapter{payload: payload}, nil
}

type DLNAPayloadAdapter struct {
	payload *soapcalls.TVPayload
}

func (d *DLNAPayloadAdapter) SendtoTVContext(ctx context.Context, action string) error {
	return d.payload.SendtoTVContext(ctx, action)
}

// StopPlaybackContext sends a bare AVTransport Stop without subscription cleanup.
func (d *DLNAPayloadAdapter) StopPlaybackContext(ctx context.Context) error {
	return d.payload.PlayPauseStopSoapCallContext(ctx, "Stop")
}

func (d *DLNAPayloadAdapter) SeekSoapCallContext(ctx context.Context, reltime string) error {
	return d.payload.SeekSoapCallContext(ctx, reltime)
}

func (d *DLNAPayloadAdapter) GetTransportInfoContext(ctx context.Context) ([]string, error) {
	return d.payload.GetTransportInfoContext(ctx)
}

// GetPositionInfoContext returns {TrackDuration, RelTime}, matching GetPositionInfo.
func (d *DLNAPayloadAdapter) GetPositionInfoContext(ctx context.Context) ([]string, error) {
	info, err := d.payload.GetPositionInfoContext(ctx)
	if err != nil {
		return nil, err
	}
	return []string{info.TrackDuration, info.RelTime}, nil
}

func (d *DLNAPayloadAdapter) ListenAddress() string {
	return d.payload.ListenAddress()
}

func (d *DLNAPayloadAdapter) SetContext(ctx context.Context) {
	d.payload.SetContext(ctx)
}

func (d *DLNAPayloadAdapter) MediaURL() string {
	return d.payload.MediaURL
}

func (d *DLNAPayloadAdapter) RawPayload() *soapcalls.TVPayload {
	return d.payload
}

// AirPlayAdapter serves AirPlay through go2tv's airplaycast and airplaymedia
// packages. Pairings live in go2tv's credential file, so a receiver paired
// in go2tv (GUI, CLI or server mode) also works here, and the reverse.
type AirPlayAdapter struct {
	storeOnce sync.Once
	store     airplaycreds.Store
}

func (*AirPlayAdapter) Receiver(addr string) (airplay.ReceiverInfo, bool) {
	return devices.AirPlayReceiver(addr)
}

func (*AirPlayAdapter) NewClient(cfg airplaycast.Config) adapters.AirPlayClient {
	return airplaycast.New(cfg)
}

func (*AirPlayAdapter) Pair(ctx context.Context, cfg airplaycast.PairConfig) (airplaycreds.Record, error) {
	return airplaycast.Pair(ctx, cfg)
}

func (*AirPlayAdapter) Prepare(ctx context.Context, req airplaymedia.Request) (*airplaymedia.Prepared, error) {
	return airplaymedia.Prepare(ctx, req)
}

func (a *AirPlayAdapter) Store() airplaycreds.Store {
	a.storeOnce.Do(func() {
		path, err := airplaycreds.DefaultPath()
		if err != nil {
			return
		}
		a.store = airplaycreds.NewFileStore(path)
	})
	return a.store
}

var (
	_ adapters.AirPlay       = (*AirPlayAdapter)(nil)
	_ adapters.AirPlayClient = (*airplaycast.Client)(nil)
	_ adapters.Discovery     = DiscoveryAdapter{}
	_ adapters.CastFactory   = CastFactory{}
	_ adapters.DLNAFactory   = DLNAFactory{}
)
