package adminaccess

import (
	"errors"
	"net/netip"
	"slices"
	"testing"
)

func TestGlobalNetworks(t *testing.T) {
	if got, err := GlobalNetworksInput(nil); err != nil || len(got) != 0 {
		t.Fatal("empty global allowlist must remove the ceiling", got, err)
	}
	for _, values := range [][]string{{"0.0.0.0/0"}, {"::/0"}, {"bad"}, make([]string, MaxNetworks+1)} {
		if _, err := GlobalNetworksInput(values); err == nil {
			t.Fatal("accepted invalid global allowlist", values)
		}
	}
	global, err := GlobalNetworksInput([]string{"10.0.0.0/8", " 192.0.2.7 ", "10.0.0.0/8"})
	if err != nil || !slices.Equal(global, []string{"10.0.0.0/8", "192.0.2.7/32"}) {
		t.Fatal("global allowlist not canonical", global, err)
	}
	if !AllowedGlobally(nil, netip.MustParseAddr("203.0.113.1")) {
		t.Fatal("empty global allowlist denied a request")
	}
	if !AllowedGlobally(global, netip.MustParseAddr("10.1.2.3")) || AllowedGlobally(global, netip.MustParseAddr("192.0.2.8")) {
		t.Fatal("global allowlist membership")
	}
	if err := WithinGlobal([]string{"10.1.0.0/16", "192.0.2.7/32"}, global); err != nil {
		t.Fatal(err)
	}
	if err := WithinGlobal([]string{"10.1.0.0/16", "192.0.2.0/24"}, global); !errors.Is(err, ErrInput) {
		t.Fatal("issued a network outside the global allowlist", err)
	}
	if err := WithinGlobal([]string{"203.0.113.0/24"}, nil); err != nil {
		t.Fatal("empty global allowlist restricted issuance", err)
	}
	if got := OutsideGlobal([]string{"10.1.0.0/16", "198.51.100.0/24"}, global); !slices.Equal(got, []string{"198.51.100.0/24"}) {
		t.Fatal("outside networks", got)
	}
}
