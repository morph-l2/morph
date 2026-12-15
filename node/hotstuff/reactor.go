package hotstuff

import (
	"fmt"
	"strings"
	"time"

	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/tendermint/tendermint/config"
	tmlog "github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/p2p/conn"
	"github.com/tendermint/tendermint/version"
)

const (
	proposalCh byte = 0x50 + iota
	ballotCh
	proofCh
	requestCh
	responseCh
	maxPayload = 8 << 20
)

type incoming struct {
	peer p2p.Peer
	msg  any
}
type Reactor struct {
	p2p.BaseReactor
	engine *Engine
}

func NewReactor(e *Engine) *Reactor {
	r := &Reactor{engine: e}
	r.BaseReactor = *p2p.NewBaseReactor("HotStuff", r)
	return r
}

func (e *Engine) SetNetwork(r *Reactor) { e.send = r.broadcast }

func (r *Reactor) GetChannels() []*conn.ChannelDescriptor {
	return []*conn.ChannelDescriptor{
		{ID: proposalCh, Priority: 5, SendQueueCapacity: 4, RecvMessageCapacity: maxPayload + 32768},
		{ID: ballotCh, Priority: 10, SendQueueCapacity: 256, RecvMessageCapacity: 256},
		{ID: proofCh, Priority: 9, SendQueueCapacity: 64, RecvMessageCapacity: 16384},
		{ID: requestCh, Priority: 2, SendQueueCapacity: 16, RecvMessageCapacity: 64},
		{ID: responseCh, Priority: 1, SendQueueCapacity: 4, RecvMessageCapacity: maxPayload + 256},
	}
}

func (r *Reactor) broadcast(msg any) {
	var ch byte
	switch msg.(type) {
	case *ballot:
		ch = ballotCh
	case *proposal:
		ch = proposalCh
	case *certificate:
		ch = proofCh
	case *request:
		ch = requestCh
	default:
		return
	}
	bz, err := rlp.EncodeToBytes(msg)
	if err != nil {
		r.Logger.Error("encode", "err", err)
		return
	}
	for _, peer := range r.Switch.Peers().List() {
		peer.TrySend(ch, bz)
	}
}

func (r *Reactor) enqueue(p p2p.Peer, msg any) {
	select {
	case r.engine.inbox <- incoming{p, msg}:
	case <-r.engine.quit:
	default:
	}
}

func (r *Reactor) AddPeer(p p2p.Peer) { r.enqueue(p, nil) }

func (r *Reactor) Receive(ch byte, p p2p.Peer, bz []byte) {
	var m any
	switch ch {
	case proposalCh:
		m = new(proposal)
	case ballotCh:
		m = new(ballot)
	case proofCh:
		m = new(certificate)
	case requestCh:
		m = new(request)
	case responseCh:
		m = new(response)
	default:
		return
	}
	if err := rlp.DecodeBytes(bz, m); err != nil {
		r.Switch.StopPeerForError(p, err)
		return
	}
	r.enqueue(p, m)
}

func (e *Engine) answer(peer p2p.Peer, m *request) {
	reply := e.repair(m)
	if reply == nil {
		return
	}
	if bz, err := rlp.EncodeToBytes(reply); err == nil {
		peer.TrySend(responseCh, bz)
	}
}

// P2P is the node's peer-to-peer service: a Tendermint switch with the
// HotStuff reactor as its only reactor. It reads the [p2p] section of
// config.toml; peers are the configured persistent peers.
type P2P struct {
	cfg       *config.P2PConfig
	sw        *p2p.Switch
	transport *p2p.MultiplexTransport
	listen    *p2p.NetAddress
}

// NewP2P assembles the switch. network names the chain: nodes of different
// networks refuse to connect to each other.
func NewP2P(cfg *config.Config, nodeKey *p2p.NodeKey, network string, reactor *Reactor, logger tmlog.Logger) (*P2P, error) {
	listenAddr := cfg.P2P.ExternalAddress
	if listenAddr == "" {
		listenAddr = cfg.P2P.ListenAddress
	}
	nodeInfo := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(version.P2PProtocol, version.BlockProtocol, 0),
		DefaultNodeID:   nodeKey.ID(),
		ListenAddr:      listenAddr,
		Network:         network,
		Version:         version.TMCoreSemVer,
		Channels:        []byte{proposalCh, ballotCh, proofCh, requestCh, responseCh},
		Moniker:         cfg.Moniker,
		Other:           p2p.DefaultNodeInfoOther{TxIndex: "off"},
	}
	if err := nodeInfo.Validate(); err != nil {
		return nil, fmt.Errorf("p2p node info: %w", err)
	}

	cfg.P2P.FlushThrottleTimeout = min(2*time.Millisecond, cfg.P2P.FlushThrottleTimeout)
	transport := p2p.NewMultiplexTransport(nodeInfo, *nodeKey, p2p.MConnConfig(cfg.P2P))
	if !cfg.P2P.AllowDuplicateIP {
		p2p.MultiplexTransportConnFilters(p2p.ConnDuplicateIPFilter())(transport)
	}
	unconditional := splitAndTrim(cfg.P2P.UnconditionalPeerIDs)
	p2p.MultiplexTransportMaxIncomingConnections(cfg.P2P.MaxNumInboundPeers + len(unconditional))(transport)

	p2pLogger := logger.With("module", "p2p")
	sw := p2p.NewSwitch(cfg.P2P, transport)
	sw.SetLogger(p2pLogger)
	reactor.SetLogger(logger.With("module", "hotstuff"))
	sw.AddReactor("HOTSTUFF", reactor)
	sw.SetNodeInfo(nodeInfo)
	sw.SetNodeKey(nodeKey)
	if err := sw.AddPersistentPeers(splitAndTrim(cfg.P2P.PersistentPeers)); err != nil {
		return nil, fmt.Errorf("could not add peers from persistent_peers field: %w", err)
	}
	if err := sw.AddUnconditionalPeerIDs(unconditional); err != nil {
		return nil, fmt.Errorf("could not add peer ids from unconditional_peer_ids field: %w", err)
	}

	listen, err := p2p.NewNetAddressString(p2p.IDAddressString(nodeKey.ID(), cfg.P2P.ListenAddress))
	if err != nil {
		return nil, err
	}
	p2pLogger.Info("P2P Node ID", "ID", nodeKey.ID(), "network", network)
	return &P2P{cfg: cfg.P2P, sw: sw, transport: transport, listen: listen}, nil
}

func (p *P2P) Start() error {
	if err := p.transport.Listen(*p.listen); err != nil {
		return err
	}
	if err := p.sw.Start(); err != nil {
		return err
	}
	if err := p.sw.DialPeersAsync(splitAndTrim(p.cfg.PersistentPeers)); err != nil {
		return fmt.Errorf("could not dial peers from persistent_peers field: %w", err)
	}
	return nil
}

func (p *P2P) Stop() error {
	if err := p.sw.Stop(); err != nil {
		return err
	}
	return p.transport.Close()
}

func splitAndTrim(list string) []string {
	var out []string
	for _, item := range strings.Split(list, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
