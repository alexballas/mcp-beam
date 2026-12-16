package adapters

import (
	"context"

	"go2tv.app/go2tv/v2/airplay"
	"go2tv.app/go2tv/v2/airplaycast"
	"go2tv.app/go2tv/v2/airplaycreds"
	"go2tv.app/go2tv/v2/airplaymedia"
	"go2tv.app/go2tv/v2/castprotocol"
	"go2tv.app/go2tv/v2/devices"
	"go2tv.app/go2tv/v2/soapcalls"
)

// Discovery provides LAN hardware discovery primitives.
type Discovery interface {
	StartDiscovery(ctx context.Context)
	LoadAllDevices() ([]devices.Device, error)
	// RefreshDiscovery waits for the running discovery loops to finish their
	// next DLNA and Chromecast scans, so the cache reflects both protocols.
	RefreshDiscovery(ctx context.Context) error
}

// CastClient represents a controllable Chromecast session.
type CastClient interface {
	ConnectContext(context.Context) error
	LoadMediaContext(context.Context, castprotocol.LoadRequest) error
	LoadMediaOnExisting(castprotocol.LoadRequest) error
	ForceClose() error
	Play() error
	Pause() error
	Seek(seconds int) error
	Stop() error
	GetStatus() (*castprotocol.CastStatus, error)
	Close(stopMedia bool) error
}

// CastFactory creates CastClient instances.
type CastFactory interface {
	NewCastClient(deviceAddr string) (CastClient, error)
}

// DLNAPayload represents a DLNA control channel.
type DLNAPayload interface {
	// Control and query calls take a context so cancellation aborts the
	// renderer request itself instead of abandoning it in the background.
	SendtoTVContext(context.Context, string) error
	StopPlaybackContext(context.Context) error
	SeekSoapCallContext(ctx context.Context, reltime string) error
	GetTransportInfoContext(context.Context) ([]string, error)
	GetPositionInfoContext(context.Context) ([]string, error)
	ListenAddress() string
	SetContext(ctx context.Context)
	MediaURL() string
	RawPayload() *soapcalls.TVPayload
}

// DLNAFactory creates DLNA payload/controller instances.
type DLNAFactory interface {
	NewTVPayload(o *soapcalls.Options) (DLNAPayload, error)
}

// AirPlayClient is a controllable AirPlay receiver (*airplaycast.Client).
// Load, the controls and Stop are serialised; GetStatus, ItemID,
// IsConnected and ForceClose never wait for them.
type AirPlayClient interface {
	Connect(context.Context) error
	Load(context.Context, airplaycast.LoadRequest) error
	Play(context.Context) error
	Pause(context.Context) error
	Seek(ctx context.Context, seconds int) error
	Stop() error
	GetStatus(context.Context) (airplaycast.Status, error)
	ItemID() uint64
	IsConnected() bool
	ForceClose() error
	Close() error
}

// AirPlay provides go2tv's AirPlay stack: receiver lookup, clients, pairing
// and media preparation. Prepared media is registered on an
// httphandlers.HTTPserver the caller owns.
type AirPlay interface {
	// Receiver is what discovery knows of the receiver at an http address.
	Receiver(addr string) (airplay.ReceiverInfo, bool)
	NewClient(airplaycast.Config) AirPlayClient
	Pair(context.Context, airplaycast.PairConfig) (airplaycreds.Record, error)
	Prepare(context.Context, airplaymedia.Request) (*airplaymedia.Prepared, error)
	// Store holds pairing credentials shared with go2tv; nil when the
	// config directory is unavailable.
	Store() airplaycreds.Store
}
