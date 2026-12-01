package kvm

import (
	"bytes"
	"net"
	"slices"
	"testing"
)

func TestDirectedBroadcastV4AndTargets(t *testing.T) {
	_, cidr, err := net.ParseCIDR("192.168.1.141/24")
	if err != nil {
		t.Fatal(err)
	}
	if got := directedBroadcastV4(cidr).String(); got != "192.168.1.255" {
		t.Fatalf("directedBroadcastV4(/24) = %q, want 192.168.1.255", got)
	}
	_, cidr20, _ := net.ParseCIDR("10.81.17.5/20")
	if got := directedBroadcastV4(cidr20).String(); got != "10.81.31.255" {
		t.Fatalf("directedBroadcastV4(/20) = %q, want 10.81.31.255", got)
	}

	custom, err := wolBroadcastTargets("192.168.50.255")
	if err != nil || !slices.Equal(custom, []string{"192.168.50.255"}) {
		t.Fatalf("custom targets = %v, %v", custom, err)
	}
	if _, err := wolBroadcastTargets("not-an-ip"); err == nil {
		t.Fatal("accepted invalid broadcast IP")
	}

	defaults, err := wolBroadcastTargets("")
	if err != nil || !slices.Contains(defaults, "255.255.255.255") {
		t.Fatalf("default targets = %v, %v", defaults, err)
	}

	mac, _ := net.ParseMAC("aa:bb:cc:dd:ee:ff")
	pkt := createMagicPacket(mac)
	if len(pkt) != 102 {
		t.Fatalf("magic packet len = %d, want 102", len(pkt))
	}
	if !bytes.Equal(pkt[:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}) {
		t.Fatal("magic packet missing 6x 0xFF header")
	}
	for i := range 16 {
		if !bytes.Equal(pkt[6+i*6:6+(i+1)*6], mac) {
			t.Fatalf("magic packet MAC mismatch at repeat %d", i)
		}
	}
}
