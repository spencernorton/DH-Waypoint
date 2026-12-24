package metainforequester

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/mse"
	"github.com/anacrolix/torrent/peer_protocol"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/telemetry/dualemit"
)

type Requester interface {
	Request(context.Context, protocol.ID, netip.AddrPort) (Response, error)
}

// ErrCSAMBlocked is returned when a BEP-9 metadata fetch is refused at the
// protocol boundary because the target infohash is on the CSAM blocklist.
var ErrCSAMBlocked = errors.New("metainforequester: infohash blocked by CSAM blocklist")

type requester struct {
	clientID          protocol.ID
	timeout           time.Duration
	dialer            *net.Dialer
	utpDialer         *utpDialer
	allowPrivateAddrs bool
	enableMSE         bool
	enableUTP         bool
	disableUTPMSE     bool
	transportTotal    *dualemit.CounterVec
	csamBlocklist     csamblocklist.Manager
}

type ExtensionBit uint

// https://www.bittorrent.org/beps/bep_0004.html
// https://wiki.theory.org/BitTorrentSpecification.html#Reserved_Bytes
const (
	// ExtensionBitDht http://www.bittorrent.org/beps/bep_0005.html
	ExtensionBitDht = 0
	// ExtensionBitFast http://www.bittorrent.org/beps/bep_0006.html
	ExtensionBitFast = 2
	// ExtensionBitV2 "Hybrid torrent legacy to v2 upgrade"
	ExtensionBitV2                           = 4
	ExtensionBitAzureusExtensionNegotiation1 = 16
	ExtensionBitAzureusExtensionNegotiation2 = 17
	// ExtensionBitLtep LibTorrent Extension Protocol, http://www.bittorrent.org/beps/bep_0010.html
	ExtensionBitLtep = 20
	// ExtensionBitLocationAwareProtocol https://wiki.theory.org/BitTorrent_Location-aware_Protocol_1
	ExtensionBitLocationAwareProtocol = 43
	// ExtensionBitAzureusMessagingProtocol https://www.bittorrent.org/beps/bep_0004.html
	ExtensionBitAzureusMessagingProtocol = 63
)

type PeerExtensionBits [8]byte

func NewPeerExtensionBits(bits ...ExtensionBit) (ret PeerExtensionBits) {
	for _, b := range bits {
		ret = ret.WithBit(b, true)
	}

	return
}

func (pex PeerExtensionBits) WithBit(bit ExtensionBit, on bool) PeerExtensionBits {
	if on {
		pex[7-bit/8] |= 1 << (bit % 8)
	} else {
		pex[7-bit/8] &^= 1 << (bit % 8)
	}

	return pex
}

func (pex PeerExtensionBits) GetBit(bit ExtensionBit) bool {
	return pex[7-bit/8]&(1<<(bit%8)) != 0
}

type HandshakeInfo struct {
	PeerID            protocol.ID
	PeerExtensionBits PeerExtensionBits
}

type Response struct {
	HandshakeInfo
	Info      metainfo.Info
	Validated metainfo.ValidatedInfo
}

type expectedIdentityKey struct{}

// WithExpectedIdentity binds a known complete identity (such as a 32-byte
// BitTorrent v2 hash) to ctx so Request enforces pre-dial CSAM checks and
// post-fetch identity verification against the full hash rather than only its
// 20-byte DHT wire ID.
func WithExpectedIdentity(ctx context.Context, hash protocol.InfoHash) context.Context {
	return context.WithValue(ctx, expectedIdentityKey{}, hash)
}

// RequestInfoHash fetches metadata for a complete identity through the same
// reputation, rate-limit, timeout and metrics chain as discovery requests.
// The full digest is checked before decoding; wire truncation is local here.
func RequestInfoHash(ctx context.Context, r Requester, hash protocol.InfoHash, addr netip.AddrPort) (Response, error) {
	if err := hash.Validate(); err != nil {
		return Response{}, err
	}
	ctx = context.WithValue(ctx, expectedIdentityKey{}, hash)
	res, err := r.Request(ctx, hash.WireID(), addr)
	if err == nil && !res.Validated.Identities.Contains(hash) {
		return Response{}, metainfo.ErrWrongInfoHash
	}
	return res, err
}

const minFallbackRemaining = 250 * time.Millisecond

func (r requester) observeTransport(transport, outcome string) {
	if r.transportTotal != nil {
		r.transportTotal.WithLabelValues(transport, outcome).Inc()
	}
}

func shouldFallbackToMSE(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, metainfo.ErrWrongInfoHash) || errors.Is(err, errNonPublicAddress) || errors.Is(err, ErrCSAMBlocked) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < minFallbackRemaining {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	return true
}

func shouldFallbackToUTP(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, metainfo.ErrWrongInfoHash) || errors.Is(err, errNonPublicAddress) || errors.Is(err, ErrCSAMBlocked) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < minFallbackRemaining {
		return false
	}
	return true
}

func (r requester) tcpDialContext(parent context.Context) (context.Context, context.CancelFunc) {
	if !r.enableUTP || r.utpDialer == nil {
		return parent, func() {}
	}
	dl, ok := parent.Deadline()
	if !ok {
		return parent, func() {}
	}
	// When uTP fallback is enabled, cap TCP SYN wait at half the overall budget
	// (at most 2s, at least 500ms) so a blackholed TCP port still leaves room
	// for uTP within the same RequestTimeout budget.
	rem := time.Until(dl)
	capDur := rem / 2
	if capDur > 2*time.Second {
		capDur = 2 * time.Second
	}
	if capDur < 500*time.Millisecond {
		capDur = rem
	}
	return context.WithTimeout(parent, capDur)
}

func (r requester) tryUTP(timeoutCtx context.Context, infoHash protocol.ID, addr netip.AddrPort) (Response, error) {
	conn, dialErr := r.utpDialer.DialContext(timeoutCtx, addr)
	if dialErr != nil {
		r.observeTransport("utp_plain", "error")
		return Response{}, dialErr
	}

	res, plainErr := FetchFromStream(timeoutCtx, conn, conn, infoHash, r.clientID)
	if plainErr == nil {
		r.observeTransport("utp_plain", "ok")
		return res, nil
	}
	r.observeTransport("utp_plain", "error")

	if !r.enableMSE || r.disableUTPMSE || !shouldFallbackToMSE(timeoutCtx, plainErr) {
		return Response{}, plainErr
	}

	mseConn, mseDialErr := r.utpDialer.DialContext(timeoutCtx, addr)
	if mseDialErr != nil {
		r.observeTransport("utp_mse", "error")
		return Response{}, plainErr
	}
	stopClose := context.AfterFunc(timeoutCtx, func() { _ = mseConn.Close() })
	encRW, _, mseErr := mse.InitiateHandshake(mseConn, infoHash[:], nil, mse.AllSupportedCrypto)
	stopClose()
	if mseErr != nil {
		_ = mseConn.Close()
		r.observeTransport("utp_mse", "error")
		return Response{}, plainErr
	}

	mseRes, fetchErr := FetchFromStream(timeoutCtx, mseConn, encRW, infoHash, r.clientID)
	if fetchErr != nil {
		r.observeTransport("utp_mse", "error")
		return Response{}, fetchErr
	}
	r.observeTransport("utp_mse", "ok")
	return mseRes, nil
}

func (r requester) Request(ctx context.Context, infoHash protocol.ID, addr netip.AddrPort) (Response, error) {
	if csamblocklist.IsBlockedPrefetch(r.csamBlocklist, protocol.InfoHashV1(infoHash)) {
		return Response{}, ErrCSAMBlocked
	}
	if expected, ok := ctx.Value(expectedIdentityKey{}).(protocol.InfoHash); ok && expected != (protocol.InfoHash{}) {
		if expected != protocol.InfoHashV1(infoHash) && csamblocklist.IsBlockedPrefetch(r.csamBlocklist, expected) {
			return Response{}, ErrCSAMBlocked
		}
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	cleanAddr := netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())

	tcpDialCtx, tcpDialCancel := r.tcpDialContext(timeoutCtx)
	conn, connErr := r.connect(tcpDialCtx, cleanAddr)
	tcpDialCancel()
	if connErr != nil {
		r.observeTransport("tcp_plain", "error")
		if r.enableUTP && r.utpDialer != nil && shouldFallbackToUTP(timeoutCtx, connErr) {
			if utpRes, utpErr := r.tryUTP(timeoutCtx, infoHash, cleanAddr); utpErr == nil {
				return utpRes, nil
			}
		}
		return Response{}, connErr
	}
	// Re-apply full RequestTimeout deadline on the connected TCP stream when a
	// shorter TCP dial sub-deadline was used for uTP headroom.
	if dl, ok := timeoutCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	res, plainErr := FetchFromStream(timeoutCtx, conn, conn, infoHash, r.clientID)
	if plainErr == nil {
		r.observeTransport("tcp_plain", "ok")
		return res, nil
	}
	r.observeTransport("tcp_plain", "error")

	lastErr := plainErr
	if r.enableMSE && shouldFallbackToMSE(timeoutCtx, plainErr) {
		mseDialCtx, mseDialCancel := r.tcpDialContext(timeoutCtx)
		mseConn, mseDialErr := r.connect(mseDialCtx, cleanAddr)
		mseDialCancel()
		if mseDialErr != nil {
			r.observeTransport("tcp_mse", "error")
		} else {
			if dl, ok := timeoutCtx.Deadline(); ok {
				_ = mseConn.SetDeadline(dl)
			}
			stopClose := context.AfterFunc(timeoutCtx, func() { _ = mseConn.Close() })
			encRW, _, mseErr := mse.InitiateHandshake(mseConn, infoHash[:], nil, mse.AllSupportedCrypto)
			stopClose()
			if mseErr != nil {
				_ = mseConn.Close()
				r.observeTransport("tcp_mse", "error")
			} else {
				mseRes, fetchErr := FetchFromStream(timeoutCtx, mseConn, encRW, infoHash, r.clientID)
				if fetchErr == nil {
					r.observeTransport("tcp_mse", "ok")
					return mseRes, nil
				}
				r.observeTransport("tcp_mse", "error")
				lastErr = fetchErr
			}
		}
	}

	if r.enableUTP && r.utpDialer != nil && shouldFallbackToUTP(timeoutCtx, lastErr) {
		if utpRes, utpErr := r.tryUTP(timeoutCtx, infoHash, cleanAddr); utpErr == nil {
			return utpRes, nil
		}
	}
	return Response{}, lastErr
}

// FetchFromStream runs the BitTorrent handshake, BEP 10 extension handshake,
// BEP 9 metadata exchange, and info-hash verification over an already-dialed
// stream (TCP, uTP, or MSE/PE-wrapped). Context cancellation closes closer so
// active reads/writes unblock immediately.
func FetchFromStream(ctx context.Context, closer io.Closer, rw io.ReadWriter, infoHash protocol.ID, clientID protocol.ID) (Response, error) {
	if closer != nil {
		stopClose := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer stopClose()
		defer func() { _ = closer.Close() }()
	}

	hsInfo, btHandshakeErr := btHandshake(rw, infoHash, clientID)
	if btHandshakeErr != nil {
		return Response{}, btHandshakeErr
	}

	metadataSize, utMetadata, exHandshakeErr := exHandshake(rw)
	if exHandshakeErr != nil {
		return Response{}, exHandshakeErr
	}

	if requestAllPiecesErr := requestAllPieces(rw, metadataSize, utMetadata); requestAllPiecesErr != nil {
		return Response{}, requestAllPiecesErr
	}

	pieces, readAllPiecesErr := readAllPieces(rw, metadataSize)
	if readAllPiecesErr != nil {
		return Response{}, readAllPiecesErr
	}

	var parsed metainfo.ValidatedInfo
	var parseErr error
	if expected, ok := ctx.Value(expectedIdentityKey{}).(protocol.InfoHash); ok {
		parsed, parseErr = metainfo.ParseInfoBytes(expected, pieces)
	} else {
		parsed, parseErr = metainfo.ParseDiscoveredInfo(infoHash, pieces)
	}
	if parseErr != nil {
		return Response{}, parseErr
	}

	return Response{
		HandshakeInfo: hsInfo,
		Info:          parsed.Info,
		Validated:     parsed,
	}, nil
}

func (r requester) connect(ctx context.Context, addr netip.AddrPort) (conn *net.TCPConn, err error) {
	c, dialErr := r.dialer.DialContext(ctx, "tcp", addr.String())
	if dialErr != nil {
		err = dialErr
		return
	}

	tcpConn := c.(*net.TCPConn)
	closeConn := func() {
		_ = tcpConn.Close()
	}
	// If sec == 0, operating system discards any unsent or unacknowledged data [after Close() has been called].
	if setLingerErr := tcpConn.SetLinger(0); setLingerErr != nil {
		err = setLingerErr

		closeConn()

		return
	}

	deadline, ok := ctx.Deadline()
	if ok {
		if setDeadlineErr := tcpConn.SetDeadline(deadline); setDeadlineErr != nil {
			err = setDeadlineErr

			closeConn()

			return
		}
	}

	return tcpConn, nil
}

var myExBits = NewPeerExtensionBits(ExtensionBitDht, ExtensionBitLtep)

func btHandshake(rw io.ReadWriter, infoHash protocol.ID, clientID protocol.ID) (HandshakeInfo, error) {
	handshakeBytes := make([]byte, 0, 68)
	handshakeBytes = append(handshakeBytes, peer_protocol.Protocol...)
	handshakeBytes = append(handshakeBytes, myExBits[:]...)
	handshakeBytes = append(handshakeBytes, infoHash[:]...)
	handshakeBytes = append(handshakeBytes, clientID[:]...)

	if n, hsErr := rw.Write(handshakeBytes); hsErr != nil {
		return HandshakeInfo{}, hsErr
	} else if n != 68 {
		return HandshakeInfo{}, io.ErrShortWrite
	}

	handshakeResponse := make([]byte, 68)
	if n, hsErr := io.ReadFull(rw, handshakeResponse); hsErr != nil {
		return HandshakeInfo{},
			fmt.Errorf("failed to read all handshake bytes (%d): %w / %s", n, hsErr, infoHash.String())
	}

	if !bytes.HasPrefix(handshakeResponse, []byte(peer_protocol.Protocol)) {
		return HandshakeInfo{}, errors.New("invalid handshake response received")
	}

	var peerExBits PeerExtensionBits

	copy(peerExBits[:], handshakeResponse[20:28])

	if !peerExBits.GetBit(ExtensionBitLtep) {
		return HandshakeInfo{}, errors.New("peer does not support the extension protocol")
	}

	var resHash protocol.ID

	copy(resHash[:], handshakeResponse[28:48])

	if resHash != infoHash {
		return HandshakeInfo{}, errors.New("infohash mismatch")
	}

	var resPeerID protocol.ID

	copy(resPeerID[:], handshakeResponse[48:68])

	return HandshakeInfo{
		PeerID:            resPeerID,
		PeerExtensionBits: peerExBits,
	}, nil
}

type rootDict struct {
	M            mDict `bencode:"m"`
	MetadataSize int   `bencode:"metadata_size"`
}

type mDict struct {
	UTMetadata int `bencode:"ut_metadata"`
}

type extDict struct {
	MsgType int `bencode:"msg_type"`
	Piece   int `bencode:"piece"`
}

type metadataResponseHeader struct {
	MsgType   int `bencode:"msg_type"`
	Piece     int `bencode:"piece"`
	TotalSize int `bencode:"total_size"`
}

const (
	metadataPieceSize = 16 * 1024
	maxMetadataSize   = 10 * 1024 * 1024
	// maxMessageSize is the largest message this requester reads into memory:
	// one metadata piece plus its extension header.
	maxMessageSize = metadataPieceSize + 1024
	// maxIgnoredUtMetadataMessages caps forward-compatible unknown BEP 9 msg_type
	// frames accepted per metadata exchange so peers cannot stall a slot forever.
	maxIgnoredUtMetadataMessages = 32
)

func exHandshake(rw io.ReadWriter) (metadataSize uint, utMetadata uint8, err error) {
	const handshakePayload = "\x00\x00\x00\x1a\x14\x00d1:md11:ut_metadatai1eee"
	if n, writeErr := rw.Write([]byte(handshakePayload)); writeErr != nil {
		err = writeErr
		return
	} else if n != len(handshakePayload) {
		err = io.ErrShortWrite
		return
	}

	rExMessage, readErr := readExMessage(rw)
	if readErr != nil {
		err = readErr
		return
	}
	// Extension Handshake has the Extension Message id = 0x00
	if rExMessage[1] != 0 {
		err = errors.New("first extension message is not an extension handshake")
		return
	}

	rRootDict := new(rootDict)
	if unmarshalErr := protocol.UnmarshalBencode(rExMessage[2:], rRootDict); unmarshalErr != nil {
		err = unmarshalErr
		return
	}

	if 0 >= rRootDict.MetadataSize || rRootDict.MetadataSize >= maxMetadataSize {
		err = errors.New("metadata too big or its size is less than or equal zero")
		return
	}

	if 0 >= rRootDict.M.UTMetadata || rRootDict.M.UTMetadata > 255 {
		err = errors.New("ut_metadata is not an uint8")
		return
	}

	return uint(rRootDict.MetadataSize), uint8(rRootDict.M.UTMetadata), nil
}

func requestAllPieces(w io.Writer, metadataSize uint, utMetadata uint8) error {
	nPieces := metadataPieceCount(metadataSize)
	for piece := range nPieces {
		extDictDump, err := bencode.Marshal(extDict{
			MsgType: 0,
			Piece:   piece,
		})
		if err != nil { // ASSERT
			panic(err)
		}

		if _, writeErr := fmt.Fprintf(w,
			"%s\x14%s%s",
			uintToBigEndian4(uint(2+len(extDictDump))),
			[]byte{utMetadata},
			extDictDump); writeErr != nil {
			return writeErr
		}
	}

	return nil
}

func metadataPieceCount(metadataSize uint) int {
	nPieces := metadataSize / metadataPieceSize
	if metadataSize%metadataPieceSize != 0 {
		nPieces++
	}

	return int(nPieces)
}

func uintToBigEndian4(i uint) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, uint32(i))

	return b
}

func readAllPieces(r io.Reader, metadataSize uint) ([]byte, error) {
	if metadataSize == 0 || metadataSize >= maxMetadataSize {
		return nil, fmt.Errorf("invalid metadata size: %d", metadataSize)
	}

	// Pieces are kept as they arrive and joined at the end, so a peer that
	// declares a large size and then stalls costs nothing.
	nPieces := metadataPieceCount(metadataSize)
	pieces := make([][]byte, nPieces)
	seen := make([]bool, nPieces)

	receivedPieces := 0
	ignoredMessages := 0
	for receivedPieces < nPieces {
		rUmMessage, err := readUmMessage(r)
		if err != nil {
			return nil, err
		}
		// run TestDecoder() function in leech_test.go in case you have any doubts.
		rMessageBuf := bytes.NewBuffer(rUmMessage[2:])
		// Sentinels distinguish missing mandatory fields from valid zero values.
		rExtDict := metadataResponseHeader{
			MsgType:   -1,
			Piece:     -1,
			TotalSize: -1,
		}

		decoder := bencode.NewDecoder(rMessageBuf)
		decoder.MaxStrLen = int64(len(rUmMessage))

		if decodeErr := decoder.Decode(&rExtDict); decodeErr != nil {
			return nil, fmt.Errorf("decode ut_metadata header: %w", decodeErr)
		}

		if rExtDict.MsgType < 0 {
			return nil, errors.New("ut_metadata header is missing msg_type")
		}

		piece := rExtDict.Piece
		metadataPiece := rMessageBuf.Bytes()
		switch rExtDict.MsgType {
		case 0: // request from the remote peer; this requester has no metadata to serve.
			if piece < 0 || piece >= nPieces {
				return nil, fmt.Errorf("ut_metadata piece index %d out of range [0,%d)", piece, nPieces)
			}
			if len(metadataPiece) != 0 {
				return nil, errors.New("ut_metadata request contains trailing payload")
			}
			continue
		case 1: // data
			if piece < 0 || piece >= nPieces {
				return nil, fmt.Errorf("ut_metadata piece index %d out of range [0,%d)", piece, nPieces)
			}
			if rExtDict.TotalSize != int(metadataSize) {
				return nil, fmt.Errorf(
					"ut_metadata total_size %d does not match handshake size %d",
					rExtDict.TotalSize,
					metadataSize,
				)
			}

			start := piece * metadataPieceSize
			expectedLength := metadataPieceSize
			if piece == nPieces-1 {
				expectedLength = int(metadataSize) - start
			}
			if len(metadataPiece) != expectedLength {
				return nil, fmt.Errorf(
					"ut_metadata piece %d has length %d, expected %d",
					piece,
					len(metadataPiece),
					expectedLength,
				)
			}

			if seen[piece] {
				if !bytes.Equal(pieces[piece], metadataPiece) {
					return nil, fmt.Errorf("ut_metadata piece %d conflicts with an earlier copy", piece)
				}

				continue
			}

			pieces[piece] = metadataPiece
			seen[piece] = true
			receivedPieces++
		case 2: // reject
			if piece < 0 || piece >= nPieces {
				return nil, fmt.Errorf("ut_metadata piece index %d out of range [0,%d)", piece, nPieces)
			}
			if len(metadataPiece) != 0 {
				return nil, errors.New("ut_metadata reject contains trailing payload")
			}

			return nil, fmt.Errorf("remote peer rejected metadata piece %d", piece)
		default:
			// BEP 9 specifies that unrecognized message types MUST be ignored
			// for forward compatibility, without requiring a piece index.
			ignoredMessages++
			if ignoredMessages > maxIgnoredUtMetadataMessages {
				return nil, errors.New("too many unknown ut_metadata messages")
			}
			continue
		}
	}

	return bytes.Join(pieces, nil), nil
}

func readExMessage(r io.Reader) ([]byte, error) {
	for {
		rMessage, err := readMessage(r)
		if err != nil {
			return nil, err
		}
		// Every extension message has at least 2 bytes.
		if len(rMessage) < 2 {
			continue
		}
		// We are interested only in extension messages, whose first byte is always 20
		if rMessage[0] == byte(peer_protocol.Extended) {
			return rMessage, nil
		}
	}
}

// readUmMessage returns an ut_metadata extension message, sans the first 4 bytes indicating its
// length.
//
// It will IGNORE all non-"ut_metadata extension" messages!
func readUmMessage(r io.Reader) ([]byte, error) {
	for {
		rExMessage, err := readExMessage(r)
		if err != nil {
			return nil, err
		}

		if rExMessage[1] == 0x01 {
			return rExMessage, nil
		}
	}
}

// readMessage returns a BitTorrent message, sans the first 4 bytes indicating its length.
func readMessage(r io.Reader) ([]byte, error) {
	lengthBytes := make([]byte, 4)
	if _, err := io.ReadFull(r, lengthBytes); err != nil {
		return nil, err
	}

	length := uint(binary.BigEndian.Uint32(lengthBytes))

	// Some malicious/faulty peers say that they are sending a very long
	// message, and hence causing us to run out of memory.
	// This is a crude check that does not let it happen (i.e. boundary can probably be
	// tightened a lot more.)
	if length > maxMetadataSize {
		return nil, errors.New("message is longer than max allowed metadata size")
	}

	// Nothing this requester needs is larger than a metadata piece. A longer
	// message (a big bitfield, say) is skipped without being held in memory.
	if length > maxMessageSize {
		_, err := io.CopyN(io.Discard, r, int64(length))

		return nil, err
	}

	messageBytes := make([]byte, length)
	if _, err := io.ReadFull(r, messageBytes); err != nil {
		return nil, err
	}

	return messageBytes, nil
}
