package hitl

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// LocalPort is the canonical local-network port subject and grant predicate.
// Port == 0 means any local port.
type LocalPort struct {
	Port    int  `json:"port" yaml:"port"`
	Listen  bool `json:"listen,omitempty" yaml:"listen,omitempty"`
	Connect bool `json:"connect,omitempty" yaml:"connect,omitempty"`
}

// Valid reports whether the port number is in range and at least one direction is set.
func (p LocalPort) Valid() bool {
	return p.Port >= 0 && p.Port <= 65535 && (p.Listen || p.Connect)
}

// Clone returns a heap copy of the pointer, or nil when p is nil.
func (p *LocalPort) Clone() *LocalPort {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// DirectionLabel describes the requested or granted directions in plain words.
func (p LocalPort) DirectionLabel() string {
	switch {
	case p.Listen && p.Connect:
		return "listen and connect"
	case p.Listen:
		return "listen"
	case p.Connect:
		return "connect"
	default:
		return ""
	}
}

// Pattern is the canonical, searchable grant pattern for this port and directions.
func (p LocalPort) Pattern() string {
	portStr := "any"
	if p.Port > 0 {
		portStr = strconv.Itoa(p.Port)
	}
	dirs := p.DirectionLabel()
	if dirs == "" {
		return portStr
	}
	return fmt.Sprintf("%s (%s)", portStr, dirs)
}

// TargetLabel is the card target label naming the port and its directions once.
func (p LocalPort) TargetLabel() string {
	dirs := p.DirectionLabel()
	if p.Port == 0 {
		return "Any local port · " + dirs
	}
	return fmt.Sprintf("Port %d · %s", p.Port, dirs)
}

// Coverage is the grant's plain-language coverage phrase.
func (p LocalPort) Coverage() string {
	verb := ""
	switch {
	case p.Listen && p.Connect:
		verb = "listening on and connecting to"
	case p.Listen:
		verb = "listening on"
	case p.Connect:
		verb = "connecting to"
	}
	if p.Port == 0 {
		return verb + " any local port"
	}
	return fmt.Sprintf("%s local port %d", verb, p.Port)
}

// TargetDetails returns the structured wire details for one local_port approval target.
func (p LocalPort) TargetDetails() map[string]any {
	return map[string]any{
		"port":    p.Port,
		"listen":  p.Listen,
		"connect": p.Connect,
	}
}

// LocalPortsFromDirections merges listen and connect port requests into a sorted,
// deduplicated list where each port appears once with its requested directions.
func LocalPortsFromDirections(listenRequested bool, listenPorts []uint16, connectRequested bool, connectPorts []uint16) []LocalPort {
	byPort := map[int]*LocalPort{}
	add := func(port int, listen, connect bool) {
		entry := byPort[port]
		if entry == nil {
			entry = &LocalPort{Port: port}
			byPort[port] = entry
		}
		if listen {
			entry.Listen = true
		}
		if connect {
			entry.Connect = true
		}
	}
	if listenRequested {
		if len(listenPorts) == 0 {
			add(0, true, false)
		} else {
			for _, p := range listenPorts {
				add(int(p), true, false)
			}
		}
	}
	if connectRequested {
		if len(connectPorts) == 0 {
			add(0, false, true)
		} else {
			for _, p := range connectPorts {
				add(int(p), false, true)
			}
		}
	}
	out := make([]LocalPort, 0, len(byPort))
	for _, entry := range byPort {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// LocalPortsCoverage summarizes one or more LocalPort subjects in one phrase.
func LocalPortsCoverage(ports []LocalPort) string {
	if len(ports) == 1 {
		return ports[0].Coverage()
	}
	parts := make([]string, 0, len(ports))
	for _, lp := range ports {
		parts = append(parts, lp.Coverage())
	}
	return strings.Join(parts, "; ")
}
