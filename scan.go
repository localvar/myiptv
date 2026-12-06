package main

import (
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

type portRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

type addrRange struct {
	Start string      `json:"start"`
	End   string      `json:"end"`
	Ports []portRange `json:"ports"`
}

type scanRequest struct {
	Ranges   []addrRange `json:"ranges"`
	Interval int64       `json:"interval"`
}

var sourceScanner struct {
	lock    sync.Mutex
	req     *scanRequest        // the current scan request
	running bool                // indicates if a scan is currently running
	stop    bool                // indicates if the scan should be stopped
	result  map[string]struct{} // keeps track of already discovered sources
}

func probe(iface *net.Interface, addr string) bool {
	if _, ok := mcastConns.Load(addr); ok {
		// this is a valid address if already joined
		return true
	}

	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return false
	}

	conn, err := net.ListenMulticastUDP("udp4", iface, net.UDPAddrFromAddrPort(ap))
	if err != nil {
		return false
	}
	defer conn.Close()

	if err := setMulticastAll(conn, false); err != nil {
		return false
	}

	cfg := getConfig()
	buf := make([]byte, cfg.McastPacketSize)

	to := time.Duration(cfg.ReadTimeout) * time.Millisecond
	conn.SetReadDeadline(time.Now().Add(to))

	// try read up to 3 times to detect MPEG-TS packets
	for range 3 {
		n, err := conn.Read(buf)
		if err != nil {
			return false
		}
		if n == 0 {
			continue
		}
		p := extractPayload(buf[:n])
		if len(p) == 0 {
			continue
		}
		if p[0] == SigMPEGTS {
			return true
		}
	}

	return false
}

// doScan performs the multicast source scan
func doScan(mcastIFace *net.Interface, ranges []addrRange, interval time.Duration) {
	defer func() {
		sourceScanner.lock.Lock()
		sourceScanner.running = false
		sourceScanner.lock.Unlock()
	}()

	shouldStop := func() bool {
		sourceScanner.lock.Lock()
		ret := sourceScanner.stop
		sourceScanner.lock.Unlock()
		return ret
	}

ADDR_LOOP:
	for _, r := range ranges {
		start, _ := netip.ParseAddr(r.Start)
		end, _ := netip.ParseAddr(r.End)

		for ip := start; ip.Compare(end) <= 0; ip = ip.Next() {
			if !ip.IsMulticast() {
				continue
			}

			for _, pr := range r.Ports {
				for port := pr.Start; port <= pr.End; port++ {
					startTime := time.Now()
					src := netip.AddrPortFrom(ip, uint16(port)).String()

					sourceScanner.lock.Lock()
					if _, ok := sourceScanner.result[src]; ok {
						sourceScanner.lock.Unlock()
						continue
					}
					sourceScanner.lock.Unlock()

					if probe(mcastIFace, src) {
						sourceScanner.lock.Lock()
						sourceScanner.result[src] = struct{}{}
						sourceScanner.lock.Unlock()
					}

					if interval <= 0 {
						if shouldStop() {
							break ADDR_LOOP
						}
						continue
					}

					for {
						if shouldStop() {
							break ADDR_LOOP
						}
						elapsed := time.Since(startTime)
						if elapsed >= interval {
							break
						}
						if interval-elapsed > time.Second {
							time.Sleep(time.Second)
						} else {
							time.Sleep(interval - elapsed)
						}
					}
				}
			}
		}
	}
}

// verifyScanRequest checks the validity of the scan request parameters and
// normalizes the request if necessary.
func verifyScanRequest(req *scanRequest) error {
	if req.Interval < 0 || req.Interval > 3600*1000 {
		return fmt.Errorf("interval must be between 0 and 3600000 milliseconds")
	}

	if len(req.Ranges) == 0 {
		return fmt.Errorf("at least one range must be specified")
	}

	for i := 0; i < len(req.Ranges); i++ {
		r := &req.Ranges[i]
		r.Start = strings.TrimSpace(r.Start)
		start, err := netip.ParseAddr(r.Start)
		if err != nil || !start.Is4() || !start.IsMulticast() {
			return fmt.Errorf("invalid start address: %s", r.Start)
		}

		r.End = strings.TrimSpace(r.End)
		if r.End == "" {
			r.End = r.Start
		}

		end, err := netip.ParseAddr(r.End)
		if err != nil || !end.Is4() || !end.IsMulticast() {
			return fmt.Errorf("invalid end address: %s", r.End)
		}

		if start.Compare(end) > 0 {
			r.Start, r.End = r.End, r.Start
		}

		if len(r.Ports) == 0 {
			return fmt.Errorf("at least one port range must be specified")
		}

		for j := 0; j < len(r.Ports); j++ {
			pr := &r.Ports[j]
			if pr.Start <= 0 || pr.End <= 0 || pr.Start > 65535 || pr.End > 65535 {
				return fmt.Errorf("port numbers must be in the 1 to 65535 range")
			}
			if pr.Start > pr.End {
				pr.Start, pr.End = pr.End, pr.Start
			}
		}
	}
	return nil

}

func apiStartScan(w http.ResponseWriter, r *http.Request) {
	var req scanRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		http.Error(w, "invalid scan request: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := verifyScanRequest(&req); err != nil {
		http.Error(w, "invalid scan request: "+err.Error(), http.StatusBadRequest)
		return
	}

	iface, err := net.InterfaceByName(getConfig().McastIface)
	if err != nil {
		http.Error(w, "failed to get multicast interface: "+err.Error(), http.StatusInternalServerError)
		return
	}

	sourceScanner.lock.Lock()

	if sourceScanner.running {
		sourceScanner.lock.Unlock()
		http.Error(w, "a scan is already running", http.StatusConflict)
		return
	}

	sourceScanner.req = &req
	sourceScanner.running = true
	sourceScanner.stop = false
	sourceScanner.result = make(map[string]struct{})

	sourceScanner.lock.Unlock()

	go doScan(iface, req.Ranges, time.Duration(req.Interval)*time.Millisecond)
	w.WriteHeader(http.StatusAccepted)
}

func apiGetScan(w http.ResponseWriter, _ *http.Request) {
	var snapshot struct {
		Request *scanRequest `json:"request,omitempty"`
		Running bool         `json:"running"`
		Result  []string     `json:"result"`
	}

	sourceScanner.lock.Lock()
	snapshot.Running = sourceScanner.running
	snapshot.Request = sourceScanner.req
	snapshot.Result = make([]string, 0, len(sourceScanner.result))
	for k := range sourceScanner.result {
		snapshot.Result = append(snapshot.Result, k)
	}
	sourceScanner.lock.Unlock()

	sort.Strings(snapshot.Result)
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	json.MarshalWrite(w, snapshot)
}

func apiStopScan(w http.ResponseWriter, _ *http.Request) {
	stopped := false

	sourceScanner.lock.Lock()
	if sourceScanner.running && !sourceScanner.stop {
		sourceScanner.stop = true
		stopped = true
	}
	sourceScanner.lock.Unlock()

	if stopped {
		w.WriteHeader(http.StatusAccepted)
	} else {
		w.WriteHeader(http.StatusConflict)
	}
}
