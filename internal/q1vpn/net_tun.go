package q1vpn

import (
	"fmt"
	"net/netip"
	"os"
	"sync"
	"syscall"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const (
	batchedNetTUNBatchSize = 32
	batchedNetTUNQueueSize = 256
)

// batchedNetTUN replaces wireguard-go's default netstack TUN (which uses an
// unbuffered channel and BatchSize()==1) with a buffered queue and 32-packet
// Read batching so single-core RV1106 encrypts and sendmmsg-flushes multi-packet
// video frames in batches without blocking gVisor on every RTP datagram.
type batchedNetTUN struct {
	ep             *channel.Endpoint
	stack          *stack.Stack
	events         chan tun.Event
	notifyHandle   *channel.NotificationHandle
	incomingPacket chan *buffer.View
	closed         chan struct{}
	closeOnce      sync.Once
	mtu            int
}

func createBatchedNetTUN(localAddresses []netip.Addr, mtu int) (tun.Device, *batchedNetTUN, error) {
	opts := stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol6, icmp.NewProtocol4},
		HandleLocal:        true,
	}
	dev := &batchedNetTUN{
		ep:             channel.New(1024, uint32(mtu), ""),
		stack:          stack.New(opts),
		events:         make(chan tun.Event, 10),
		incomingPacket: make(chan *buffer.View, batchedNetTUNQueueSize),
		closed:         make(chan struct{}),
		mtu:            mtu,
	}
	sackEnabledOpt := tcpip.TCPSACKEnabled(true)
	if tcpipErr := dev.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &sackEnabledOpt); tcpipErr != nil {
		return nil, nil, fmt.Errorf("could not enable TCP SACK: %v", tcpipErr)
	}
	dev.notifyHandle = dev.ep.AddNotify(dev)
	if tcpipErr := dev.stack.CreateNIC(1, dev.ep); tcpipErr != nil {
		return nil, nil, fmt.Errorf("CreateNIC: %v", tcpipErr)
	}
	var hasV4, hasV6 bool
	for _, ip := range localAddresses {
		var protoNumber tcpip.NetworkProtocolNumber
		if ip.Is4() {
			protoNumber = ipv4.ProtocolNumber
			hasV4 = true
		} else if ip.Is6() {
			protoNumber = ipv6.ProtocolNumber
			hasV6 = true
		} else {
			continue
		}
		protoAddr := tcpip.ProtocolAddress{
			Protocol:          protoNumber,
			AddressWithPrefix: tcpip.AddrFromSlice(ip.AsSlice()).WithPrefix(),
		}
		if tcpipErr := dev.stack.AddProtocolAddress(1, protoAddr, stack.AddressProperties{}); tcpipErr != nil {
			return nil, nil, fmt.Errorf("AddProtocolAddress(%v): %v", ip, tcpipErr)
		}
	}
	if hasV4 {
		dev.stack.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: 1})
	}
	if hasV6 {
		dev.stack.AddRoute(tcpip.Route{Destination: header.IPv6EmptySubnet, NIC: 1})
	}

	dev.events <- tun.EventUp
	return dev, dev, nil
}

func (t *batchedNetTUN) Name() (string, error) { return "go", nil }
func (t *batchedNetTUN) File() *os.File        { return nil }
func (t *batchedNetTUN) Events() <-chan tun.Event {
	return t.events
}
func (t *batchedNetTUN) MTU() (int, error) { return t.mtu, nil }
func (t *batchedNetTUN) BatchSize() int    { return batchedNetTUNBatchSize }

func readBufferView(v *buffer.View, dst []byte) (int, error) {
	n, err := v.Read(dst)
	v.Release()
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (t *batchedNetTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	if len(bufs) == 0 {
		return 0, nil
	}
	var view *buffer.View
	select {
	case <-t.closed:
		return 0, os.ErrClosed
	case view = <-t.incomingPacket:
	}

	n, err := readBufferView(view, bufs[0][offset:])
	if err != nil {
		return 0, err
	}
	sizes[0] = n
	count := 1

	for count < len(bufs) {
		select {
		case v := <-t.incomingPacket:
			m, err := readBufferView(v, bufs[count][offset:])
			if err != nil {
				return count, nil
			}
			sizes[count] = m
			count++
		default:
			return count, nil
		}
	}
	return count, nil
}

func (t *batchedNetTUN) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		packet := b[offset:]
		if len(packet) == 0 {
			continue
		}
		pkb := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(packet)})
		switch packet[0] >> 4 {
		case 4:
			t.ep.InjectInbound(header.IPv4ProtocolNumber, pkb)
		case 6:
			t.ep.InjectInbound(header.IPv6ProtocolNumber, pkb)
		default:
			pkb.DecRef()
			return 0, syscall.EAFNOSUPPORT
		}
	}
	return len(bufs), nil
}

func (t *batchedNetTUN) WriteNotify() {
	for {
		pkt := t.ep.Read()
		if pkt == nil {
			return
		}
		view := pkt.ToView()
		pkt.DecRef()
		select {
		case <-t.closed:
			view.Release()
			return
		case t.incomingPacket <- view:
		default:
			// Never block gVisor's link endpoint under sustained WAN congestion:
			// evict one stale queued packet to keep latency bounded.
			select {
			case old := <-t.incomingPacket:
				old.Release()
			default:
			}
			select {
			case t.incomingPacket <- view:
			default:
				view.Release()
			}
		}
	}
}

func (t *batchedNetTUN) Close() error {
	t.closeOnce.Do(func() {
		close(t.closed)
		t.stack.RemoveNIC(1)
		t.stack.Close()
		t.ep.RemoveNotify(t.notifyHandle)
		t.ep.Close()
		close(t.events)
		for {
			select {
			case v := <-t.incomingPacket:
				v.Release()
			default:
				return
			}
		}
	})
	return nil
}

func convertToFullAddr(endpoint netip.AddrPort) (tcpip.FullAddress, tcpip.NetworkProtocolNumber) {
	var protoNumber tcpip.NetworkProtocolNumber
	if endpoint.Addr().Is4() {
		protoNumber = ipv4.ProtocolNumber
	} else {
		protoNumber = ipv6.ProtocolNumber
	}
	return tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(endpoint.Addr().AsSlice()),
		Port: endpoint.Port(),
	}, protoNumber
}

func (t *batchedNetTUN) ListenTCPAddrPort(addr netip.AddrPort) (*gonet.TCPListener, error) {
	fa, pn := convertToFullAddr(addr)
	return gonet.ListenTCP(t.stack, fa, pn)
}

func (t *batchedNetTUN) ListenUDPAddrPort(laddr netip.AddrPort) (*gonet.UDPConn, error) {
	var lfa *tcpip.FullAddress
	var pn tcpip.NetworkProtocolNumber
	if laddr.IsValid() || laddr.Port() > 0 {
		addr, proto := convertToFullAddr(laddr)
		lfa = &addr
		pn = proto
	}
	return gonet.DialUDP(t.stack, lfa, nil, pn)
}
