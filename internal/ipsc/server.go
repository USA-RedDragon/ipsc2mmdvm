package ipsc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ipscpkt "github.com/USA-RedDragon/dmrgo/v2/transport/ipsc"
	"github.com/USA-RedDragon/dmrgo/v2/transport/ipsc/ipscauth"
	"github.com/USA-RedDragon/dmrgo/v2/transport/ipsc/ipscsession"
	"github.com/USA-RedDragon/ipsc2mmdvm/internal/config"
	"github.com/USA-RedDragon/ipsc2mmdvm/internal/metrics"
	"github.com/vishvananda/netlink"
)

// IPSCServer is the IPSC master that the repeaters register with. A
// ipscsession.Master runs the registration, keepalives, peer list, expiry and
// authentication; the server does the IO, the metrics and the pacing.
type IPSCServer struct {
	cfg     *config.Config
	metrics *metrics.Metrics
	udp     *net.UDPConn

	mu       sync.Mutex
	master   *ipscsession.Master
	out      []ipscsession.Output
	epoch    time.Time
	lastSend map[uint32]time.Time
	wake     chan struct{}
	pace     time.Duration
	newTimer func(time.Duration) *time.Timer
	armTimer func(time.Duration) *time.Timer
	now      func() time.Time

	burstHandler func(packetType byte, data []byte, addr *net.UDPAddr)
	bursts       chan burst
	splits       *CallSplits

	lifeMu   sync.Mutex
	wg       sync.WaitGroup
	stopped  atomic.Bool
	stopOnce sync.Once
	done     chan struct{}
}

type burst struct {
	packetType byte
	data       []byte
	addr       *net.UDPAddr
}

// burstQueueSize bounds the user packets waiting for the burst handler, so a
// stalled MMDVM side drops voice instead of blocking keepalive replies.
const burstQueueSize = 256

// ErrServerStopped is the error of Start after Stop.
var ErrServerStopped = errors.New("server stopped")

const (
	maxPeers = 64
	// defaultPace is the minimum gap between user packets sent to one peer.
	// Two busy timeslots need one packet every 30 ms plus repeated voice
	// headers, so the pace must stay well under 30 ms or a queue builds.
	defaultPace = 15 * time.Millisecond
)

// NewIPSCServer returns a server for cfg that reports to m, which may be nil.
func NewIPSCServer(cfg *config.Config, m *metrics.Metrics) *IPSCServer {
	mc := ipscsession.MasterConfig{MaxPeers: maxPeers}
	if len(cfg.MMDVM) > 0 {
		mc.ID = cfg.MMDVM[0].ID
	}
	if cfg.IPSC.Auth.Enabled {
		k, err := ipscauth.ParseKey(cfg.IPSC.Auth.Key)
		if err != nil {
			slog.Error("failed to parse the IPSC auth key", "error", err)
		}
		mc.Auth, mc.Key = true, k
	}
	master, err := ipscsession.NewMaster(&mc)
	if err != nil {
		slog.Error("cannot make the IPSC master", "error", err)
	}
	s := &IPSCServer{
		cfg:      cfg,
		metrics:  m,
		master:   master,
		epoch:    time.Now(),
		lastSend: map[uint32]time.Time{},
		wake:     make(chan struct{}, 1),
		pace:     defaultPace,
		newTimer: time.NewTimer,
		armTimer: time.NewTimer,
		now:      time.Now,
		bursts:   make(chan burst, burstQueueSize),
		splits:   NewCallSplits(),
		done:     make(chan struct{}),
	}
	if master != nil {
		s.out = make([]ipscsession.Output, 0, master.MaxOutputs())
	}
	return s
}

// Start configures the interface and starts serving. It returns
// ErrServerStopped once Stop has been called.
func (s *IPSCServer) Start() error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.stopped.Load() {
		return ErrServerStopped
	}
	if s.master == nil {
		return errors.New("IPSC master is not configured")
	}

	if err := s.netlink(); err != nil {
		return fmt.Errorf("error configuring network: %w", err)
	}

	var err error
	s.udp, err = net.ListenUDP("udp", &net.UDPAddr{
		IP:   net.ParseIP(s.cfg.IPSC.IP),
		Port: int(s.cfg.IPSC.Port),
	})

	if err != nil {
		return fmt.Errorf("error starting UDP listener: %w", err)
	}

	s.wg.Add(2)
	go s.handler()
	go s.maintenance()

	return nil
}

// Stop de-registers from every peer, closes the socket and waits for the
// goroutines of the server.
func (s *IPSCServer) Stop() {
	s.stopOnce.Do(func() {
		slog.Info("Stopping IPSC server")
		s.lifeMu.Lock()
		defer s.lifeMu.Unlock()
		s.stopped.Store(true)
		close(s.done)
		if s.udp != nil {
			s.deRegisterSelf()
			if err := s.udp.Close(); err != nil {
				slog.Error("error closing UDP listener", "error", err)
			}
		}
	})
	s.wg.Wait()
}

func (s *IPSCServer) netlink() error {
	link, err := netlink.LinkByName(s.cfg.IPSC.Interface)
	if err != nil {
		return fmt.Errorf("cannot find interface %s: %w", s.cfg.IPSC.Interface, err)
	}

	existingAddrs, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("cannot list addresses on interface %s: %w", s.cfg.IPSC.Interface, err)
	}
	for i := range existingAddrs {
		if err := netlink.AddrDel(link, &existingAddrs[i]); err != nil {
			return fmt.Errorf("cannot remove address %s from interface %s: %w", existingAddrs[i].IPNet, s.cfg.IPSC.Interface, err)
		}
	}

	if err := netlink.AddrReplace(link, &netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP(s.cfg.IPSC.IP), Mask: net.CIDRMask(s.cfg.IPSC.SubnetMask, 32)}}); err != nil {
		return fmt.Errorf("cannot add IP address to interface %s: %w", s.cfg.IPSC.Interface, err)
	}

	if link.Attrs().Flags&net.FlagUp == 0 {
		if err := netlink.LinkSetUp(link); err != nil {
			return fmt.Errorf("cannot set interface up %s: %w", s.cfg.IPSC.Interface, err)
		}
	}

	return nil
}

func (s *IPSCServer) handler() {
	defer s.wg.Done()

	quit := make(chan struct{})
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		s.burstWorker(quit)
	}()
	defer func() {
		close(quit)
		<-workerDone
	}()

	buf := make([]byte, ipscsession.MaxPacket+1)
	for {
		n, addr, err := s.udp.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if s.metrics != nil {
				s.metrics.IPSCUDPErrors.WithLabelValues("read").Inc()
			}
			slog.Warn("error reading from UDP", "error", err)
			continue
		}
		s.handlePacket(buf[:n], addr)
	}
}

func (s *IPSCServer) burstWorker(quit <-chan struct{}) {
	for {
		select {
		case <-quit:
			return
		case b := <-s.bursts:
			if s.burstHandler == nil {
				continue
			}
			op, data, ok := s.splits.Repair(b.packetType, b.data)
			if !ok {
				slog.Debug("dropped IPSC packet", "peer", b.addr, "opcode", ipscpkt.Opcode(b.packetType), "reason", "xpr_split")
				s.countDropped("xpr_split")
				continue
			}
			s.burstHandler(op, data, b.addr)
		}
	}
}

func (s *IPSCServer) clock() time.Duration {
	return s.now().Sub(s.epoch)
}

func (s *IPSCServer) handlePacket(data []byte, addr *net.UDPAddr) {
	from, ok := addrOf(addr)
	if !ok || len(data) == 0 {
		slog.Debug("dropped IPSC packet", "peer", addr, "length", len(data))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.master == nil {
		return
	}
	s.out = s.master.Packet(s.clock(), from, data, nil, s.out[:0])
	if len(s.out) == 0 || s.out[0].Kind != ipscsession.OutputDropped || s.out[0].Reason != ipscsession.ReasonAuth {
		s.countReceived(ipscpkt.Opcode(data[0]))
	}
	s.actLocked(ipscpkt.Opcode(data[0]))
}

func (s *IPSCServer) actLocked(op ipscpkt.Opcode) {
	changed := false
	for i := range s.out {
		o := &s.out[i]
		switch o.Kind {
		case ipscsession.OutputSend:
			s.writeLocked(o.Packet, udpAddr(o.Addr))
		case ipscsession.OutputUp:
			changed = true
			slog.Info("IPSC peer registered", "peerID", o.ID, "peer", udpAddr(o.Addr), "opcode", op)
			select {
			case s.wake <- struct{}{}:
			default:
			}
		case ipscsession.OutputDown:
			changed = true
			delete(s.lastSend, o.ID)
			slog.Warn("IPSC peer de-registered", "peerID", o.ID, "peer", udpAddr(o.Addr), "reason", o.Reason)
		case ipscsession.OutputData:
			s.dataLocked(o)
		case ipscsession.OutputDropped:
			s.droppedLocked(o, op)
		case ipscsession.OutputPeers:
		}
	}
	if changed && s.metrics != nil {
		s.metrics.IPSCPeersRegistered.Set(float64(s.master.Peers()))
	}
}

func (s *IPSCServer) droppedLocked(o *ipscsession.Output, op ipscpkt.Opcode) {
	slog.Debug("dropped IPSC packet", "peer", udpAddr(o.Addr), "peerID", o.ID, "opcode", op, "reason", o.Reason)
	if s.metrics == nil {
		return
	}
	s.metrics.IPSCPacketsDropped.WithLabelValues(strings.ToLower(o.Reason.String())).Inc()
	if o.Reason == ipscsession.ReasonAuth {
		s.metrics.IPSCAuthFailures.Inc()
	}
}

func (s *IPSCServer) dataLocked(o *ipscsession.Output) {
	op := ipscpkt.Opcode(o.Packet[0])
	switch op { //nolint:exhaustive // the other packets are not bridged
	case ipscpkt.OpGroupVoice, ipscpkt.OpPrivateVoice, ipscpkt.OpGroupData, ipscpkt.OpPrivateData:
	default:
		slog.Debug("IPSC packet not bridged", "peerID", o.ID, "opcode", op, "length", len(o.Packet))
		return
	}
	if s.burstHandler == nil {
		return
	}
	addr := udpAddr(o.Addr)
	select {
	case s.bursts <- burst{packetType: byte(op), data: append([]byte(nil), o.Packet...), addr: addr}:
	default:
		slog.Warn("IPSC burst queue full, dropping packet", "peer", addr, "peerID", o.ID)
	}
}

func (s *IPSCServer) countDropped(reason string) {
	if s.metrics != nil {
		s.metrics.IPSCPacketsDropped.WithLabelValues(reason).Inc()
	}
}

func (s *IPSCServer) countReceived(op ipscpkt.Opcode) {
	if s.metrics == nil {
		return
	}
	name := "other"
	switch op { //nolint:exhaustive // other opcodes are counted as other
	case ipscpkt.OpGroupVoice:
		name = "group_voice"
	case ipscpkt.OpPrivateVoice:
		name = "private_voice"
	case ipscpkt.OpGroupData:
		name = "group_data"
	case ipscpkt.OpPrivateData:
		name = "private_data"
	case ipscpkt.OpWakeup:
		name = "wake_up"
	case ipscpkt.OpRegisterRequest:
		name = "register"
	case ipscpkt.OpAliveRequest:
		name = "alive"
	case ipscpkt.OpPeerListRequest:
		name = "peer_list"
	case ipscpkt.OpDeregisterRequest:
		name = "de_register"
	case ipscpkt.OpStatus:
		name = "repeater_status"
	case ipscpkt.OpRegisterReply, ipscpkt.OpPeerListReply, ipscpkt.OpAliveReply, ipscpkt.OpDeregisterReply:
		return
	}
	s.metrics.IPSCPacketsReceived.WithLabelValues(name).Inc()
}

// SetBurstHandler sets the function that gets each user packet of a
// registered peer, without its authentication trailer. Call it before Start.
func (s *IPSCServer) SetBurstHandler(handler func(packetType byte, data []byte, addr *net.UDPAddr)) {
	s.burstHandler = handler
}

func (s *IPSCServer) maintenance() {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		at, ok := s.master.Deadline()
		wait := time.Hour
		if ok {
			wait = max(at-s.clock(), 0)
		}
		s.mu.Unlock()
		timer := s.armTimer(wait)
		select {
		case <-s.done:
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
			s.tick()
		}
	}
}

func (s *IPSCServer) tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out = s.master.Tick(s.clock(), s.out[:0])
	s.actLocked(0)
}

func (s *IPSCServer) deRegisterSelf() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.master == nil {
		return
	}
	s.out = s.master.Close(s.clock(), s.out[:0])
	s.actLocked(0)
}

func (s *IPSCServer) writeLocked(p []byte, addr *net.UDPAddr) bool {
	if s.udp == nil {
		return false
	}
	if _, err := s.udp.WriteToUDP(p, addr); err != nil {
		if s.metrics != nil {
			s.metrics.IPSCUDPErrors.WithLabelValues("write").Inc()
		}
		slog.Warn("error sending IPSC packet", "peer", addr, "error", err)
		return false
	}
	return true
}

func addrOf(addr *net.UDPAddr) (ipscsession.Addr, bool) {
	if addr == nil {
		return ipscsession.Addr{}, false
	}
	return ipscsession.AddrOf(addr.IP, addr.Port)
}

func udpAddr(a ipscsession.Addr) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4(a.IP[0], a.IP[1], a.IP[2], a.IP[3]), Port: int(a.Port)}
}

type peerTarget struct {
	id   uint32
	addr *net.UDPAddr
}

func (s *IPSCServer) activePeers() []peerTarget {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.master == nil {
		return nil
	}
	targets := make([]peerTarget, 0, s.master.Peers())
	for i := range s.master.Peers() {
		p := s.master.PeerAt(i)
		targets = append(targets, peerTarget{id: p.ID, addr: udpAddr(p.Addr)})
	}
	return targets
}

// SendUserPacket sends data to every registered peer, pacing each peer. It
// gives up, possibly after some peers got the packet, once ctx is done or
// the server stops.
func (s *IPSCServer) SendUserPacket(ctx context.Context, data []byte) {
	if s.stopped.Load() || ctx.Err() != nil {
		return
	}
	for _, peer := range s.activePeers() {
		if !s.pacePeer(ctx, peer.id) {
			return
		}
		s.mu.Lock()
		if _, ok := s.master.Peer(peer.id); !ok {
			delete(s.lastSend, peer.id)
			s.mu.Unlock()
			continue
		}
		p, err := s.master.Sign(append(make([]byte, 0, len(data)+ipscauth.TrailerLen), data...))
		if err != nil {
			slog.Error("IPSC burst not signed", "peer", peer.addr, "error", err)
			s.mu.Unlock()
			continue
		}
		slog.Debug("IPSC burst sending", "peer", peer.addr, "length", len(p))
		if s.writeLocked(p, peer.addr) && s.metrics != nil {
			s.metrics.IPSCPacketsSent.Inc()
		}
		s.mu.Unlock()
	}
}

// pacePeer waits until a packet may be sent to peerID. It claims the send
// time of the packet when it is called, so concurrent callers send in the
// order they called, each s.pace after the one before: a sender that keeps
// sending cannot hold off another. It returns false if ctx is done or the
// server stops first.
func (s *IPSCServer) pacePeer(ctx context.Context, peerID uint32) bool {
	s.mu.Lock()
	now := s.now()
	wait := s.claimSendLocked(peerID, now).Sub(now)
	s.mu.Unlock()
	if wait <= 0 {
		return true
	}
	timer := s.newTimer(wait)
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-s.done:
		timer.Stop()
		return false
	}
}

func (s *IPSCServer) claimSendLocked(peerID uint32, now time.Time) time.Time {
	at := now
	if next := s.lastSend[peerID].Add(s.pace); !s.lastSend[peerID].IsZero() && next.After(at) {
		at = next
	}
	s.lastSend[peerID] = at
	return at
}
