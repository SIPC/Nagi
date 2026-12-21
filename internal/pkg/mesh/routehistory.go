package mesh

import (
	"log/slog"
	"sync"
	"time"
)

// Route history describes one sender's decision, not a delivery confirmation.
// Use the existing bounded runtime log, writing at most once per window or
// state change. Never enqueue a log record per probe or packet.
func logRouteChange(log *slog.Logger, peer, previous Key, reason string) {
	log.Info("mesh 性能中转已清除", "mesh_peer", peer.hex(), "route_event", reason, "previous_via", historyVia(previous))
}

func historyVia(via Key) string {
	if via == (Key{}) {
		return ""
	}
	return via.hex()
}

type routeProbeHistory struct {
	Via       string   `json:"via,omitempty"`
	Bytes     int      `json:"payload_bytes"`
	Measured  int      `json:"measured"`
	Failed    int      `json:"failed"`
	Skipped   int      `json:"skipped"`
	P50MS     *float64 `json:"p50_ms,omitempty"`
	P90MS     *float64 `json:"p90_ms,omitempty"`
	Rejection string   `json:"rejection,omitempty"`
}

func logRouteWindow(log *slog.Logger, peer, previous, current Key, reason string, started time.Time, adv PathAdvice) {
	probes := make([]routeProbeHistory, 0, 2*len(adv.Paths))
	for _, path := range adv.Paths {
		for i, sample := range [...]PathStats{path.Small, path.Large} {
			p := routeProbeHistory{Via: historyVia(path.Via), Bytes: [...]int{pathProbeSmall, pathProbeLarge}[i],
				Measured: sample.Measured, Failed: sample.Lost, Skipped: sample.Skipped, Rejection: path.Reject}
			if sample.Measured > sample.Lost {
				p50, p90 := float64(sample.P50)/float64(time.Millisecond), float64(sample.P90)/float64(time.Millisecond)
				p.P50MS, p.P90MS = &p50, &p90
			}
			probes = append(probes, p)
		}
	}
	log.Info("mesh 选路观察结束", "mesh_peer", peer.hex(), "route_event", reason, "previous_via", historyVia(previous),
		"current_via", historyVia(current), "suggested_via", historyVia(adv.Via), "window_started", started, "sufficient", adv.Sufficient,
		"reason", adv.Reason, "probes", probes)
}

const (
	routeDirect = iota
	routeQUIC
	routeDuplicate
	routeNodeRelay
	routePanelUDP
	routePanelTLS
	routeControlLink
	routeTxKinds
)

var routeTxNames = [...]string{"direct", "quic", "performance_copy", "node_relay", "panel_udp", "panel_tls", "control_link"}

type routeTraffic struct {
	Path   string `json:"path"`
	Via    string `json:"via,omitempty"`
	Mixed  bool   `json:"mixed_via,omitempty"`
	Bytes  uint64 `json:"bytes"`
	Errors uint64 `json:"errors"`
}

type routeTxCount struct {
	mu            sync.Mutex
	bytes, errors uint64
	via           Key
	mixed         bool
}

func (c *routeTxCount) sent(via Key, bytes int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bytes == 0 && c.errors == 0 {
		c.via = via
	} else if c.via != via {
		c.mixed = true
	}
	if ok {
		c.bytes += uint64(bytes)
	} else {
		c.errors++
	}
}

// Snapshot only active senders' counters. UDP success means the socket
// accepted the datagram, not that the remote side accepted the packet.
func logRouteTraffic(log *slog.Logger, peers []*peerState, from, to time.Time) {
	for _, peer := range peers {
		var paths []routeTraffic
		for i := range peer.routeTx {
			c := &peer.routeTx[i]
			c.mu.Lock()
			if c.bytes != 0 || c.errors != 0 {
				p := routeTraffic{Path: routeTxNames[i], Mixed: c.mixed, Bytes: c.bytes, Errors: c.errors}
				if !c.mixed {
					p.Via = historyVia(c.via)
				}
				paths = append(paths, p)
				c.bytes, c.errors, c.via, c.mixed = 0, 0, Key{}, false
			}
			c.mu.Unlock()
		}
		if len(paths) != 0 {
			log.Info("mesh 实际发送路径", "mesh_peer", peer.key.hex(), "traffic_from", from, "traffic_to", to, "route_tx", paths)
		}
	}
}
