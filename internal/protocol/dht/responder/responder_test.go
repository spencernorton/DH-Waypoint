package responder

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/anacrolix/dht/v2/krpc"
	"github.com/anacrolix/torrent/bencode"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable"
	ktable_mocks "github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable/mocks"
	"github.com/stretchr/testify/assert"
)

type testResponderMocks struct {
	nodeID    protocol.ID
	table     *ktable_mocks.Table
	responder responder
	sender    dht.NodeInfo
}

func newTestResponderMocks(t *testing.T) testResponderMocks {
	t.Helper()

	nodeID := protocol.RandomNodeID()
	tableMock := ktable_mocks.NewTable(t)

	return testResponderMocks{
		nodeID: nodeID,
		table:  tableMock,
		responder: responder{
			nodeID:                   nodeID,
			kTable:                   tableMock,
			sampleInfoHashesInterval: 20,
		},
		sender: dht.RandomNodeInfo(4),
	}
}

var _ ktable.Node = mockedPeer{}

type mockedPeer struct {
	dht.NodeInfo
}

func (m mockedPeer) ID() protocol.ID {
	return m.NodeInfo.ID
}

func (m mockedPeer) Addr() netip.AddrPort {
	return m.NodeInfo.Addr.ToAddrPort()
}

func (mockedPeer) Time() time.Time {
	return time.Time{}
}

func (mockedPeer) Dropped() bool {
	return false
}

func (mockedPeer) IsSampleInfoHashesCandidate() bool {
	return true
}

type mockedHash struct {
	id        protocol.ID
	nodeInfos []dht.NodeInfo
}

func (m mockedHash) ID() protocol.ID {
	return m.id
}

func (m mockedHash) Peers() []ktable.HashPeer {
	peers := make([]ktable.HashPeer, 0, len(m.nodeInfos))
	for _, nodeInfo := range m.nodeInfos {
		peers = append(peers, ktable.HashPeer{
			// ID:   nodeInfo.ID,
			Addr: nodeInfo.Addr.ToAddrPort(),
		})
	}

	return peers
}

func (mockedHash) Dropped() bool {
	return false
}

func TestResponder_ping(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "ping",
			A: &dht.MsgArgs{
				ID: mocks.sender.ID,
			},
		},
	}
	ret, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, dht.Return{ID: mocks.nodeID}, ret)
	assert.NoError(t, err)
}

func TestResponder_ping__missing_args(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "ping",
		},
	}
	_, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, ErrMissingArguments, err)
}

func TestResponder_find_node(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	target := protocol.RandomNodeID()
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "find_node",
			A: &dht.MsgArgs{
				ID:     mocks.sender.ID,
				Target: target,
			},
		},
	}
	nodes := dht.CompactIPv4NodeInfo{
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
	}
	peers := []ktable.Node{
		mockedPeer{nodes[0]},
		mockedPeer{nodes[1]},
		mockedPeer{nodes[2]},
	}
	mocks.table.On("GetClosestNodes", target).Return(peers)
	ret, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, dht.Return{
		ID:    mocks.nodeID,
		Nodes: nodes,
	}, ret)
	assert.NoError(t, err)
}

func TestResponder_find_node__missing_target(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "find_node",
			A: &dht.MsgArgs{
				ID: mocks.sender.ID,
			},
		},
	}
	_, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, ErrMissingArguments, err)
}

func TestResponder_get_peers__values(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	infoHash := protocol.RandomNodeID()
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "get_peers",
			A: &dht.MsgArgs{
				ID:       mocks.sender.ID,
				InfoHash: infoHash,
			},
		},
	}
	nodeInfos := []dht.NodeInfo{
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
	}
	expectedToken := mocks.responder.announceToken(infoHash, mocks.sender.ID, mocks.sender.Addr.ToAddrPort().Addr())
	mocks.table.On("GetHashOrClosestNodes", infoHash).Return(ktable.GetHashOrClosestNodesResult{
		Hash:  mockedHash{nodeInfos: nodeInfos},
		Found: true,
	})

	ret, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, dht.Return{
		ID: mocks.nodeID,
		Values: []dht.NodeAddr{
			nodeInfos[0].Addr,
			nodeInfos[1].Addr,
			nodeInfos[2].Addr,
		},
		Nodes: nil,
		Token: &expectedToken,
	}, ret)
	assert.NoError(t, err)
}

func TestResponder_get_peers__values_are_capped(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	infoHash := protocol.RandomNodeID()
	msg := dht.Msg{
		Q: "get_peers",
		T: "aa",
		Y: dht.YQuery,
		A: &dht.MsgArgs{ID: mocks.sender.ID, InfoHash: infoHash},
	}

	nodeInfos := make([]dht.NodeInfo, 0, 10*maxPeersPerReply)
	for range 10 * maxPeersPerReply {
		nodeInfos = append(nodeInfos, dht.RandomNodeInfo(4))
	}

	mocks.table.On("GetHashOrClosestNodes", infoHash).Return(ktable.GetHashOrClosestNodesResult{
		Hash:  mockedHash{nodeInfos: nodeInfos},
		Found: true,
	})

	ret, err := mocks.responder.Respond(context.Background(), dht.RecvMsg{From: mocks.sender.Addr.ToAddrPort(), Msg: msg})
	assert.NoError(t, err)
	assert.Len(t, ret.Values, maxPeersPerReply)

	query, err := bencode.Marshal(msg)
	assert.NoError(t, err)
	reply, err := bencode.Marshal(dht.Msg{T: msg.T, Y: dht.YResponse, R: &ret})
	assert.NoError(t, err)
	assert.Less(t, len(reply), 8*len(query), "reply of %d bytes to a query of %d", len(reply), len(query))
}

// Peers expire while their hash stays in the table. BEP 5 wants nodes when
// there are no peers to give, not a reply with neither.
func TestResponder_get_peers__expired_peers_fall_back_to_nodes(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	infoHash := protocol.RandomNodeID()
	node := dht.RandomNodeInfo(4)

	mocks.table.On("GetHashOrClosestNodes", infoHash).Return(ktable.GetHashOrClosestNodesResult{
		Hash:  mockedHash{},
		Found: true,
	})
	mocks.table.On("GetClosestNodes", infoHash).Return([]ktable.Node{mockedPeer{node}})

	ret, err := mocks.responder.Respond(context.Background(), dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg:  dht.Msg{Q: "get_peers", A: &dht.MsgArgs{ID: mocks.sender.ID, InfoHash: infoHash}},
	})
	assert.NoError(t, err)
	assert.Empty(t, ret.Values)
	assert.Equal(t, dht.CompactIPv4NodeInfo{node}, ret.Nodes)
}

func TestResponder_get_peers__nodes(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	infoHash := protocol.RandomNodeID()
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "get_peers",
			A: &dht.MsgArgs{
				ID:       mocks.sender.ID,
				InfoHash: infoHash,
			},
		},
	}
	nodes := dht.CompactIPv4NodeInfo{
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
	}
	peers := []ktable.Node{
		mockedPeer{nodes[0]},
		mockedPeer{nodes[1]},
		mockedPeer{nodes[2]},
	}
	expectedToken := mocks.responder.announceToken(infoHash, mocks.sender.ID, mocks.sender.Addr.ToAddrPort().Addr())
	mocks.table.On("GetHashOrClosestNodes", infoHash).Return(ktable.GetHashOrClosestNodesResult{
		ClosestNodes: peers,
	})

	ret, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, dht.Return{
		ID:     mocks.nodeID,
		Values: nil,
		Nodes:  nodes,
		Token:  &expectedToken,
	}, ret)
	assert.NoError(t, err)
}

func TestResponder_get_peers__missing_info_hash(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "get_peers",
			A: &dht.MsgArgs{
				ID: mocks.sender.ID,
			},
		},
	}
	_, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, ErrMissingArguments, err)
}

func TestResponder_announce_peer__implied_port(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	infoHash := protocol.RandomNodeID()
	expectedToken := mocks.responder.announceToken(infoHash, mocks.sender.ID, mocks.sender.Addr.ToAddrPort().Addr())
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "announce_peer",
			A: &dht.MsgArgs{
				ID:          mocks.sender.ID,
				InfoHash:    infoHash,
				Token:       expectedToken,
				ImpliedPort: true,
			},
		},
	}

	mocks.table.On("BatchCommand", ktable.PutHash{
		ID: infoHash,
		Peers: []ktable.HashPeer{{
			Addr: mocks.sender.Addr.ToAddrPort(),
		}},
	}).Return(nil)

	ret, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, dht.Return{
		ID: mocks.nodeID,
	}, ret)
	assert.NoError(t, err)
}

func TestResponder_announce_peer__specified_port(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	infoHash := protocol.RandomNodeID()
	expectedToken := mocks.responder.announceToken(infoHash, mocks.sender.ID, mocks.sender.Addr.ToAddrPort().Addr())
	port := krpc.RandomNodeInfo(4).Addr.Port
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "announce_peer",
			A: &dht.MsgArgs{
				ID:       mocks.sender.ID,
				InfoHash: infoHash,
				Token:    expectedToken,
				Port:     &port,
			},
		},
	}

	mocks.table.On("BatchCommand", ktable.PutHash{
		ID: infoHash,
		Peers: []ktable.HashPeer{{
			Addr: netip.AddrPortFrom(mocks.sender.Addr.ToAddrPort().Addr(), uint16(port)),
		}},
	}).Return(nil)

	ret, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, dht.Return{
		ID: mocks.nodeID,
	}, ret)
	assert.NoError(t, err)
}

func TestResponder_sample_infohashes(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "sample_infohashes",
			A: &dht.MsgArgs{
				ID: mocks.sender.ID,
			},
		},
	}
	infoHashes := []ktable.Hash{
		mockedHash{id: protocol.RandomNodeID()},
		mockedHash{id: protocol.RandomNodeID()},
		mockedHash{id: protocol.RandomNodeID()},
	}
	nodes := dht.CompactIPv4NodeInfo{
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
		dht.RandomNodeInfo(4),
	}
	peers := []ktable.Node{
		mockedPeer{nodes[0]},
		mockedPeer{nodes[1]},
		mockedPeer{nodes[2]},
	}
	num := int64(123)
	mocks.table.On("SampleHashesAndNodes").Return(ktable.SampleHashesAndNodesResult{
		Hashes:      infoHashes,
		Nodes:       peers,
		TotalHashes: int(num),
	})

	ret, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, dht.Return{
		ID:    mocks.nodeID,
		Nodes: nodes,
		Bep51Return: dht.Bep51Return{
			Samples: &dht.CompactInfohashes{
				infoHashes[0].ID(),
				infoHashes[1].ID(),
				infoHashes[2].ID(),
			},
			Num:      &num,
			Interval: &mocks.responder.sampleInfoHashesInterval,
		},
	}, ret)
	assert.NoError(t, err)
}

func TestResponder_unknown_method(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	msg := dht.RecvMsg{
		From: mocks.sender.Addr.ToAddrPort(),
		Msg: dht.Msg{
			Q: "foo",
			A: &dht.MsgArgs{
				ID: mocks.sender.ID,
			},
		},
	}
	_, err := mocks.responder.Respond(context.Background(), msg)
	assert.Equal(t, err, ErrMethodUnknown)
}

func TestResponder_announce_peer__forwards_announced_peer(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	announced := make(chan AnnouncedPeer, 4)
	mocks.responder.announcedPeers = announced

	senderAddr := netip.MustParseAddrPort("203.0.113.10:6881")
	infoHash := protocol.RandomNodeID()
	token := mocks.responder.announceToken(infoHash, mocks.sender.ID, senderAddr.Addr())
	specPort := 51413

	// Specified port forwards (InfoHash, peerAddr with specified port, From with UDP port).
	mocks.table.On("BatchCommand", ktable.PutHash{
		ID: infoHash,
		Peers: []ktable.HashPeer{{
			Addr: netip.AddrPortFrom(senderAddr.Addr(), uint16(specPort)),
		}},
	}).Return(nil).Once()

	_, err := mocks.responder.Respond(context.Background(), dht.RecvMsg{
		From: senderAddr,
		Msg: dht.Msg{
			Q: dht.QAnnouncePeer,
			A: &dht.MsgArgs{
				ID:       mocks.sender.ID,
				InfoHash: infoHash,
				Token:    token,
				Port:     &specPort,
			},
		},
	})
	assert.NoError(t, err)
	select {
	case got := <-announced:
		assert.Equal(t, infoHash, got.InfoHash)
		assert.Equal(t, netip.AddrPortFrom(senderAddr.Addr(), uint16(specPort)), got.Addr)
		assert.Equal(t, senderAddr, got.From)
	default:
		t.Fatal("expected announced peer on channel")
	}

	// Implied port forwards sender UDP port as peer port.
	infoHash2 := protocol.RandomNodeID()
	token2 := mocks.responder.announceToken(infoHash2, mocks.sender.ID, senderAddr.Addr())
	mocks.table.On("BatchCommand", ktable.PutHash{
		ID: infoHash2,
		Peers: []ktable.HashPeer{{
			Addr: senderAddr,
		}},
	}).Return(nil).Once()

	_, err = mocks.responder.Respond(context.Background(), dht.RecvMsg{
		From: senderAddr,
		Msg: dht.Msg{
			Q: dht.QAnnouncePeer,
			A: &dht.MsgArgs{
				ID:          mocks.sender.ID,
				InfoHash:    infoHash2,
				Token:       token2,
				ImpliedPort: true,
			},
		},
	})
	assert.NoError(t, err)
	select {
	case got := <-announced:
		assert.Equal(t, infoHash2, got.InfoHash)
		assert.Equal(t, senderAddr, got.Addr)
		assert.Equal(t, senderAddr, got.From)
	default:
		t.Fatal("expected implied-port announced peer on channel")
	}

	// Invalid token must not forward.
	_, err = mocks.responder.Respond(context.Background(), dht.RecvMsg{
		From: senderAddr,
		Msg: dht.Msg{
			Q: dht.QAnnouncePeer,
			A: &dht.MsgArgs{
				ID:          mocks.sender.ID,
				InfoHash:    protocol.RandomNodeID(),
				Token:       "bad-token",
				ImpliedPort: true,
			},
		},
	})
	assert.Equal(t, ErrInvalidToken, err)
	assert.Empty(t, announced)

	// Non-public loopback address must not forward to crawler.
	loopbackAddr := netip.MustParseAddrPort("127.0.0.1:6881")
	infoHash3 := protocol.RandomNodeID()
	token3 := mocks.responder.announceToken(infoHash3, mocks.sender.ID, loopbackAddr.Addr())
	mocks.table.On("BatchCommand", ktable.PutHash{
		ID: infoHash3,
		Peers: []ktable.HashPeer{{
			Addr: loopbackAddr,
		}},
	}).Return(nil).Once()
	_, err = mocks.responder.Respond(context.Background(), dht.RecvMsg{
		From: loopbackAddr,
		Msg: dht.Msg{
			Q: dht.QAnnouncePeer,
			A: &dht.MsgArgs{
				ID:          mocks.sender.ID,
				InfoHash:    infoHash3,
				Token:       token3,
				ImpliedPort: true,
			},
		},
	})
	assert.NoError(t, err)
	assert.Empty(t, announced)
}

func TestResponder_announce_peer__drops_nonblocking_when_channel_full(t *testing.T) {
	t.Parallel()

	mocks := newTestResponderMocks(t)
	announced := make(chan AnnouncedPeer, 1)
	existing := AnnouncedPeer{
		InfoHash: protocol.RandomNodeID(),
		Addr:     netip.MustParseAddrPort("198.51.100.1:6881"),
		From:     netip.MustParseAddrPort("198.51.100.1:6881"),
	}
	announced <- existing
	mocks.responder.announcedPeers = announced

	senderAddr := netip.MustParseAddrPort("203.0.113.20:6882")
	infoHash := protocol.RandomNodeID()
	token := mocks.responder.announceToken(infoHash, mocks.sender.ID, senderAddr.Addr())
	mocks.table.On("BatchCommand", ktable.PutHash{
		ID: infoHash,
		Peers: []ktable.HashPeer{{
			Addr: senderAddr,
		}},
	}).Return(nil).Once()

	done := make(chan error, 1)
	go func() {
		_, err := mocks.responder.Respond(context.Background(), dht.RecvMsg{
			From: senderAddr,
			Msg: dht.Msg{
				Q: dht.QAnnouncePeer,
				A: &dht.MsgArgs{
					ID:          mocks.sender.ID,
					InfoHash:    infoHash,
					Token:       token,
					ImpliedPort: true,
				},
			},
		})
		done <- err
	}()

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Respond blocked on full announcedPeers channel")
	}

	assert.Equal(t, existing, <-announced, "full channel must drop the incoming item without blocking")
	assert.Empty(t, announced)
}
