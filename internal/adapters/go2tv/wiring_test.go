package go2tv

import (
	"testing"

	"go2tv.app/go2tv/v2/devices"
)

func TestConfigureDiscoverySetsRelaxedPolicy(t *testing.T) {
	t.Cleanup(func() { ConfigureDiscovery(false, nil) })

	ConfigureDiscovery(true, func(int) {})
	if !devices.RelaxedDiscovery() {
		t.Fatal("relaxed discovery = false, want true")
	}

	ConfigureDiscovery(false, nil)
	if devices.RelaxedDiscovery() {
		t.Fatal("relaxed discovery = true, want false")
	}
}
