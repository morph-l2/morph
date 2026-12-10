package alpenglow

import (
	"errors"
	"fmt"
	"strings"

	"github.com/morph-l2/go-ethereum/rlp"
	"github.com/tendermint/tendermint/config"
	tmlog "github.com/tendermint/tendermint/libs/log"
	"github.com/tendermint/tendermint/p2p"
	"github.com/tendermint/tendermint/p2p/conn"
	"github.com/tendermint/tendermint/version"
)

// One p2p channel per kind of message, so that votes and certificates are
// never queued behind a large block.
const (
	ProposalChannel = byte(0x70)
	VoteChannel     = byte(0x71)
	CertChannel     = byte(0x72)
	RepairChannel   = byte(0x73)

	maxProposalMsgBytes = 64 << 20
	maxVoteMsgBytes     = 1 << 10
	maxCertMsgBytes     = 4 << 10
	maxRepairMsgBytes   = maxRepairBytes + maxProposalMsgBytes // the last block of a response may overshoot the limit

	repairRequestTag  = byte(0)
	repairResponseTag = byte(1)
)

// Reactor carries the engine's messages over the Tendermint p2p stack. It is
// the engine's Network.
type Reactor struct {
	p2p.BaseReactor
	engine *Engine
}

var _ Network = (*Reactor)(nil)

func NewReactor(engine *Engine) *Reactor {
	r := &Reactor{engine: engine}
	r.BaseReactor = *p2p.NewBaseReactor("Alpenglow", r)
	return r
}

func (r *Reactor) GetChannels() []*conn.ChannelDescriptor {
	return []*conn.ChannelDescriptor{
		{ID: VoteChannel, Priority: 10, SendQueueCapacity: 4096, RecvMessageCapacity: maxVoteMsgBytes},
		{ID: CertChannel, Priority: 10, SendQueueCapacity: 4096, RecvMessageCapacity: maxCertMsgBytes},
		{ID: ProposalChannel, Priority: 5, SendQueueCapacity: 16, RecvMessageCapacity: maxProposalMsgBytes},
		{ID: RepairChannel, Priority: 1, SendQueueCapacity: 16, RecvMessageCapacity: maxRepairMsgBytes},
	}
}

func (r *Reactor) AddPeer(peer p2p.Peer) { r.engine.PeerAdded(string(peer.ID())) }

func (r *Reactor) Receive(chID byte, peer p2p.Peer, msgBytes []byte) {
	msg, err := decodeMessage(chID, msgBytes)
	if err != nil {
		r.Switch.StopPeerForError(peer, fmt.Errorf("alpenglow: %w", err))
		return
	}
	r.engine.Deliver(string(peer.ID()), msg)
}

func (r *Reactor) Broadcast(msg Message, except string) {
	chID, bz, err := encodeMessage(msg)
	if err != nil {
		r.Logger.Error("failed to encode message", "err", err)
		return
	}
	for _, peer := range r.Switch.Peers().List() {
		if string(peer.ID()) != except {
			// Send blocks while the peer's queue is full; the engine must not.
			go peer.Send(chID, bz)
		}
	}
}

func (r *Reactor) Send(peerID string, msg Message) {
	chID, bz, err := encodeMessage(msg)
	if err != nil {
		r.Logger.Error("failed to encode message", "err", err)
		return
	}
	if peer := r.Switch.Peers().Get(p2p.ID(peerID)); peer != nil {
		go peer.Send(chID, bz)
	}
}

func (r *Reactor) Disconnect(peerID string, reason error) {
	if peer := r.Switch.Peers().Get(p2p.ID(peerID)); peer != nil {
		r.Switch.StopPeerForError(peer, fmt.Errorf("alpenglow: %w", reason))
	}
}

func (r *Reactor) Peers() []string {
	peers := r.Switch.Peers().List()
	ids := make([]string, len(peers))
	for i, peer := range peers {
		ids[i] = string(peer.ID())
	}
	return ids
}

func encodeMessage(msg Message) (byte, []byte, error) {
	var (
		chID byte
		tag  []byte
	)
	switch msg.(type) {
	case *Proposal:
		chID = ProposalChannel
	case *Vote:
		chID = VoteChannel
	case *Certificate:
		chID = CertChannel
	case *RepairRequest:
		chID, tag = RepairChannel, []byte{repairRequestTag}
	case *RepairResponse:
		chID, tag = RepairChannel, []byte{repairResponseTag}
	default:
		return 0, nil, fmt.Errorf("unknown message type %T", msg)
	}
	bz, err := rlp.EncodeToBytes(msg)
	if err != nil {
		return 0, nil, err
	}
	return chID, append(tag, bz...), nil
}

func decodeMessage(chID byte, bz []byte) (Message, error) {
	var msg Message
	switch chID {
	case ProposalChannel:
		msg = new(Proposal)
	case VoteChannel:
		msg = new(Vote)
	case CertChannel:
		msg = new(Certificate)
	case RepairChannel:
		if len(bz) == 0 {
			return nil, errors.New("empty repair message")
		}
		switch bz[0] {
		case repairRequestTag:
			msg = new(RepairRequest)
		case repairResponseTag:
			msg = new(RepairResponse)
		default:
			return nil, fmt.Errorf("unknown repair message tag %d", bz[0])
		}
		bz = bz[1:]
	default:
		return nil, fmt.Errorf("unknown channel %#x", chID)
	}
	if err := rlp.DecodeBytes(bz, msg); err != nil {
		return nil, fmt.Errorf("decode message on channel %#x: %w", chID, err)
	}
	return msg, nil
}

// P2P is the node's peer-to-peer service: a Tendermint switch with the
// Alpenglow reactor as its only reactor. It reads the [p2p] section of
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
		Channels:        []byte{ProposalChannel, VoteChannel, CertChannel, RepairChannel},
		Moniker:         cfg.Moniker,
		Other:           p2p.DefaultNodeInfoOther{TxIndex: "off"},
	}
	if err := nodeInfo.Validate(); err != nil {
		return nil, fmt.Errorf("p2p node info: %w", err)
	}

	transport := p2p.NewMultiplexTransport(nodeInfo, *nodeKey, p2p.MConnConfig(cfg.P2P))
	if !cfg.P2P.AllowDuplicateIP {
		p2p.MultiplexTransportConnFilters(p2p.ConnDuplicateIPFilter())(transport)
	}
	unconditional := splitAndTrim(cfg.P2P.UnconditionalPeerIDs)
	p2p.MultiplexTransportMaxIncomingConnections(cfg.P2P.MaxNumInboundPeers + len(unconditional))(transport)

	p2pLogger := logger.With("module", "p2p")
	sw := p2p.NewSwitch(cfg.P2P, transport)
	sw.SetLogger(p2pLogger)
	reactor.SetLogger(logger.With("module", "alpenglow"))
	sw.AddReactor("ALPENGLOW", reactor)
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
