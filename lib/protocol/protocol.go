// Copyright (C) 2014 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

// Prevents import loop, for internal testing
//go:generate go tool counterfeiter -o mocked_connection_info_test.go --fake-name mockedConnectionInfo . ConnectionInfo
//go:generate go run ../../script/prune_mocks.go -t mocked_connection_info_test.go

//go:generate go tool counterfeiter -o mocks/connection_info.go --fake-name ConnectionInfo . ConnectionInfo
//go:generate go tool counterfeiter -o mocks/connection.go --fake-name Connection . Connection

package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"strings"
	"sync"
	"time"

	"buf.build/go/protovalidate"
	lz4 "github.com/pierrec/lz4/v4"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/syncthing/syncthing/internal/gen/bep"
	"github.com/syncthing/syncthing/internal/protoutil"
)

const (
	// Shifts
	KiB = 10
	MiB = 20
	GiB = 30
)

const (
	// MaxMessageLen is the largest message size allowed on the wire. (500 MB)
	MaxMessageLen = 500 * 1000 * 1000

	// MinBlockSize is the minimum block size allowed
	MinBlockSize = 128 << KiB

	// MaxBlockSize is the maximum block size allowed
	MaxBlockSize = 16 << MiB

	// MaxRequestSize is the largest amount of data that can be read in a
	// single request
	MaxRequestSize = 2 * MaxBlockSize

	// DesiredPerFileBlocks is the number of blocks we aim for per file
	DesiredPerFileBlocks = 2000

	// We used to send this size for directories and still accept that for compat.
	deprecatedSyntheticDirectorySize = 128

	// don't bother compressing messages smaller than this many bytes
	compressionThreshold = 128
)

const (
	stateInitial = iota
	stateReady
)

var (
	ErrClosed           = errors.New("connection closed")
	ErrTimeout          = errors.New("read timeout")
	errNotCompressible  = errors.New("not compressible")
	errUnknownMessage   = errors.New("unknown message")
	errInvalidFilename  = errors.New("filename is invalid")
	errUncleanFilename  = errors.New("filename not in canonical format")
	errDeletedHasBlocks = errors.New("deleted file with non-empty block list")
	errNonFileHasBlocks = errors.New("non-file type with non-empty block list")
	errNonFileHasSize   = errors.New("non-file type with nonzero size")
	errFileHasNoBlocks  = errors.New("file with empty block list")
)

type Model interface {
	// An index was received from the peer device
	Index(conn Connection, idx *Index) error
	// An index update was received from the peer device
	IndexUpdate(conn Connection, idxUp *IndexUpdate) error
	// A request was made by the peer device
	Request(conn Connection, req *Request) (RequestResponse, error)
	// A cluster configuration message was received
	ClusterConfig(conn Connection, config *ClusterConfig) error
	// The peer device closed the connection or an error occurred
	Closed(conn Connection, err error)
	// The peer device sent progress updates for the files it is currently downloading
	DownloadProgress(conn Connection, p *DownloadProgress) error
}

// rawModel is the Model interface, but without the initial Connection
// parameter. Internal use only.
type rawModel interface {
	Index(*Index) error
	IndexUpdate(*IndexUpdate) error
	Request(*Request) (RequestResponse, error)
	ClusterConfig(*ClusterConfig) error
	Closed(err error)
	DownloadProgress(*DownloadProgress) error
}

type RequestResponse interface {
	Data() []byte
	Close() // Must always be called once the byte slice is no longer in use
	Wait()  // Blocks until Close is called
}

type Connection interface {
	// Send an Index message to the peer device. The message in the
	// parameter may be altered by the connection and should not be used
	// further by the caller.
	Index(ctx context.Context, idx *Index) error

	// Send an Index Update message to the peer device. The message in the
	// parameter may be altered by the connection and should not be used
	// further by the caller.
	IndexUpdate(ctx context.Context, idxUp *IndexUpdate) error

	// Send a Request message to the peer device. The message in the
	// parameter may be altered by the connection and should not be used
	// further by the caller.
	Request(ctx context.Context, req *Request) ([]byte, error)

	// Send a Cluster Configuration message to the peer device. The message
	// in the parameter may be altered by the connection and should not be
	// used further by the caller.
	// For any folder that must be encrypted for the connected device, the
	// password must be provided.
	ClusterConfig(config *ClusterConfig, passwords map[string]string)

	// Send a Download Progress message to the peer device. The message in
	// the parameter may be altered by the connection and should not be used
	// further by the caller.
	DownloadProgress(ctx context.Context, dp *DownloadProgress)

	Start()
	Close(err error)
	DeviceID() DeviceID
	Statistics() Statistics
	Closed() <-chan struct{}

	ConnectionInfo
}

type ConnectionInfo interface {
	Type() string
	Transport() string
	IsLocal() bool
	RemoteAddr() net.Addr
	Priority() int
	String() string
	Crypto() string
	EstablishedAt() time.Time
	ConnectionID() string
}

type rawConnection struct {
	ConnectionInfo

	deviceID  DeviceID
	idString  string
	model     rawModel
	startTime time.Time
	started   chan struct{}

	cr     *countingReader
	cw     *countingWriter
	closer io.Closer // Closing the underlying connection and thus cr and cw

	// Cached prometheus children for this device, filled in by
	// newRawConnection (1x per connection). Nil when built directly
	// (tests): the call sites fall back to WithLabelValues then.
	metricSentMessages          prometheus.Counter
	metricSentUncompressedBytes prometheus.Counter
	metricRecvMessages          prometheus.Counter
	metricRecvDecompressedBytes prometheus.Counter

	awaitingMut sync.Mutex // Protects awaiting and nextID.
	awaiting    map[int]chan asyncResult
	nextID      int

	idxMut sync.Mutex // ensures serialization of Index calls

	inbox                 chan proto.Message
	outbox                chan asyncMessage
	closeBox              chan asyncMessage
	clusterConfigBox      chan *ClusterConfig
	dispatcherLoopStopped chan struct{}
	closed                chan struct{}
	closeOnce             sync.Once
	sendCloseOnce         sync.Once
	compression           Compression
	startStopMut          sync.Mutex // start and stop must be serialized

	// Pooled message shells and headers for the receive path, plus
	// pooled done channels for handleRequest. The pools are keyed by
	// bep.MessageType (0-7, contiguous): proto.Unmarshal resets a
	// shell before decoding, and the wire conversions only alias the
	// byte slices, so a shell is dead once the dispatcher loop has
	// converted the message. A pooled done channel is always empty
	// when returned (exactly one value is sent per use, and the
	// receiver takes it before the Put), and the channels are
	// signalled by sending a value, never by closing: a closed
	// channel stays readable forever and would wake the next user
	// spuriously. The done channels are always cap 1: the send()
	// failure path signals while handleRequest is still inside
	// send() and not yet receiving, so an unbuffered channel would
	// deadlock there.
	msgPools [8]sync.Pool
	hdrPool  sync.Pool
	donePool sync.Pool

	loopWG sync.WaitGroup // Need to ensure no leftover routines in testing
}

type asyncResult struct {
	val []byte
	err error
}

type asyncMessage struct {
	msg proto.Message
	// done receives one value when we're done sending the message.
	// Signalled by sending a value, never by closing: the channel
	// may come from a pool (see handleRequest), and a closed
	// channel stays readable forever.
	done chan struct{}
}

const (
	// PingSendInterval is how often we make sure to send a message, by
	// triggering pings if necessary.
	PingSendInterval = 90 * time.Second
	// ReceiveTimeout is the longest we'll wait for a message from the other
	// side before closing the connection.
	ReceiveTimeout = 300 * time.Second
)

// CloseTimeout is the longest we'll wait when trying to send the close
// message before just closing the connection.
// Should not be modified in production code, just for testing.
var CloseTimeout = 10 * time.Second

func NewConnection(deviceID DeviceID, reader io.Reader, writer io.Writer, closer io.Closer, model Model, connInfo ConnectionInfo, compress Compression, keyGen *KeyGenerator) Connection {
	// We create the wrapper for the model first, as it needs to be passed
	// in at the lowest level in the stack. At the end of construction,
	// before returning, we add the connection to cwm so that it can be used
	// by the model.
	cwm := &connectionWrappingModel{model: model}

	// Encryption / decryption is first (outermost) before conversion to
	// native path formats.
	nm := makeNative(cwm)
	em := newEncryptedModel(nm, keyGen)

	// We do the wire format conversion first (outermost) so that the
	// metadata is in wire format when it reaches the encryption step.
	rc := newRawConnection(deviceID, reader, writer, closer, em, connInfo, compress)
	ec := newEncryptedConnection(rc, rc, em.folderKeys, keyGen)
	wc := wireFormatConnection{ec}

	cwm.conn = wc
	return wc
}

func newRawConnection(deviceID DeviceID, reader io.Reader, writer io.Writer, closer io.Closer, receiver rawModel, connInfo ConnectionInfo, compress Compression) *rawConnection {
	idString := deviceID.String()
	cr := &countingReader{Reader: reader, idString: idString}
	cw := &countingWriter{Writer: writer, idString: idString}
	registerDeviceMetrics(idString)
	cr.recvBytes = metricDeviceRecvBytes.WithLabelValues(idString)
	cw.sentBytes = metricDeviceSentBytes.WithLabelValues(idString)

	return &rawConnection{
		ConnectionInfo:              connInfo,
		deviceID:                    deviceID,
		idString:                    deviceID.String(),
		model:                       receiver,
		started:                     make(chan struct{}),
		cr:                          cr,
		cw:                          cw,
		closer:                      closer,
		metricSentMessages:          metricDeviceSentMessages.WithLabelValues(idString),
		metricSentUncompressedBytes: metricDeviceSentUncompressedBytes.WithLabelValues(idString),
		metricRecvMessages:          metricDeviceRecvMessages.WithLabelValues(idString),
		metricRecvDecompressedBytes: metricDeviceRecvDecompressedBytes.WithLabelValues(idString),
		awaiting:                    make(map[int]chan asyncResult),
		inbox:                       make(chan proto.Message),
		outbox:                      make(chan asyncMessage),
		closeBox:                    make(chan asyncMessage),
		clusterConfigBox:            make(chan *ClusterConfig),
		dispatcherLoopStopped:       make(chan struct{}),
		closed:                      make(chan struct{}),
		compression:                 compress,
		loopWG:                      sync.WaitGroup{},
	}
}

// Start creates the goroutines for sending and receiving of messages. It must
// be called once after creating a connection. It should only be called once,
// subsequent calls will have no effect.
func (c *rawConnection) Start() {
	c.startStopMut.Lock()
	defer c.startStopMut.Unlock()

	select {
	case <-c.started:
		return
	case <-c.closed:
		// we have already closed the connection before starting processing
		// on it.
		return
	default:
	}

	c.loopWG.Add(5)
	go func() {
		c.readerLoop()
		c.loopWG.Done()
	}()
	go func() {
		err := c.dispatcherLoop()
		c.Close(err)
		c.loopWG.Done()
	}()
	go func() {
		c.writerLoop()
		c.loopWG.Done()
	}()
	go func() {
		c.pingSender()
		c.loopWG.Done()
	}()
	go func() {
		c.pingReceiver()
		c.loopWG.Done()
	}()

	c.startTime = time.Now().Truncate(time.Second)
	close(c.started)
}

func (c *rawConnection) DeviceID() DeviceID {
	return c.deviceID
}

// Index writes the list of file information to the connected peer device
func (c *rawConnection) Index(ctx context.Context, idx *Index) error {
	select {
	case <-c.closed:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	c.idxMut.Lock()
	c.send(ctx, idx.toWire(), nil)
	c.idxMut.Unlock()
	return nil
}

// IndexUpdate writes the list of file information to the connected peer device as an update
func (c *rawConnection) IndexUpdate(ctx context.Context, idxUp *IndexUpdate) error {
	select {
	case <-c.closed:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	c.idxMut.Lock()
	c.send(ctx, idxUp.toWire(), nil)
	c.idxMut.Unlock()
	return nil
}

// Request returns the bytes for the specified block after fetching them from the connected peer.
func (c *rawConnection) Request(ctx context.Context, req *Request) ([]byte, error) {
	select {
	case <-c.closed:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	rc := make(chan asyncResult, 1)

	c.awaitingMut.Lock()
	id := c.nextID
	c.nextID++
	if _, ok := c.awaiting[id]; ok {
		c.awaitingMut.Unlock()
		panic("id taken")
	}
	c.awaiting[id] = rc
	c.awaitingMut.Unlock()

	req.ID = id
	ok := c.send(ctx, req.toWire(), nil)
	if !ok {
		// The request never went out: drop the awaiting entry, or
		// it leaks until a (never coming) response or the close.
		c.awaitingMut.Lock()
		delete(c.awaiting, id)
		c.awaitingMut.Unlock()
		return nil, ErrClosed
	}

	select {
	case res, ok := <-rc:
		if !ok {
			return nil, ErrClosed
		}
		return res.val, res.err
	case <-ctx.Done():
		// The request was cancelled while waiting: drop the
		// awaiting entry. Safe against handleResponse (it deletes
		// under the same lock before sending) and internalClose
		// (it only closes what is still in the map); a late
		// response then finds nothing and is dropped.
		c.awaitingMut.Lock()
		delete(c.awaiting, id)
		c.awaitingMut.Unlock()
		return nil, ctx.Err()
	}
}

// ClusterConfig sends the cluster configuration message to the peer.
func (c *rawConnection) ClusterConfig(config *ClusterConfig, _ map[string]string) {
	select {
	case c.clusterConfigBox <- config:
	case <-c.closed:
	}
}

func (c *rawConnection) Closed() <-chan struct{} {
	return c.closed
}

// DownloadProgress sends the progress updates for the files that are currently being downloaded.
func (c *rawConnection) DownloadProgress(ctx context.Context, dp *DownloadProgress) {
	c.send(ctx, dp.toWire(), nil)
}

func (c *rawConnection) ping() bool {
	return c.send(context.Background(), &bep.Ping{}, nil)
}

func (c *rawConnection) readerLoop() {
	fourByteBuf := make([]byte, 4)
	for {
		msg, err := c.readMessage(fourByteBuf)
		if err != nil {
			if errors.Is(err, errUnknownMessage) {
				// Unknown message types are skipped, for future extensibility.
				continue
			}
			c.internalClose(err)
			return
		}
		select {
		case c.inbox <- msg:
		case <-c.closed:
			return
		}
	}
}

func (c *rawConnection) dispatcherLoop() (err error) {
	defer close(c.dispatcherLoopStopped)
	var msg proto.Message
	state := stateInitial
	for {
		select {
		case <-c.closed:
			return ErrClosed
		default:
		}
		select {
		case msg = <-c.inbox:
		case <-c.closed:
			return ErrClosed
		}

		if c.metricRecvMessages != nil {
			c.metricRecvMessages.Inc()
		} else {
			metricDeviceRecvMessages.WithLabelValues(c.idString).Inc()
		}

		var err error
		// messageContext is only needed for the debug log below and for
		// the error paths; computing it eagerly costs 2-3 allocations
		// per message, so it stays lazy behind a closure that is only
		// called on those paths. The error branch of messageContext
		// (unknown message type) is unreachable here, as readerLoop
		// discards unknown types before they reach the inbox.
		msgContext := func() string {
			s, _ := messageContext(msg)
			return s
		}
		if l.ShouldDebug("protocol") {
			l.Debugf("handle %v message", msgContext())
		}

		switch msg := msg.(type) {
		case *bep.ClusterConfig:
			if state == stateInitial {
				state = stateReady
			}
		case *bep.Close:
			return fmt.Errorf("closed by remote: %v", msg.Reason)
		default:
			if state != stateReady {
				return newProtocolError(fmt.Errorf("invalid state %d", state), msgContext())
			}
		}

		switch msg := msg.(type) {
		case *bep.ClusterConfig:
			err = c.model.ClusterConfig(clusterConfigFromWire(msg))

		case *bep.Index:
			idx := indexFromWire(msg)
			if err := checkIndexConsistency(idx.Files); err != nil {
				return newProtocolError(err, msgContext())
			}
			err = c.handleIndex(idx)

		case *bep.IndexUpdate:
			idxUp := indexUpdateFromWire(msg)
			if err := checkIndexConsistency(idxUp.Files); err != nil {
				return newProtocolError(err, msgContext())
			}
			err = c.handleIndexUpdate(idxUp)

		case *bep.Request:
			// The generic protovalidate.Validate is skipped for
			// requests (see readMessageAfterHeader); the constraints
			// from proto/bep/bep.proto are enforced inline here
			// instead, and must stay in sync with that file.
			if msg.Id < 0 {
				return newProtocolError(fmt.Errorf("request id %d is negative", msg.Id), msgContext())
			}
			if len(msg.Folder) > 1024 {
				return newProtocolError(fmt.Errorf("request folder name exceeds maximum length 1024"), msgContext())
			}
			if len(msg.Name) > 32767 {
				return newProtocolError(fmt.Errorf("request file name exceeds maximum length 32767"), msgContext())
			}
			if err := checkFilename(msg.Name); err != nil {
				return newProtocolError(err, msgContext())
			}
			if msg.Offset < 0 {
				return newProtocolError(fmt.Errorf("request offset %d is negative", msg.Offset), msgContext())
			}
			if msg.Size < 0 {
				return newProtocolError(fmt.Errorf("request size %d too small", msg.Size), msgContext())
			}
			if msg.Size > MaxRequestSize {
				return newProtocolError(fmt.Errorf("request size %d exceeds maximum allowed", msg.Size), msgContext())
			}
			if msg.BlockNo < 0 {
				return newProtocolError(fmt.Errorf("request block number %d is negative", msg.BlockNo), msgContext())
			}
			if l := len(msg.Hash); l != 32 && l != 48 {
				// Syncthing versions older than v1.28.1 omit the hash in
				// encrypted requests from trusted devices (a rare config)
				// and will run into this.
				return newProtocolError(fmt.Errorf("request block hash length %d, expected 32 or 48", l), msgContext())
			}
			go c.handleRequest(requestFromWire(msg))

		case *bep.Response:
			c.handleResponse(responseFromWire(msg))

		case *bep.DownloadProgress:
			err = c.model.DownloadProgress(downloadProgressFromWire(msg))
		}
		if err != nil {
			return newHandleError(err, msgContext())
		}
		// Return the message shell to the pool. This must come after
		// the error return above: msgContext() reads the shell, and
		// once the shell is back in the pool the reader loop may
		// reuse it concurrently. The conversions above have copied
		// out everything the model keeps (they only alias byte
		// slices), so nothing retains the shell itself. Error
		// returns inside the switch skip the Put; that only loses
		// a reuse.
		c.msgPools[typeOf(msg)].Put(msg)
	}
}

func (c *rawConnection) readMessage(fourByteBuf []byte) (proto.Message, error) {
	hdr, err := c.readHeader(fourByteBuf)
	if err != nil {
		return nil, err
	}
	// The header is only read by readMessageAfterHeader below; return
	// it to the pool once that returns.
	defer c.hdrPool.Put(hdr)

	return c.readMessageAfterHeader(hdr, fourByteBuf)
}

func (c *rawConnection) readMessageAfterHeader(hdr *bep.Header, fourByteBuf []byte) (proto.Message, error) {
	// First comes a 4 byte message length

	if _, err := io.ReadFull(c.cr, fourByteBuf[:4]); err != nil {
		return nil, fmt.Errorf("reading message length: %w", err)
	}
	msgLen := int32(binary.BigEndian.Uint32(fourByteBuf))
	if msgLen < 0 {
		return nil, fmt.Errorf("negative message length %d", msgLen)
	}
	// Per-type caps on the message length. The type is already known
	// from the header, and legitimate messages of some types have a
	// much smaller bound than MaxMessageLen: a response carries at
	// most one request's worth of data (MaxRequestSize, plus room for
	// protobuf overhead), and requests, pings and closes are small.
	// Without a cap, a peer claiming a huge length forces a
	// BufferPool.Get of that size before the read fails. Index,
	// IndexUpdate, ClusterConfig and DownloadProgress keep
	// MaxMessageLen, as no smaller bound is demonstrable for them.
	msgLenCap := MaxMessageLen
	switch hdr.Type {
	case bep.MessageType_MESSAGE_TYPE_RESPONSE:
		msgLenCap = MaxRequestSize + 1<<MiB
	case bep.MessageType_MESSAGE_TYPE_REQUEST, bep.MessageType_MESSAGE_TYPE_PING, bep.MessageType_MESSAGE_TYPE_CLOSE:
		msgLenCap = 1 << MiB
	}
	if int(msgLen) > msgLenCap {
		return nil, fmt.Errorf("message length %d exceeds maximum %d", msgLen, msgLenCap)
	}

	// Then comes the message

	buf := BufferPool.Get(int(msgLen))
	// The deferred Put must see the final value of buf: after successful
	// decompression buf is the decompressed buffer, and the compressed
	// buffer is returned explicitly below. Evaluating the argument at
	// registration (defer BufferPool.Put(buf)) would leak the
	// decompressed buffer on every compressed message.
	defer func() { BufferPool.Put(buf) }()

	if _, err := io.ReadFull(c.cr, buf); err != nil {
		return nil, fmt.Errorf("reading message: %w", err)
	}

	// ... which might be compressed

	switch hdr.Compression {
	case bep.MessageCompression_MESSAGE_COMPRESSION_NONE:
		// Nothing

	case bep.MessageCompression_MESSAGE_COMPRESSION_LZ4:
		// The decompressed size is the first 4 bytes of the payload;
		// apply the same per-type cap before lz4Decompress allocates
		// a buffer of that size. The size is also bounded by the
		// maximum expansion ratio of the lz4 block format: no
		// legitimate block expands more than 255:1 (each extension
		// byte adds at most 255 match bytes; the worst real case
		// measured is 253.4:1 for 1 MiB of zeros), so a claim above
		// 255*(msgLen-4) is a decompression bomb, not real data.
		// The per-type cap still applies on top.
		if len(buf) >= 4 {
			decompLen := binary.BigEndian.Uint32(buf)
			decompCap := uint64(msgLenCap)
			if ratioCap := 255 * uint64(int64(msgLen)-4); ratioCap < decompCap {
				decompCap = ratioCap
			}
			if uint64(decompLen) > decompCap {
				return nil, fmt.Errorf("decompressed message len %d exceeds maximum %d", decompLen, decompCap)
			}
		}
		decomp, err := lz4Decompress(buf)
		if err != nil {
			return nil, fmt.Errorf("decompressing message: %w", err)
		}
		// lz4Decompress already returns its own buffer to the pool on
		// error, so this Put only runs on success. The deferred
		// closure above then returns the decompressed buffer.
		BufferPool.Put(buf)
		buf = decomp

	default:
		return nil, fmt.Errorf("unknown message compression %d", hdr.Compression)
	}

	// ... and is then unmarshalled

	if c.metricRecvDecompressedBytes != nil {
		c.metricRecvDecompressedBytes.Add(float64(4 + len(buf)))
	} else {
		metricDeviceRecvDecompressedBytes.WithLabelValues(c.idString).Add(float64(4 + len(buf)))
	}

	// The shell comes from the pool when one is available;
	// proto.Unmarshal resets it before decoding, so no residue of
	// the previous message survives, and newMessage stays as the
	// fallback for a cold pool or an unknown type (which
	// readMessageAfterHeader must still reject with
	// errUnknownMessage, as the reader loop relies on it).
	var msg proto.Message
	if t := hdr.Type; t >= 0 && int(t) < len(c.msgPools) {
		if v := c.msgPools[t].Get(); v != nil {
			msg = v.(proto.Message)
		}
	}
	if msg == nil {
		var err error
		msg, err = newMessage(hdr.Type)
		if err != nil {
			return nil, err
		}
	}
	if err := proto.Unmarshal(buf, msg); err != nil {
		return nil, fmt.Errorf("unmarshalling message: %w", err)
	}

	// Index messages skip the generic protovalidate.Validate: it costs
	// ~2.4 MB and ~100k allocations per 100-file x 500-block index, and
	// the invariants it enforces on file metadata are covered by
	// checkIndexConsistency in dispatcherLoop plus the cheap inline
	// checks below, which cover what checkFileInfoConsistency does not:
	// block hash length (32 bytes plaintext, 48 bytes encrypted),
	// file name length (max 32767 per proto/bep/bep.proto),
	// non-negative file size, folder length (max 1024), non-negative
	// last/prev sequence and non-negative file sequence. Request and
	// DownloadProgress messages skip it too: Validate costs ~72 B/3
	// allocs per Request and ~144 B/3 per DownloadProgress, and their
	// constraints are enforced inline instead — Request in
	// dispatcherLoop, DownloadProgress below. All three inline sets
	// must stay in sync with proto/bep/bep.proto. All other message
	// types still go through protovalidate.Validate.
	isIndex := false
	skipValidate := false
	var files []*bep.FileInfo
	var folder string
	var lastSeq, prevSeq int64
	switch m := msg.(type) {
	case *bep.Index:
		files, isIndex = m.Files, true
		folder, lastSeq = m.Folder, m.LastSequence
	case *bep.IndexUpdate:
		files, isIndex = m.Files, true
		folder, lastSeq, prevSeq = m.Folder, m.LastSequence, m.PrevSequence
	case *bep.Request:
		// Validated inline in dispatcherLoop (see there).
		skipValidate = true
	case *bep.DownloadProgress:
		if len(m.Folder) > 1024 {
			return nil, fmt.Errorf("validating message: folder name exceeds maximum length 1024")
		}
		for _, u := range m.Updates {
			if len(u.Name) > 32767 {
				return nil, fmt.Errorf("validating message: file name exceeds maximum length 32767")
			}
			if u.Version != nil && len(u.Version.Counters) > 1024 {
				return nil, fmt.Errorf("validating message: download progress version exceeds maximum 1024 counters")
			}
			for _, bi := range u.BlockIndexes {
				if bi < 0 {
					return nil, fmt.Errorf("validating message: block index %d is negative", bi)
				}
			}
			if u.BlockSize < 0 {
				return nil, fmt.Errorf("validating message: block size %d is negative", u.BlockSize)
			}
		}
		skipValidate = true
	}
	if isIndex {
		if len(folder) > 1024 {
			return nil, fmt.Errorf("validating message: folder name exceeds maximum length 1024")
		}
		if lastSeq < 0 {
			return nil, fmt.Errorf("validating message: last sequence %d is negative", lastSeq)
		}
		if prevSeq < 0 {
			return nil, fmt.Errorf("validating message: prev sequence %d is negative", prevSeq)
		}
		for _, f := range files {
			if f.Sequence < 0 {
				return nil, fmt.Errorf("validating message: file sequence %d is negative", f.Sequence)
			}
			if len(f.Name) > 32767 {
				return nil, fmt.Errorf("validating message: file name exceeds maximum length 32767")
			}
			if f.Size < 0 {
				return nil, fmt.Errorf("validating message: file size %d is negative", f.Size)
			}
			for _, b := range f.Blocks {
				if l := len(b.Hash); l != 32 && l != 48 {
					return nil, fmt.Errorf("validating message: block hash length %d, expected 32 or 48", l)
				}
			}
		}
	} else if !skipValidate {
		if err := protovalidate.Validate(msg); err != nil {
			return nil, fmt.Errorf("validating message: %w", err)
		}
	}

	return msg, nil
}

func (c *rawConnection) readHeader(fourByteBuf []byte) (*bep.Header, error) {
	// First comes a 2 byte header length

	if _, err := io.ReadFull(c.cr, fourByteBuf[:2]); err != nil {
		return nil, fmt.Errorf("reading length: %w", err)
	}
	hdrLen := int16(binary.BigEndian.Uint16(fourByteBuf))
	if hdrLen < 0 {
		return nil, fmt.Errorf("negative header length %d", hdrLen)
	}

	// Then comes the header

	buf := BufferPool.Get(int(hdrLen))
	defer BufferPool.Put(buf)

	if _, err := io.ReadFull(c.cr, buf); err != nil {
		return nil, fmt.Errorf("reading header: %w", err)
	}

	var hdr *bep.Header
	if v := c.hdrPool.Get(); v != nil {
		hdr = v.(*bep.Header)
	} else {
		hdr = new(bep.Header)
	}
	err := proto.Unmarshal(buf, hdr)
	if err != nil {
		return nil, fmt.Errorf("unmarshalling header: %w", err)
	}

	if c.metricRecvDecompressedBytes != nil {
		c.metricRecvDecompressedBytes.Add(float64(2 + len(buf)))
	} else {
		metricDeviceRecvDecompressedBytes.WithLabelValues(c.idString).Add(float64(2 + len(buf)))
	}

	return hdr, nil
}

func (c *rawConnection) handleIndex(im *Index) error {
	if l.ShouldDebug("protocol") {
		l.Debugf("Index(%v, %v, %d file)", c.deviceID, im.Folder, len(im.Files))
	}
	return c.model.Index(im)
}

func (c *rawConnection) handleIndexUpdate(im *IndexUpdate) error {
	if l.ShouldDebug("protocol") {
		l.Debugf("queueing IndexUpdate(%v, %v, %d files)", c.deviceID, im.Folder, len(im.Files))
	}
	return c.model.IndexUpdate(im)
}

// checkIndexConsistency verifies a number of invariants on FileInfos received in
// index messages.
func checkIndexConsistency(fs []FileInfo) error {
	for _, f := range fs {
		if err := checkFileInfoConsistency(f); err != nil {
			return fmt.Errorf("%q: %w", f.Name, err)
		}
	}
	return nil
}

// checkFileInfoConsistency verifies a number of invariants on the given FileInfo
func checkFileInfoConsistency(f FileInfo) error {
	if err := checkFilename(f.Name); err != nil {
		return err
	}

	switch f.Type {
	case FileInfoTypeFile, FileInfoTypeDirectory, FileInfoTypeSymlink, FileInfoTypeSymlinkFile, FileInfoTypeSymlinkDirectory:
	default:
		return fmt.Errorf("unknown file type %d", f.Type)
	}

	switch {
	case f.Deleted && len(f.Blocks) != 0:
		// Deleted files should have no blocks
		return errDeletedHasBlocks

	case f.Type != FileInfoTypeFile && len(f.Blocks) != 0:
		// Only files should have blocks
		return errNonFileHasBlocks

	case f.IsDirectory() && f.Size != 0 && f.Size != deprecatedSyntheticDirectorySize:
		// Directories should be size zero or the synthetic directory size
		return errNonFileHasSize

	case f.IsSymlink() && f.Size != 0:
		// Symlinks should be size zero
		return errNonFileHasSize

	case !f.Deleted && !f.IsInvalid() && f.Type == FileInfoTypeFile && len(f.Blocks) == 0:
		// Non-deleted, non-invalid files should have at least one block
		return errFileHasNoBlocks
	}

	// Block sizes and offsets must never be negative: a negative block
	// size reaches BufferPool.Get in the puller and panics there, and a
	// negative offset is never a valid position in a file. Zero is
	// legitimate for both (an empty file has a single zero-size block
	// at offset zero). Block sizes are also capped: a legitimate block
	// is at most MaxBlockSize, plus blockOverhead for encrypted folders
	// (encryption.go constructs fake blocks of b.Size + blockOverhead
	// with b.Size <= MaxBlockSize). Anything larger is not a real
	// block; the puller would allocate the full size up front in
	// BufferPool.Get before any hash lookup, so an absurd size lets a
	// peer force a multi-gigabyte transient allocation per block.
	for _, b := range f.Blocks {
		if b.Size < 0 || b.Offset < 0 {
			return fmt.Errorf("block has negative size %d or offset %d", b.Size, b.Offset)
		}
		if b.Size > MaxBlockSize+blockOverhead {
			return fmt.Errorf("block size %d exceeds maximum %d", b.Size, MaxBlockSize+blockOverhead)
		}
	}
	return nil
}

// checkFilename verifies that the given filename is valid according to the
// spec on what's allowed over the wire. A filename failing this test is
// grounds for disconnecting the device.
func checkFilename(name string) error {
	cleanedName := path.Clean(name)
	if cleanedName != name {
		// The filename on the wire should be in canonical format. If
		// Clean() managed to clean it up, there was something wrong with
		// it.
		return errUncleanFilename
	}

	switch name {
	case "", ".", "..":
		// These names are always invalid.
		return errInvalidFilename
	}
	if strings.HasPrefix(name, "/") {
		// Names are folder relative, not absolute.
		return errInvalidFilename
	}
	if strings.HasPrefix(name, "../") {
		// Starting with a dotdot is not allowed. Any other dotdots would
		// have been handled by the Clean() call at the top.
		return errInvalidFilename
	}
	return nil
}

func (c *rawConnection) handleRequest(req *Request) {
	res, err := c.model.Request(req)
	if err != nil {
		if _, ok := errors.AsType[protocolError](err); ok {
			c.internalClose(err)
			return
		}
		resp := &Response{
			ID:   req.ID,
			Code: errorToCode(err),
		}
		c.send(context.Background(), resp.toWire(), nil)
		return
	}
	// The done channel comes from the pool: it is always empty when
	// returned (exactly one value is sent per use, and it is
	// received below before the Put), and it is signalled by
	// sending a value, never by closing -- a closed channel stays
	// readable forever and would wake the next user spuriously. It
	// is always cap 1: the send() failure path signals while this
	// function is still inside send() and not yet receiving, so an
	// unbuffered channel would deadlock there.
	var done chan struct{}
	if v := c.donePool.Get(); v != nil {
		done = v.(chan struct{})
	} else {
		done = make(chan struct{}, 1)
	}
	resp := &Response{
		ID:   req.ID,
		Data: res.Data(),
		Code: errorToCode(nil),
	}
	c.send(context.Background(), resp.toWire(), done)
	<-done
	c.donePool.Put(done)
	res.Close()
}

func (c *rawConnection) handleResponse(resp *Response) {
	c.awaitingMut.Lock()
	if rc := c.awaiting[resp.ID]; rc != nil {
		delete(c.awaiting, resp.ID)
		rc <- asyncResult{resp.Data, codeToError(resp.Code)}
		close(rc)
	}
	c.awaitingMut.Unlock()
}

func (c *rawConnection) send(ctx context.Context, msg proto.Message, done chan struct{}) bool {
	select {
	case c.outbox <- asyncMessage{msg, done}:
		return true
	case <-c.closed:
	case <-ctx.Done():
	}
	if done != nil {
		// Signal by sending a value, never by closing: this
		// channel may be pooled (see handleRequest), and a closed
		// channel stays readable forever. The channel is cap 1,
		// so this never blocks even though the receiver is still
		// inside send() on this path.
		done <- struct{}{}
	}
	return false
}

func (c *rawConnection) writerLoop() {
	select {
	case cc := <-c.clusterConfigBox:
		err := c.writeMessage(cc.toWire())
		if err != nil {
			c.internalClose(err)
			return
		}
	case hm := <-c.closeBox:
		_ = c.writeMessage(hm.msg)
		hm.done <- struct{}{}
		return
	case <-c.closed:
		return
	}
	for {
		// When the connection is closing or closed, that should happen
		// immediately, not compete with the (potentially very busy) outbox.
		select {
		case hm := <-c.closeBox:
			_ = c.writeMessage(hm.msg)
			hm.done <- struct{}{}
			return
		case <-c.closed:
			return
		default:
		}
		select {
		case cc := <-c.clusterConfigBox:
			err := c.writeMessage(cc.toWire())
			if err != nil {
				c.internalClose(err)
				return
			}
		case hm := <-c.outbox:
			err := c.writeMessage(hm.msg)
			if hm.done != nil {
				hm.done <- struct{}{}
			}
			if err != nil {
				c.internalClose(err)
				return
			}

		case hm := <-c.closeBox:
			_ = c.writeMessage(hm.msg)
			hm.done <- struct{}{}
			return

		case <-c.closed:
			return
		}
	}
}

func (c *rawConnection) writeMessage(msg proto.Message) error {
	if l.ShouldDebug("protocol") {
		msgContext, _ := messageContext(msg)
		l.Debugf("Writing %v", msgContext)
	}

	defer func() {
		if c.metricSentMessages != nil {
			c.metricSentMessages.Inc()
		} else {
			metricDeviceSentMessages.WithLabelValues(c.idString).Inc()
		}
	}()

	// Inline wire size of Index and IndexUpdate messages, avoiding the
	// reflective proto.Size walk over every file and block; other
	// message types still use proto.Size below. The size feeds the
	// buffer allocation and the length prefix below, so it must be
	// exact: an undersize panics in MarshalTo, an oversize corrupts
	// the length prefix, and either fails loudly.
	//
	// It must stay in sync with the Index, IndexUpdate and FileInfo
	// messages in proto/bep/bep.proto; TestFileInfoWireSizeRandom
	// verifies it against proto.Size on randomized indexes of both
	// types. The encoding is proto3: scalar fields holding their zero
	// value are omitted, message fields are present when non-nil, a nil
	// element of a repeated message field counts as an empty message,
	// and the local-only fields (1000-1003) count when set.
	// Locally-built indexes carry no unknown fields. IndexUpdate adds
	// PrevSequence (field 4, varint); Index has no field 4, so its
	// zero value contributes nothing here.
	var folder string
	var files []*bep.FileInfo
	var lastSeq, prevSeq int64
	isIndex := false
	switch m := msg.(type) {
	case *bep.Index:
		folder, files, lastSeq = m.Folder, m.Files, m.LastSequence
		isIndex = true
	case *bep.IndexUpdate:
		folder, files, lastSeq, prevSeq = m.Folder, m.Files, m.LastSequence, m.PrevSequence
		isIndex = true
	}
	size := 0
	if isIndex {
		size = protoStringFieldSize(1, folder)
		for _, f := range files {
			fileSize := 0
			if f != nil {
				fileSize += protoStringFieldSize(1, f.Name)
				fileSize += protoVarintFieldSize(2, uint64(int32(f.Type)))
				fileSize += protoVarintFieldSize(3, uint64(f.Size))
				fileSize += protoVarintFieldSize(4, uint64(f.Permissions))
				fileSize += protoVarintFieldSize(5, uint64(f.ModifiedS))
				fileSize += protoBoolFieldSize(6, f.Deleted)
				fileSize += protoBoolFieldSize(7, f.Invalid)
				fileSize += protoBoolFieldSize(8, f.NoPermissions)
				if f.Version != nil {
					versionSize := 0
					for _, c := range f.Version.Counters {
						counterSize := 0
						if c != nil {
							counterSize += protoVarintFieldSize(1, c.Id)
							counterSize += protoVarintFieldSize(2, c.Value)
						}
						versionSize += protoMessageFieldSize(1, counterSize)
					}
					fileSize += protoMessageFieldSize(9, versionSize)
				}
				fileSize += protoVarintFieldSize(10, uint64(f.Sequence))
				fileSize += protoVarintFieldSize(11, uint64(int64(f.ModifiedNs)))
				fileSize += protoVarintFieldSize(12, f.ModifiedBy)
				fileSize += protoVarintFieldSize(13, uint64(int64(f.BlockSize)))
				if f.Platform != nil {
					platformSize := 0
					if f.Platform.Unix != nil {
						platformSize += protoMessageFieldSize(1, protoStringFieldSize(1, f.Platform.Unix.OwnerName)+protoStringFieldSize(2, f.Platform.Unix.GroupName)+protoVarintFieldSize(3, uint64(int64(f.Platform.Unix.Uid)))+protoVarintFieldSize(4, uint64(int64(f.Platform.Unix.Gid))))
					}
					if f.Platform.Windows != nil {
						platformSize += protoMessageFieldSize(2, protoStringFieldSize(1, f.Platform.Windows.OwnerName)+protoBoolFieldSize(2, f.Platform.Windows.OwnerIsGroup))
					}
					if f.Platform.Linux != nil {
						xattrSize := 0
						for _, a := range f.Platform.Linux.Xattrs {
							attrSize := 0
							if a != nil {
								attrSize = protoStringFieldSize(1, a.Name) + protoBytesFieldSize(2, a.Value)
							}
							xattrSize += protoMessageFieldSize(1, attrSize)
						}
						platformSize += protoMessageFieldSize(3, xattrSize)
					}
					if f.Platform.Darwin != nil {
						xattrSize := 0
						for _, a := range f.Platform.Darwin.Xattrs {
							attrSize := 0
							if a != nil {
								attrSize = protoStringFieldSize(1, a.Name) + protoBytesFieldSize(2, a.Value)
							}
							xattrSize += protoMessageFieldSize(1, attrSize)
						}
						platformSize += protoMessageFieldSize(4, xattrSize)
					}
					if f.Platform.Freebsd != nil {
						xattrSize := 0
						for _, a := range f.Platform.Freebsd.Xattrs {
							attrSize := 0
							if a != nil {
								attrSize = protoStringFieldSize(1, a.Name) + protoBytesFieldSize(2, a.Value)
							}
							xattrSize += protoMessageFieldSize(1, attrSize)
						}
						platformSize += protoMessageFieldSize(5, xattrSize)
					}
					if f.Platform.Netbsd != nil {
						xattrSize := 0
						for _, a := range f.Platform.Netbsd.Xattrs {
							attrSize := 0
							if a != nil {
								attrSize = protoStringFieldSize(1, a.Name) + protoBytesFieldSize(2, a.Value)
							}
							xattrSize += protoMessageFieldSize(1, attrSize)
						}
						platformSize += protoMessageFieldSize(6, xattrSize)
					}
					fileSize += protoMessageFieldSize(14, platformSize)
				}
				for _, b := range f.Blocks {
					blockSize := 0
					if b != nil {
						blockSize += protoVarintFieldSize(1, uint64(b.Offset))
						blockSize += protoVarintFieldSize(2, uint64(int64(b.Size)))
						blockSize += protoBytesFieldSize(3, b.Hash)
					}
					fileSize += protoMessageFieldSize(16, blockSize)
				}
				fileSize += protoBytesFieldSize(17, f.SymlinkTarget)
				fileSize += protoBytesFieldSize(18, f.BlocksHash)
				fileSize += protoBytesFieldSize(19, f.Encrypted)
				fileSize += protoBytesFieldSize(20, f.PreviousBlocksHash)
				fileSize += protoVarintFieldSize(1000, uint64(f.LocalFlags))
				fileSize += protoBytesFieldSize(1001, f.VersionHash)
				fileSize += protoVarintFieldSize(1003, uint64(int64(f.EncryptionTrailerSize)))
			}
			size += protoMessageFieldSize(2, fileSize)
		}
		size += protoVarintFieldSize(3, uint64(lastSeq))
		size += protoVarintFieldSize(4, uint64(prevSeq))
	} else {
		size = proto.Size(msg)
	}
	// Manual header encoding, instead of proto.Size + MarshalTo of a
	// bep.Header. proto3 omits scalar fields holding their zero value,
	// so a ClusterConfig (Type 0) without compression has a zero-byte
	// header; the header is 2 bytes when Type is set and 4 when both
	// Type and Compression are set (compression is always NONE here).
	// Must stay in sync with bep.Header in proto/bep/bep.proto.
	msgType := typeOf(msg)
	var hdrBuf [4]byte
	hdrSize := 0
	if msgType != 0 {
		hdrBuf[hdrSize] = 0x08
		hdrBuf[hdrSize+1] = byte(msgType)
		hdrSize += 2
	}

	overhead := 2 + hdrSize + 4
	totSize := overhead + size
	buf := BufferPool.Get(totSize)
	defer BufferPool.Put(buf)

	// Message
	if _, err := protoutil.MarshalTo(buf[overhead:], msg); err != nil {
		return fmt.Errorf("marshalling message: %w", err)
	}

	// Inline of shouldCompressMessage using the already-computed size,
	// avoiding another proto.Size walk over the message.
	// shouldCompressMessage itself stays in place (unused now).
	compress := false
	switch c.compression {
	case CompressionNever:
		// Never compress
	case CompressionAlways:
		// Use compression for large enough messages
		compress = size >= compressionThreshold
	case CompressionMetadata:
		_, isResponse := msg.(*bep.Response)
		// Compress if it's large enough and not a response message
		compress = !isResponse && size >= compressionThreshold
	default:
		panic("unknown compression setting")
	}
	if compress {
		ok, err := c.writeCompressedMessage(msg, buf[overhead:])
		if ok {
			return err
		}
	}

	if c.metricSentUncompressedBytes != nil {
		c.metricSentUncompressedBytes.Add(float64(totSize))
	} else {
		metricDeviceSentUncompressedBytes.WithLabelValues(c.idString).Add(float64(totSize))
	}

	// Header length
	binary.BigEndian.PutUint16(buf, uint16(hdrSize))
	// Header
	copy(buf[2:], hdrBuf[:hdrSize])
	// Message length
	binary.BigEndian.PutUint32(buf[2+hdrSize:], uint32(size))

	n, err := c.cw.Write(buf)

	if l.ShouldDebug("protocol") {
		l.Debugf("wrote %d bytes on the wire (2 bytes length, %d bytes header, 4 bytes message length, %d bytes message), err=%v", n, hdrSize, size, err)
	}
	if err != nil {
		return fmt.Errorf("writing message: %w", err)
	}
	return nil
}

// Write msg out compressed, given its uncompressed marshaled payload.
//
// The first return value indicates whether compression succeeded.
// If not, the caller should retry without compression.
func (c *rawConnection) writeCompressedMessage(msg proto.Message, marshaled []byte) (ok bool, err error) {
	// Manual header encoding, as in writeMessage: field 1 is the
	// message type (omitted when zero, i.e. ClusterConfig), field 2 is
	// the compression, always LZ4 here.
	msgType := typeOf(msg)
	var hdrBuf [4]byte
	hdrSize := 0
	if msgType != 0 {
		hdrBuf[hdrSize] = 0x08
		hdrBuf[hdrSize+1] = byte(msgType)
		hdrSize += 2
	}
	hdrBuf[hdrSize] = 0x10
	hdrBuf[hdrSize+1] = byte(bep.MessageCompression_MESSAGE_COMPRESSION_LZ4)
	hdrSize += 2

	cOverhead := 2 + hdrSize + 4

	// The compressed size may be at most n-n/32 = .96875*n bytes,
	// I.e., if we can't save at least 3.125% bandwidth, we forgo compression.
	// This number is arbitrary but cheap to compute.
	maxCompressed := cOverhead + len(marshaled) - len(marshaled)/32
	buf := BufferPool.Get(maxCompressed)
	defer BufferPool.Put(buf)

	compressedSize, err := lz4Compress(marshaled, buf[cOverhead:])
	totSize := compressedSize + cOverhead
	if err != nil {
		return false, nil
	}

	// Count the uncompressed bytes only once compression has succeeded.
	// On failure the caller falls back to sending uncompressed and counts
	// the message there, so counting here too would count it twice.
	if c.metricSentUncompressedBytes != nil {
		c.metricSentUncompressedBytes.Add(float64(cOverhead + len(marshaled)))
	} else {
		metricDeviceSentUncompressedBytes.WithLabelValues(c.idString).Add(float64(cOverhead + len(marshaled)))
	}

	// Header length
	binary.BigEndian.PutUint16(buf, uint16(hdrSize))
	// Header
	copy(buf[2:], hdrBuf[:hdrSize])
	// Message length
	binary.BigEndian.PutUint32(buf[2+hdrSize:], uint32(compressedSize))

	n, err := c.cw.Write(buf[:totSize])
	if l.ShouldDebug("protocol") {
		l.Debugf("wrote %d bytes on the wire (2 bytes length, %d bytes header, 4 bytes message length, %d bytes message (%d uncompressed)), err=%v", n, hdrSize, compressedSize, len(marshaled), err)
	}
	if err != nil {
		return true, fmt.Errorf("writing message: %w", err)
	}
	return true, nil
}

func typeOf(msg proto.Message) bep.MessageType {
	switch msg.(type) {
	case *bep.ClusterConfig:
		return bep.MessageType_MESSAGE_TYPE_CLUSTER_CONFIG
	case *bep.Index:
		return bep.MessageType_MESSAGE_TYPE_INDEX
	case *bep.IndexUpdate:
		return bep.MessageType_MESSAGE_TYPE_INDEX_UPDATE
	case *bep.Request:
		return bep.MessageType_MESSAGE_TYPE_REQUEST
	case *bep.Response:
		return bep.MessageType_MESSAGE_TYPE_RESPONSE
	case *bep.DownloadProgress:
		return bep.MessageType_MESSAGE_TYPE_DOWNLOAD_PROGRESS
	case *bep.Ping:
		return bep.MessageType_MESSAGE_TYPE_PING
	case *bep.Close:
		return bep.MessageType_MESSAGE_TYPE_CLOSE
	default:
		panic("bug: unknown message type")
	}
}

func newMessage(t bep.MessageType) (proto.Message, error) {
	switch t {
	case bep.MessageType_MESSAGE_TYPE_CLUSTER_CONFIG:
		return new(bep.ClusterConfig), nil
	case bep.MessageType_MESSAGE_TYPE_INDEX:
		return new(bep.Index), nil
	case bep.MessageType_MESSAGE_TYPE_INDEX_UPDATE:
		return new(bep.IndexUpdate), nil
	case bep.MessageType_MESSAGE_TYPE_REQUEST:
		return new(bep.Request), nil
	case bep.MessageType_MESSAGE_TYPE_RESPONSE:
		return new(bep.Response), nil
	case bep.MessageType_MESSAGE_TYPE_DOWNLOAD_PROGRESS:
		return new(bep.DownloadProgress), nil
	case bep.MessageType_MESSAGE_TYPE_PING:
		return new(bep.Ping), nil
	case bep.MessageType_MESSAGE_TYPE_CLOSE:
		return new(bep.Close), nil
	default:
		return nil, errUnknownMessage
	}
}

func (c *rawConnection) shouldCompressMessage(msg proto.Message) bool {
	switch c.compression {
	case CompressionNever:
		return false

	case CompressionAlways:
		// Use compression for large enough messages
		return proto.Size(msg) >= compressionThreshold

	case CompressionMetadata:
		_, isResponse := msg.(*bep.Response)
		// Compress if it's large enough and not a response message
		return !isResponse && proto.Size(msg) >= compressionThreshold

	default:
		panic("unknown compression setting")
	}
}

// Close is called when the connection is regularly closed and thus the Close
// BEP message is sent before terminating the actual connection. The error
// argument specifies the reason for closing the connection.
func (c *rawConnection) Close(err error) {
	if err == nil {
		// A nil reason would panic below (err.Error() on a nil
		// interface) when building the Close message.
		err = ErrClosed
	}
	c.sendCloseOnce.Do(func() {
		// Cap 1, like the pooled done channels: the writer loop
		// signals by sending a value, and Close may already have
		// stopped receiving (timeout, or c.closed) by the time the
		// write finishes -- with an unbuffered channel the writer
		// loop would block forever there. This channel is fresh
		// (never pooled), only the signalling protocol is shared.
		done := make(chan struct{}, 1)
		timeout := time.NewTimer(CloseTimeout)
		select {
		case c.closeBox <- asyncMessage{&bep.Close{Reason: err.Error()}, done}:
			select {
			case <-done:
			case <-timeout.C:
			case <-c.closed:
			}
		case <-timeout.C:
		case <-c.closed:
		}
	})

	// Close might be called from a method that is called from within
	// dispatcherLoop, resulting in a deadlock.
	// The sending above must happen before spawning the routine, to prevent
	// the underlying connection from terminating before sending the close msg.
	go c.internalClose(err)
}

// internalClose is called if there is an unexpected error during normal operation.
func (c *rawConnection) internalClose(err error) {
	c.closeOnce.Do(func() {
		c.startStopMut.Lock()

		l.Debugf("close connection to %s at %s due to %v", c.deviceID.Short(), c.ConnectionInfo, err)
		if cerr := c.closer.Close(); cerr != nil {
			l.Debugf("failed to close underlying conn %s at %s %v:", c.deviceID.Short(), c.ConnectionInfo, cerr)
		}
		close(c.closed)

		c.awaitingMut.Lock()
		for i, ch := range c.awaiting {
			if ch != nil {
				close(ch)
				delete(c.awaiting, i)
			}
		}
		c.awaitingMut.Unlock()

		if !c.startTime.IsZero() {
			// Wait for the dispatcher loop to exit, if it was started to
			// begin with.
			<-c.dispatcherLoopStopped
		}

		c.startStopMut.Unlock()

		// We don't want to call into the model while holding the
		// startStopMut.
		c.model.Closed(err)
	})
}

// The pingSender makes sure that we've sent a message within the last
// PingSendInterval. If we already have something sent in the last
// PingSendInterval/2, we do nothing. Otherwise we send a ping message. This
// results in an effecting ping interval of somewhere between
// PingSendInterval/2 and PingSendInterval.
func (c *rawConnection) pingSender() {
	ticker := time.NewTicker(PingSendInterval / 2)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			d := time.Since(c.cw.Last())
			if d < PingSendInterval/2 {
				l.Debugln(c.deviceID, "ping skipped after wr", d)
				continue
			}

			l.Debugln(c.deviceID, "ping -> after", d)
			c.ping()

		case <-c.closed:
			return
		}
	}
}

// The pingReceiver checks that we've received a message (any message will do,
// but we expect pings in the absence of other messages) within the last
// ReceiveTimeout. If not, we close the connection with an ErrTimeout.
func (c *rawConnection) pingReceiver() {
	ticker := time.NewTicker(ReceiveTimeout / 2)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			d := time.Since(c.cr.Last())
			if d > ReceiveTimeout {
				l.Debugln(c.deviceID, "ping timeout", d)
				c.internalClose(ErrTimeout)
			}

			l.Debugln(c.deviceID, "last read within", d)

		case <-c.closed:
			return
		}
	}
}

type Statistics struct {
	At            time.Time `json:"at"`
	InBytesTotal  int64     `json:"inBytesTotal"`
	OutBytesTotal int64     `json:"outBytesTotal"`
	StartedAt     time.Time `json:"startedAt"`
}

func (c *rawConnection) Statistics() Statistics {
	return Statistics{
		At:            time.Now().Truncate(time.Second),
		InBytesTotal:  c.cr.Tot(),
		OutBytesTotal: c.cw.Tot(),
		StartedAt:     c.startTime,
	}
}

func lz4Compress(src, buf []byte) (int, error) {
	n, err := lz4.CompressBlock(src, buf[4:], nil)
	if err != nil {
		return -1, err
	} else if n == 0 {
		return -1, errNotCompressible
	}

	// The compressed block is prefixed by the size of the uncompressed data.
	binary.BigEndian.PutUint32(buf, uint32(len(src)))

	return n + 4, nil
}

func lz4Decompress(src []byte) ([]byte, error) {
	if len(src) < 4 {
		return nil, fmt.Errorf("compressed message len %d is too short", len(src))
	}
	size := binary.BigEndian.Uint32(src)
	if size > MaxMessageLen {
		return nil, fmt.Errorf("decompressed message len %d is too large", size)
	}
	buf := BufferPool.Get(int(size))

	n, err := lz4.UncompressBlock(src[4:], buf)
	if err != nil {
		BufferPool.Put(buf)
		return nil, err
	}

	return buf[:n], nil
}

type protocolError struct {
	error
}

func (e protocolError) Unwrap() error { return e.error }

func newProtocolError(err error, msgContext string) error {
	return protocolError{fmt.Errorf("protocol error on %v: %w", msgContext, err)}
}

func newHandleError(err error, msgContext string) error {
	return fmt.Errorf("handling %v: %w", msgContext, err)
}

func messageContext(msg proto.Message) (string, error) {
	switch msg := msg.(type) {
	case *bep.ClusterConfig:
		return "cluster-config", nil
	case *bep.Index:
		return fmt.Sprintf("index for %v", msg.Folder), nil
	case *bep.IndexUpdate:
		return fmt.Sprintf("index-update for %v", msg.Folder), nil
	case *bep.Request:
		return fmt.Sprintf(`request for "%v" in %v`, msg.Name, msg.Folder), nil
	case *bep.Response:
		return "response", nil
	case *bep.DownloadProgress:
		return fmt.Sprintf("download-progress for %v", msg.Folder), nil
	case *bep.Ping:
		return "ping", nil
	case *bep.Close:
		return "close", nil
	default:
		return "", errors.New("unknown or empty message")
	}
}

// connectionWrappingModel takes the Model interface from the model package,
// which expects the Connection as the first parameter in all methods, and
// wraps it to conform to the rawModel interface.
type connectionWrappingModel struct {
	conn  Connection
	model Model
}

func (c *connectionWrappingModel) Index(m *Index) error {
	return c.model.Index(c.conn, m)
}

func (c *connectionWrappingModel) IndexUpdate(idxUp *IndexUpdate) error {
	return c.model.IndexUpdate(c.conn, idxUp)
}

func (c *connectionWrappingModel) Request(req *Request) (RequestResponse, error) {
	return c.model.Request(c.conn, req)
}

func (c *connectionWrappingModel) ClusterConfig(config *ClusterConfig) error {
	return c.model.ClusterConfig(c.conn, config)
}

func (c *connectionWrappingModel) Closed(err error) {
	c.model.Closed(c.conn, err)
}

func (c *connectionWrappingModel) DownloadProgress(p *DownloadProgress) error {
	return c.model.DownloadProgress(c.conn, p)
}
