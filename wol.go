package kvm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	wolPackets = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "jetkvm_wol_sent_packets_total",
			Help: "Total number of Wake-on-LAN magic packets sent.",
		},
	)
	wolErrors = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "jetkvm_wol_sent_packet_errors_total",
			Help: "Total number of Wake-on-LAN magic packets errors.",
		},
	)
)

// directedBroadcastV4 computes the IPv4 directed broadcast address for an interface subnet.
func directedBroadcastV4(n *net.IPNet) net.IP {
	if n == nil {
		return nil
	}
	ip := n.IP.To4()
	if ip == nil || len(n.Mask) != net.IPv4len {
		return nil
	}
	bcast := make(net.IP, net.IPv4len)
	for i := range net.IPv4len {
		bcast[i] = ip[i] | ^n.Mask[i]
	}
	return bcast
}

type wolRoute struct {
	localIP net.IP
	target  string
}

func wolBroadcastRoutes(broadcastIP string) ([]wolRoute, error) {
	if broadcastIP != "" {
		if ip := net.ParseIP(broadcastIP); ip == nil || ip.To4() == nil {
			return nil, fmt.Errorf("invalid IP: %s", broadcastIP)
		}
		return []wolRoute{{target: broadcastIP}}, nil
	}

	seen := map[string]struct{}{}
	var routes []wolRoute
	add := func(localIP net.IP, addr string) {
		key := addr
		if localIP != nil {
			key = localIP.String() + "->" + addr
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		routes = append(routes, wolRoute{localIP: localIP, target: addr})
	}

	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagBroadcast == 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				src := ipNet.IP.To4()
				if src == nil {
					continue
				}
				if bcast := directedBroadcastV4(ipNet); bcast != nil {
					add(src, bcast.String())
				}
			}
		}
	}
	add(nil, "255.255.255.255")
	return routes, nil
}

func wolBroadcastTargets(broadcastIP string) ([]string, error) {
	routes, err := wolBroadcastRoutes(broadcastIP)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	targets := make([]string, 0, len(routes))
	for _, r := range routes {
		if _, ok := seen[r.target]; ok {
			continue
		}
		seen[r.target] = struct{}{}
		targets = append(targets, r.target)
	}
	return targets, nil
}

// SendWOLMagicPacket sends a Wake-on-LAN magic packet to the specified MAC address.
// broadcastIP optionally overrides the default broadcast targets.
func rpcSendWOLMagicPacket(macAddress string, broadcastIP string) error {
	// Parse the MAC address
	mac, err := net.ParseMAC(macAddress)
	if err != nil {
		wolErrors.Inc()
		return ErrorfL(wolLogger, "invalid MAC address", err)
	}

	routes, err := wolBroadcastRoutes(broadcastIP)
	if err != nil {
		wolErrors.Inc()
		return ErrorfL(wolLogger, "invalid broadcast IP address", err)
	}

	// Create the magic packet
	packet := createMagicPacket(mac)

	var lastErr error
	sent := 0
	for _, route := range routes {
		dstAddr, err := net.ResolveUDPAddr("udp4", route.target+":9")
		if err != nil {
			lastErr = err
			continue
		}
		var localAddr *net.UDPAddr
		if route.localIP != nil {
			localAddr = &net.UDPAddr{IP: route.localIP}
		}
		conn, err := net.DialUDP("udp4", localAddr, dstAddr)
		if err != nil {
			lastErr = err
			continue
		}
		_, writeErr := conn.Write(packet)
		_ = conn.Close()
		if writeErr != nil {
			lastErr = writeErr
			continue
		}
		sent++
	}
	if sent == 0 {
		wolErrors.Inc()
		return ErrorfL(wolLogger, "failed to send WOL packet", lastErr)
	}

	wolLogger.Info().Str("mac", macAddress).Int("targets", sent).Msg("WOL packet sent")
	wolPackets.Inc()

	return nil
}

// createMagicPacket creates a Wake-on-LAN magic packet
func createMagicPacket(mac net.HardwareAddr) []byte {
	var buf bytes.Buffer

	// Write 6 bytes of 0xFF
	buf.Write(bytes.Repeat([]byte{0xFF}, 6))

	// Write the target MAC address 16 times
	for range 16 {
		_ = binary.Write(&buf, binary.BigEndian, mac)
	}

	return buf.Bytes()
}
