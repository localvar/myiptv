package main

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	SigMPEGTS = 0x47
	MPEGAudio = 0x0E
	MPEGVideo = 0x20
	MPEGTS    = 0x21
)

// extractPayload extracts the payload from the RTP packet
func extractPayload(pkt []byte) []byte {
	// not a RTP packet
	if pkt[0] == SigMPEGTS {
		return pkt
	}

	// version
	if ((pkt[0] & 0xC0) >> 6) != 0x02 {
		slog.Debug("invalid RTP version")
		return nil
	}

	// minimal RTP header size if 12 bytes
	hdrLen := 12
	// add length of CSRC
	hdrLen += 4 * int(pkt[0]&0x0F)
	// add fixed length of extention headers
	if pkt[0]&0x10 != 0 {
		hdrLen += 4
	}

	// packet too short
	if len(pkt) < hdrLen {
		slog.Debug("RTP packet is shorter than minimal header length")
		return nil
	}

	// payload type
	switch pkt[1] & 0x7F {
	case MPEGAudio, MPEGVideo:
		// add profile-based length: adopted from vlc 0.8.6 code
		hdrLen += 4
	case MPEGTS:
	default:
		if pkt[1]&0x7F < 96 {
			slog.Debug("unknown payload type")
			return nil
		}
	}

	// add length of extention headers
	if pkt[0]&0x10 != 0 {
		extLenOffset := 14 + 4*int(pkt[0]&0x0F)
		hdrLen += 4 * ((int(pkt[extLenOffset]) << 8) + int(pkt[extLenOffset+1]))
	}

	// header may grow beyond the packet because of extension headers
	if len(pkt) <= hdrLen {
		slog.Debug("RTP packet is shorter than header length")
		return nil
	}

	// unknown payload
	if pkt[hdrLen] != SigMPEGTS {
		slog.Debug("unknown payload")
		return nil
	}

	// remove padding
	if pkt[0]&0x20 != 0 {
		padLen := int(pkt[len(pkt)-1])
		if hdrLen+padLen > len(pkt) {
			slog.Debug("invalid padding")
			return nil
		}
		pkt = pkt[:len(pkt)-padLen]
	}

	// remove header
	return pkt[hdrLen:]
}

// relayBuffer is a buffer for relaying a multicast IPTV channel
type relayBuffer struct {
	ref atomic.Int32
	buf []byte
}

func newRelayBuffer() *relayBuffer {
	rb := relayBufPool.Get().(*relayBuffer)
	rb.ref.Store(1)
	rb.buf = rb.buf[:0]
	return rb
}

func (rb *relayBuffer) AddRef() {
	rb.ref.Add(1)
}

func (rb *relayBuffer) Release() {
	if rb.ref.Add(-1) == 0 {
		relayBufPool.Put(rb)
	}
}

// relayBufPool is the buffer pool for relays, to improve performance
var relayBufPool = sync.Pool{
	New: func() any {
		rb := relayBuffer{}
		rb.buf = make([]byte, 0, getConfig().WriteBufferSize)
		return &rb
	},
}

type relayClient struct {
	addr      string
	ch        chan *relayBuffer
	createdAt time.Time
	cancel    context.CancelFunc
}

func (rc *relayClient) send(rb *relayBuffer) {
	rb.AddRef()
	select {
	case rc.ch <- rb:
	default:
		slog.Debug(
			"write buffer full, packets discarded",
			slog.String("address", rc.addr),
			slog.Int("dataSize", len(rb.buf)),
		)
		rb.Release()
	}
}

type mcastConn struct {
	addr       string
	conn       *net.UDPConn
	createdAt  time.Time
	clientLock sync.Mutex
	clients    []*relayClient
	ctx        context.Context
	cancel     context.CancelFunc
}

var mcastConns = sync.Map{}

func (mc *mcastConn) getClients() []*relayClient {
	mc.clientLock.Lock()
	defer mc.clientLock.Unlock()
	result := make([]*relayClient, len(mc.clients))
	copy(result, mc.clients)
	return result
}

func (mc *mcastConn) addClient(rc *relayClient) {
	mc.clientLock.Lock()
	defer mc.clientLock.Unlock()
	for i, c := range mc.clients {
		if c == nil {
			mc.clients[i] = rc
			return
		}
	}
	mc.clients = append(mc.clients, rc)
}

func (mc *mcastConn) closeClient(addr string) {
	mc.clientLock.Lock()
	defer mc.clientLock.Unlock()
	for _, rc := range mc.clients {
		if rc != nil && rc.addr == addr {
			rc.cancel()
			break
		}
	}
}

func (mc *mcastConn) removeClient(addr string) {
	mc.clientLock.Lock()
	defer mc.clientLock.Unlock()
	for i, rc := range mc.clients {
		if rc != nil && rc.addr == addr {
			mc.clients[i] = nil
			break
		}
	}
}

func (mc *mcastConn) sendToClients(rb *relayBuffer) int {
	count := 0
	mc.clientLock.Lock()
	defer mc.clientLock.Unlock()
	for _, rc := range mc.clients {
		if rc != nil {
			rc.send(rb)
			count++
		}
	}
	return count
}

func (mc *mcastConn) setReadDeadline() {
	to := time.Duration(getConfig().ReadTimeout) * time.Millisecond
	mc.conn.SetReadDeadline(time.Now().Add(to))
}

func (mc *mcastConn) receive(bufSize int) {
	rbuf := make([]byte, bufSize)
	wbuf := newRelayBuffer()
	mc.setReadDeadline()

LOOP:
	for {
		n, err := mc.conn.Read(rbuf)
		if err != nil {
			slog.Error(
				"failed to read from multicast connection",
				slog.String("address", mc.addr),
				slog.String("error", err.Error()),
			)
			break
		}
		if n == 0 {
			continue
		}

		p := extractPayload(rbuf[:n])

		if len(wbuf.buf)+len(p) > cap(wbuf.buf) {
			if mc.sendToClients(wbuf) == 0 {
				// all clients are gone
				break
			}
			wbuf.Release()
			wbuf = newRelayBuffer()
			mc.setReadDeadline()
		}

		wbuf.buf = append(wbuf.buf, p...)

		select {
		case <-mc.ctx.Done():
			break LOOP
		default:
		}
	}

	mcastConns.Delete(mc.addr)
	mc.cancel()
	wbuf.Release()
	mc.conn.Close()
	slog.Info("multicast connection closed", slog.String("address", mc.addr))
}

// mcastConnect establishes a connection according to the request
func mcastConnect(w http.ResponseWriter, r *http.Request) (*mcastConn, bool) {
	addr := r.PathValue("addr")
	if v, _ := mcastConns.Load(addr); v != nil {
		return v.(*mcastConn), false
	}

	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		slog.Error(
			"failed to parse multicast address",
			slog.String("address", addr),
			slog.String("error", err.Error()),
		)
		http.Error(w, "invalid multicast address", http.StatusBadRequest)
		return nil, false
	}
	udpAddr := net.UDPAddrFromAddrPort(ap)

	cfg := getConfig()
	iface, err := net.InterfaceByName(cfg.McastIface)
	if err != nil {
		slog.Error(
			"failed to get network interface",
			slog.String("interface", cfg.McastIface),
			slog.String("error", err.Error()),
		)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}

	conn, err := net.ListenMulticastUDP("udp", iface, udpAddr)
	if err != nil {
		slog.Error(
			"failed to listen to multicast address",
			slog.String("address", addr),
			slog.String("error", err.Error()),
		)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}

	// net.ListenMulticastUDP binds the socket to the wildcard address, so on
	// Linux it receives the packets of every group joined on the interface by
	// default. Restrict it to the group joined on this socket, otherwise
	// relays of different groups sharing the same port would forward the
	// mixed streams to their clients and cause client to disconnect.
	if err := setMulticastAll(conn, false); err != nil {
		slog.Error(
			"failed to restrict multicast socket to the joined group",
			slog.String("address", addr),
			slog.String("error", err.Error()),
		)
		conn.Close()
		return nil, false
	}

	ctx, cancel := context.WithCancel(context.Background())
	mc := &mcastConn{
		addr:      addr,
		conn:      conn,
		createdAt: time.Now(),
		ctx:       ctx,
		cancel:    cancel,
	}

	// reuse existing connection if any
	if v, ok := mcastConns.LoadOrStore(addr, mc); ok {
		conn.Close()
		cancel()
		return v.(*mcastConn), false
	}

	slog.Info("multicast connection established", slog.String("address", addr))
	return mc, true
}

// iptvRelay relays a multicast IPTV channel to HTTP
func iptvRelay(w http.ResponseWriter, r *http.Request) {
	mc, created := mcastConnect(w, r)
	if mc == nil {
		return
	}

	ch := make(chan *relayBuffer, 16)
	ctx, cancel := context.WithCancel(mc.ctx)
	mc.addClient(&relayClient{
		addr:      r.RemoteAddr,
		ch:        ch,
		createdAt: time.Now(),
		cancel:    cancel,
	})
	slog.Info(
		"relay client added",
		slog.String("multicastAddress", mc.addr),
		slog.String("clientAddress", r.RemoteAddr),
	)

	if created {
		// in this case, must call addClient before receive, or the receive
		// goroutine may exit immediately because there is no client
		go mc.receive(getConfig().McastPacketSize)
	}

	w.Header().Set("Content-Type", "video/MP2T")
RELAY_LOOP:
	for {
		select {
		case rb := <-ch:
			_, err := w.Write(rb.buf)
			rb.Release()
			if err != nil {
				errstr := err.Error()
				if !strings.HasSuffix(errstr, " write: broken pipe") {
					slog.Error(
						"failed to write to client",
						slog.String("multicastAddress", mc.addr),
						slog.String("error", errstr),
					)
				}
				break RELAY_LOOP
			}
		case <-ctx.Done():
			break RELAY_LOOP
		}
	}

	mc.removeClient(r.RemoteAddr)
	cancel()

	// drain the channel to release all buffers.
	// we can close the channel here (in the reader goroutine) because we
	// are sure that there is no writer goroutine anymore.
	close(ch)
	for rb := range ch {
		rb.Release()
	}

	slog.Info(
		"relay client removed",
		slog.String("multicastAddress", mc.addr),
		slog.String("clientAddress", r.RemoteAddr),
	)
}

// apiListRelays lists all connections and clients
func apiListRelays(w http.ResponseWriter, _ *http.Request) {
	type Client struct {
		Addr      string    `json:"addr"`
		CreatedAt time.Time `json:"createdAt"`
	}

	type Conn struct {
		Addr      string    `json:"addr"`
		CreatedAt time.Time `json:"createdAt"`
		Clients   []Client  `json:"clients"`
	}

	result := make([]Conn, 0, 8)
	mcastConns.Range(func(_, v any) bool {
		mc := v.(*mcastConn)
		conn := Conn{
			Addr:      mc.addr,
			CreatedAt: mc.createdAt,
			Clients:   make([]Client, 0, 4),
		}

		for _, rc := range mc.getClients() {
			if rc == nil {
				continue
			}
			conn.Clients = append(conn.Clients, Client{
				Addr:      rc.addr,
				CreatedAt: rc.createdAt,
			})
		}

		result = append(result, conn)
		return true
	})

	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	json.MarshalWrite(w, result)
}

// apiCloseRelayConnection closes a relay connection (multicast connection),
// this will also close all of its clients
func apiCloseRelayConnection(_ http.ResponseWriter, r *http.Request) {
	addr := r.PathValue("addr")
	if v, ok := mcastConns.Load(addr); ok {
		v.(*mcastConn).cancel()
	}
}

// apiCloseRelayClient closes a relay client of a relay connection
func apiCloseRelayClient(_ http.ResponseWriter, r *http.Request) {
	addr := r.PathValue("addr")
	client := r.PathValue("client")
	if v, ok := mcastConns.Load(addr); ok {
		v.(*mcastConn).closeClient(client)
	}
}
