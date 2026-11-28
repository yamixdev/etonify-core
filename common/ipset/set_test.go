package ipset

import (
	"net/netip"
	"testing"
)

func TestContainsInvalidAddress(t *testing.T) {
	var set Set
	if set.Contains(netip.Addr{}) {
		t.Fatal("an invalid address must not match an IP set")
	}
}
